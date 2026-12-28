package events

import (
	"context"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

type deadLetterStoreFake struct {
	events   []domain.TopicEventRecord
	releases []ReleaseEventClaimRequest
}

func (s *deadLetterStoreFake) ListDispatchableEvents(context.Context, time.Time, int) ([]domain.TopicEventRecord, error) {
	return s.events, nil
}

func (s *deadLetterStoreFake) ClaimEvent(context.Context, string, string, time.Time, time.Time) (bool, error) {
	return true, nil
}

func (s *deadLetterStoreFake) ReleaseEventClaim(_ context.Context, req ReleaseEventClaimRequest) error {
	s.releases = append(s.releases, req)
	return nil
}

func (s *deadLetterStoreFake) MarkEventPublished(context.Context, string, string, time.Time) error {
	return nil
}

func (s *deadLetterStoreFake) MarkEventNoSubscriber(context.Context, string, string, time.Time) error {
	return nil
}

type deadLetterBusFake struct {
	events []domain.SchedulerTopicEvent
}

func (b *deadLetterBusFake) Publish(event domain.SchedulerTopicEvent) bool {
	b.events = append(b.events, event)
	return true
}

// TestDispatcherDeadLettersUndecodableEvent pins that an event whose payload is
// not a JSON object leaves the dispatch queue on its first observation instead
// of being released for another attempt.
func TestDispatcherDeadLettersUndecodableEvent(t *testing.T) {
	ctx := context.Background()
	store := &deadLetterStoreFake{events: []domain.TopicEventRecord{{ID: "event-bad", Topic: "topic.bad", PayloadJSON: `{`}}}
	dispatcher := NewDispatcher(ctx, store, &deadLetterBusFake{})
	dispatcher.DispatchOnce(ctx, 10)

	if len(store.releases) != 1 {
		t.Fatalf("releases = %#v, want exactly one dead-letter release", store.releases)
	}
	release := store.releases[0]
	if release.EventID != "event-bad" || release.Status != domain.TopicEventDispatchDeadLetter || release.DispatchReason != domain.EventDispatchReasonInvalidPayload {
		t.Fatalf("release = %#v, want a dead-letter invalid_payload release", release)
	}
	if release.LastError == "" {
		t.Fatal("dead-letter release lost the decode error")
	}
	if dispatcher.isInFlight("event-bad") {
		t.Fatal("undecodable event stayed in flight")
	}
}

// TestDispatcherDeliveryCallbacksReleaseClaim covers the callbacks handed to a
// bus subscriber: a retry keeps the event retryable and a permanent failure
// dead-letters it, both under the same claim.
func TestDispatcherDeliveryCallbacksReleaseClaim(t *testing.T) {
	ctx := context.Background()
	store := &deadLetterStoreFake{events: []domain.TopicEventRecord{
		{ID: "event-retry", Topic: "topic.one", PayloadJSON: `{"ok":true}`},
		{ID: "event-permanent", Topic: "topic.one", PayloadJSON: `{"ok":true}`},
	}}
	bus := &deadLetterBusFake{}
	NewDispatcher(ctx, store, bus).DispatchOnce(ctx, 10)
	if len(bus.events) != 2 {
		t.Fatalf("bus events = %#v, want two deliveries", bus.events)
	}
	if err := bus.events[0].Retry(ctx, domain.EventDispatchReasonSchedulerBusy, "scheduler is already running"); err != nil {
		t.Fatalf("Retry callback: %v", err)
	}
	if err := bus.events[1].DeadLetter(ctx, domain.EventDispatchReasonTargetUnavailable, "scheduler trigger no longer exists"); err != nil {
		t.Fatalf("DeadLetter callback: %v", err)
	}
	if len(store.releases) != 2 {
		t.Fatalf("releases = %#v", store.releases)
	}
	if got := store.releases[0]; got.EventID != "event-retry" || got.Status != domain.TopicEventDispatchRetrying || got.DispatchReason != domain.EventDispatchReasonSchedulerBusy || got.LastError != "scheduler is already running" {
		t.Fatalf("retry release = %#v", got)
	}
	if got := store.releases[1]; got.EventID != "event-permanent" || got.Status != domain.TopicEventDispatchDeadLetter || got.DispatchReason != domain.EventDispatchReasonTargetUnavailable || got.LastError != "scheduler trigger no longer exists" {
		t.Fatalf("dead-letter release = %#v", got)
	}
}
