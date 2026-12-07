package configstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	entevent "github.com/chaitin/agent-compose/ent/dao/event"
	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func newEventRetryTestStore(t *testing.T, maxAttempts int) *ConfigStore {
	t.Helper()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(context.Background()); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	if maxAttempts > 0 {
		// Pin the jitter floor so the expected backoff is exact.
		store.SetEventRetryPolicy(events.EventRetryPolicy{MaxAttempts: maxAttempts, Jitter: func() float64 { return 0 }})
	}
	return store
}

func createDispatchableEvent(t *testing.T, store *ConfigStore, eventID string) domain.TopicEventRecord {
	t.Helper()
	record, err := store.CreateEvent(context.Background(), domain.TopicEventRecord{
		ID:             eventID,
		Topic:          "scheduler.task",
		Source:         domain.TopicEventSourceWebhook,
		CorrelationID:  "corr-" + eventID,
		PayloadJSON:    `{"branch":"main"}`,
		DispatchStatus: domain.TopicEventDispatchPending,
	})
	if err != nil {
		t.Fatalf("create event %s: %v", eventID, err)
	}
	return record
}

func loadEvent(t *testing.T, store *ConfigStore, eventID string) domain.TopicEventRecord {
	t.Helper()
	record, err := store.GetEvent(context.Background(), eventID)
	if err != nil {
		t.Fatalf("get event %s: %v", eventID, err)
	}
	return record
}

func listDispatchable(t *testing.T, store *ConfigStore, now time.Time) []domain.TopicEventRecord {
	t.Helper()
	items, err := store.ListDispatchableEvents(context.Background(), now, 100)
	if err != nil {
		t.Fatalf("list dispatchable events: %v", err)
	}
	return items
}

// TestTopicEventCapacityReleaseDoesNotSpendAttemptBudget pins the backpressure
// path: a release the dispatcher could not attempt at all (a full bus, a
// scheduler still running) schedules another delivery without consuming the
// budget, so a saturated daemon cannot dead-letter an event it never
// delivered. A real delivery failure still spends it.
func TestTopicEventCapacityReleaseDoesNotSpendAttemptBudget(t *testing.T) {
	ctx := context.Background()
	store := newEventRetryTestStore(t, 3)
	eventID := "event-capacity"
	createDispatchableEvent(t, store, eventID)
	start := time.Now().UTC()
	for attempt := 0; attempt < 6; attempt++ { // twice the configured budget
		claimNow := start.Add(time.Duration(attempt) * time.Minute)
		claimID := fmt.Sprintf("claim-capacity-%d", attempt)
		claimed, err := store.ClaimEvent(ctx, eventID, claimID, claimNow, claimNow.Add(time.Minute))
		if err != nil || !claimed {
			t.Fatalf("capacity claim %d claimed=%v err=%v", attempt, claimed, err)
		}
		if err := store.ReleaseEventClaim(ctx, events.ReleaseEventClaimRequest{
			EventID: eventID, ClaimID: claimID, Status: domain.TopicEventDispatchRetrying,
			LastError: "scheduler bus is full", Capacity: true,
		}); err != nil {
			t.Fatalf("capacity release %d: %v", attempt, err)
		}
		item := loadEvent(t, store, eventID)
		if item.DispatchStatus != domain.TopicEventDispatchRetrying || item.AttemptCount != 0 {
			t.Fatalf("after capacity release %d: status=%q attempts=%d, want retrying with 0 attempts",
				attempt, item.DispatchStatus, item.AttemptCount)
		}
	}

	// A delivery failure is a real attempt and still spends the budget the
	// capacity releases left untouched.
	claimNow := start.Add(10 * time.Minute)
	claimed, err := store.ClaimEvent(ctx, eventID, "claim-failure", claimNow, claimNow.Add(time.Minute))
	if err != nil || !claimed {
		t.Fatalf("failure claim claimed=%v err=%v", claimed, err)
	}
	if err := store.ReleaseEventClaim(ctx, events.ReleaseEventClaimRequest{
		EventID: eventID, ClaimID: "claim-failure", Status: domain.TopicEventDispatchRetrying, LastError: "engine exploded",
	}); err != nil {
		t.Fatalf("failure release: %v", err)
	}
	item := loadEvent(t, store, eventID)
	if item.DispatchStatus != domain.TopicEventDispatchRetrying || item.AttemptCount != 1 {
		t.Fatalf("after delivery failure: status=%q attempts=%d, want retrying with 1 attempt",
			item.DispatchStatus, item.AttemptCount)
	}
}

// TestTopicEventRetryBacksOffUntilDeadLetter drives one event through its whole
// attempt budget. Every failed attempt must be retried with a growing delay
// while the budget holds, and the final one must dead-letter the event with a
// terminal timestamp instead of scheduling another attempt.
func TestTopicEventRetryBacksOffUntilDeadLetter(t *testing.T) {
	ctx := context.Background()
	store := newEventRetryTestStore(t, 3)
	eventID := "event-retry-budget"
	createDispatchableEvent(t, store, eventID)
	claimNow := time.Now().UTC()

	for _, test := range []struct {
		attempt    int
		wantStatus string
		wantDelay  time.Duration
		deadLetter bool
	}{
		{attempt: 1, wantStatus: domain.TopicEventDispatchRetrying, wantDelay: 500 * time.Millisecond},
		{attempt: 2, wantStatus: domain.TopicEventDispatchRetrying, wantDelay: time.Second},
		{attempt: 3, wantStatus: domain.TopicEventDispatchDeadLetter, deadLetter: true},
	} {
		t.Run(fmt.Sprintf("attempt-%d", test.attempt), func(t *testing.T) {
			claimID := fmt.Sprintf("claim-%d", test.attempt)
			claimed, err := store.ClaimEvent(ctx, eventID, claimID, claimNow, claimNow.Add(time.Minute))
			if err != nil || !claimed {
				t.Fatalf("ClaimEvent attempt %d claimed=%v err=%v", test.attempt, claimed, err)
			}
			reason := fmt.Sprintf("delivery failed %d", test.attempt)
			before := time.Now().UTC()
			if err := store.ReleaseEventClaim(ctx, events.ReleaseEventClaimRequest{
				EventID: eventID, ClaimID: claimID, Status: domain.TopicEventDispatchRetrying, LastError: reason,
			}); err != nil {
				t.Fatalf("ReleaseEventClaim attempt %d: %v", test.attempt, err)
			}
			after := time.Now().UTC()
			record := loadEvent(t, store, eventID)
			if record.AttemptCount != test.attempt {
				t.Fatalf("attempt_count = %d, want %d", record.AttemptCount, test.attempt)
			}
			if record.DispatchStatus != test.wantStatus {
				t.Fatalf("dispatch_status = %q, want %q", record.DispatchStatus, test.wantStatus)
			}
			if record.ClaimID != "" || !record.ClaimUntil.IsZero() {
				t.Fatalf("claim was not cleared: id=%q until=%v", record.ClaimID, record.ClaimUntil)
			}
			if test.deadLetter {
				if record.DeadLetterAt.IsZero() {
					t.Fatal("dead_letter_at was not recorded")
				}
				if !record.NextAttemptAt.IsZero() {
					t.Fatalf("dead-lettered event still schedules next_attempt_at=%v", record.NextAttemptAt)
				}
				if record.LastError != reason {
					t.Fatalf("last_error = %q, want the final failure %q", record.LastError, reason)
				}
				return
			}
			if !record.DeadLetterAt.IsZero() {
				t.Fatalf("attempt %d dead-lettered with %v while budget remained", test.attempt, record.DeadLetterAt)
			}
			if record.LastError != reason {
				t.Fatalf("last_error = %q, want %q", record.LastError, reason)
			}
			if record.NextAttemptAt.IsZero() {
				t.Fatal("retry did not schedule next_attempt_at")
			}
			// The store records milliseconds, so compare on that grid.
			earliest := before.Add(test.wantDelay).Truncate(time.Millisecond)
			latest := after.Add(test.wantDelay).Truncate(time.Millisecond)
			if record.NextAttemptAt.Before(earliest) || record.NextAttemptAt.After(latest) {
				t.Fatalf("next_attempt_at = %v, want within [%v, %v]", record.NextAttemptAt, earliest, latest)
			}
			claimNow = record.NextAttemptAt
		})
	}

	// A dead letter is terminal: the event is neither claimed nor listed again.
	if claimed, err := store.ClaimEvent(ctx, eventID, "claim-after-dead-letter", time.Now().UTC().Add(time.Hour), time.Now().UTC().Add(2*time.Hour)); err != nil || claimed {
		t.Fatalf("ClaimEvent after dead letter claimed=%v err=%v", claimed, err)
	}
	if record := loadEvent(t, store, eventID); record.DispatchStatus != domain.TopicEventDispatchDeadLetter || record.AttemptCount != 3 {
		t.Fatalf("claim after dead letter changed the event: %#v", record)
	}
	if items := listDispatchable(t, store, time.Now().UTC().Add(24*time.Hour)); len(items) != 0 {
		t.Fatalf("ListDispatchableEvents returned dead-lettered events: %#v", items)
	}
}

// TestTopicEventPermanentFailureDeadLettersImmediately pins the terminal
// failure path: a payload that can never be delivered is dead-lettered after
// its first claim instead of spending the attempt budget.
func TestTopicEventPermanentFailureDeadLettersImmediately(t *testing.T) {
	ctx := context.Background()
	store := newEventRetryTestStore(t, 3)
	eventID := "event-permanent-failure"
	createDispatchableEvent(t, store, eventID)
	now := time.Now().UTC()
	if claimed, err := store.ClaimEvent(ctx, eventID, "claim-permanent", now, now.Add(time.Minute)); err != nil || !claimed {
		t.Fatalf("ClaimEvent claimed=%v err=%v", claimed, err)
	}
	if err := store.ReleaseEventClaim(ctx, events.ReleaseEventClaimRequest{
		EventID: eventID, ClaimID: "claim-permanent", Status: domain.TopicEventDispatchDeadLetter,
		LastError: "invalid payload: not a JSON object",
	}); err != nil {
		t.Fatalf("ReleaseEventClaim: %v", err)
	}
	record := loadEvent(t, store, eventID)
	if record.DispatchStatus != domain.TopicEventDispatchDeadLetter {
		t.Fatalf("dispatch_status = %q, want dead_letter", record.DispatchStatus)
	}
	if record.DeadLetterAt.IsZero() {
		t.Fatal("dead_letter_at was not recorded")
	}
	if record.AttemptCount != 1 {
		t.Fatalf("attempt_count = %d, want 1: a permanent failure must not retry", record.AttemptCount)
	}
	if record.LastError != "invalid payload: not a JSON object" {
		t.Fatalf("last_error = %q", record.LastError)
	}
	if !record.NextAttemptAt.IsZero() {
		t.Fatalf("next_attempt_at = %v, want zero", record.NextAttemptAt)
	}
	if items := listDispatchable(t, store, time.Now().UTC().Add(24*time.Hour)); len(items) != 0 {
		t.Fatalf("ListDispatchableEvents returned a permanently failed event: %#v", items)
	}
}

// TestClaimEventConvergesSpentBudgetToDeadLetter covers rows whose attempt
// count already reached the budget before the claim guard existed: they must
// stop being dispatchable and converge to dead_letter, while a claim a worker
// still holds is left alone.
func TestClaimEventConvergesSpentBudgetToDeadLetter(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name       string
		status     string
		attempts   int
		lastError  string
		claimID    string
		claimUntil time.Time
		wantStatus string
		wantError  string
		wantDeadAt bool
	}{
		{
			name: "exhausted retry without error", status: domain.TopicEventDispatchRetrying, attempts: 5,
			wantStatus: domain.TopicEventDispatchDeadLetter, wantError: exhaustedEventDeliveryReason, wantDeadAt: true,
		},
		{
			name: "exhausted retry keeps recorded error", status: domain.TopicEventDispatchRetrying, attempts: 5,
			lastError:  "webhook queue is full",
			wantStatus: domain.TopicEventDispatchDeadLetter, wantError: "webhook queue is full", wantDeadAt: true,
		},
		{
			name: "expired claim of exhausted event", status: domain.TopicEventDispatchPublishing, attempts: 9,
			claimID: "abandoned", claimUntil: time.Now().UTC().Add(-time.Minute),
			wantStatus: domain.TopicEventDispatchDeadLetter, wantError: exhaustedEventDeliveryReason, wantDeadAt: true,
		},
		{
			name: "live claim of exhausted event", status: domain.TopicEventDispatchPublishing, attempts: 9,
			claimID: "active", claimUntil: time.Now().UTC().Add(time.Minute),
			wantStatus: domain.TopicEventDispatchPublishing, wantError: "", wantDeadAt: false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newEventRetryTestStore(t, 3)
			eventID := "event-" + test.name
			createDispatchableEvent(t, store, eventID)
			if _, err := store.eventStore.client.Event.Update().
				Where(entevent.EventIDEQ(eventID)).
				SetAttemptCount(test.attempts).
				SetDispatchStatus(test.status).
				SetLastError(test.lastError).
				SetClaimID(test.claimID).
				SetClaimUntil(domain.NonZeroTimeUnixMilli(test.claimUntil)).
				Save(ctx); err != nil {
				t.Fatalf("seed event: %v", err)
			}
			now := time.Now().UTC()
			if claimed, err := store.ClaimEvent(ctx, eventID, "claim-converge", now, now.Add(time.Minute)); err != nil || claimed {
				t.Fatalf("ClaimEvent claimed=%v err=%v, want a refused claim", claimed, err)
			}
			record := loadEvent(t, store, eventID)
			if record.DispatchStatus != test.wantStatus {
				t.Fatalf("dispatch_status = %q, want %q", record.DispatchStatus, test.wantStatus)
			}
			if record.LastError != test.wantError {
				t.Fatalf("last_error = %q, want %q", record.LastError, test.wantError)
			}
			if test.wantDeadAt && record.DeadLetterAt.IsZero() {
				t.Fatal("dead_letter_at was not recorded")
			}
			if !test.wantDeadAt && !record.DeadLetterAt.IsZero() {
				t.Fatalf("dead_letter_at = %v, want zero while the claim is live", record.DeadLetterAt)
			}
			if test.wantDeadAt {
				if items := listDispatchable(t, store, now.Add(24*time.Hour)); len(items) != 0 {
					t.Fatalf("ListDispatchableEvents returned a dead-lettered event: %#v", items)
				}
			}
		})
	}
}
