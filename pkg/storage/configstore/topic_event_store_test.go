package configstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
	storagesqlite "github.com/chaitin/agent-compose/pkg/storage/sqlite"

	modernsqlite "modernc.org/sqlite"
)

func TestTopicEventPayloadWithSequencePreservesRawBodyValues(t *testing.T) {
	payload := `{"sequence":0,"body":{"large":9007199254740993}}`
	sequenced, changed, err := topicEventPayloadWithSequence(payload, 7)
	if err != nil {
		t.Fatalf("topicEventPayloadWithSequence returned error: %v", err)
	}
	if !changed || sequenced != `{"body":{"large":9007199254740993},"sequence":7}` {
		t.Fatalf("topicEventPayloadWithSequence = %s changed=%v", sequenced, changed)
	}

	plain := `{"body":{"large":9007199254740993}}`
	sequenced, changed, err = topicEventPayloadWithSequence(plain, 7)
	if err != nil || changed || sequenced != plain {
		t.Fatalf("payload without sequence = %s changed=%v err=%v", sequenced, changed, err)
	}
}

func TestCreateEventAcceptsIdempotentPayloadWithSequencePlaceholder(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}

	item := domain.TopicEventRecord{
		ID:             "event-original",
		Topic:          "webhook.github.push",
		Source:         domain.TopicEventSourceWebhook,
		IdempotencyKey: "delivery-1",
		PayloadJSON:    `{"sequence":0,"body":{"branch":"main"}}`,
		DispatchStatus: domain.TopicEventDispatchPending,
	}
	created, err := store.CreateEvent(ctx, item)
	if err != nil {
		t.Fatalf("create original event: %v", err)
	}

	item.ID = "event-duplicate"
	duplicate, err := store.CreateEvent(ctx, item)
	if err != nil {
		t.Fatalf("create idempotent duplicate: %v", err)
	}
	if duplicate.ID != created.ID || duplicate.PayloadHash != created.PayloadHash {
		t.Fatalf("duplicate = %#v, want original %#v", duplicate, created)
	}
}

func TestCreateEventStoresPublisherProjectForDispatch(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID:                 "event-project",
		Topic:              "workflow.x.ready",
		Source:             domain.TopicEventSourceScheduler,
		PayloadJSON:        `{"marker":"abc"}`,
		DispatchStatus:     domain.TopicEventDispatchPending,
		PublisherType:      domain.TopicEventSourceScheduler,
		PublisherID:        "scheduler-a",
		PublisherProjectID: " project-a ",
	}); err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}
	stored, err := store.GetEvent(ctx, "event-project")
	if err != nil || stored.PublisherProjectID != "project-a" {
		t.Fatalf("GetEvent publisher project = %q, err %v; want project-a", stored.PublisherProjectID, err)
	}
	dispatchable, err := store.ListDispatchableEvents(ctx, time.Now().UTC(), 10)
	if err != nil || len(dispatchable) != 1 || dispatchable[0].PublisherProjectID != "project-a" {
		t.Fatalf("ListDispatchableEvents = %#v, err %v; want publisher project-a", dispatchable, err)
	}
}

func TestCreateEventPayloadConflictCarriesExistingEvent(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}

	created, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID:             "event-original",
		Topic:          "webhook.github.push",
		Source:         domain.TopicEventSourceWebhook,
		IdempotencyKey: "delivery-1",
		PayloadJSON:    `{"sequence":0,"body":{"branch":"main"}}`,
		DispatchStatus: domain.TopicEventDispatchPending,
	})
	if err != nil {
		t.Fatalf("create original event: %v", err)
	}

	_, err = store.CreateEvent(ctx, domain.TopicEventRecord{
		ID:             "event-conflict",
		Topic:          created.Topic,
		Source:         domain.TopicEventSourceWebhook,
		IdempotencyKey: created.IdempotencyKey,
		PayloadJSON:    `{"sequence":0,"body":{"branch":"changed"}}`,
		DispatchStatus: domain.TopicEventDispatchPending,
	})
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("conflict error = %v, want ErrConflict", err)
	}
	var conflict *domain.TopicEventIdempotencyConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("conflict error type = %T, want TopicEventIdempotencyConflictError", err)
	}
	if conflict.Existing.ID != created.ID || conflict.Existing.Sequence != created.Sequence {
		t.Fatalf("conflicting existing event = %#v, want %#v", conflict.Existing, created)
	}
}

func TestListDescendantEventIDsHonorsExplicitLimitAboveDefault(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}

	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin event fixture transaction: %v", err)
	}
	statement, err := tx.PrepareContext(ctx, `INSERT INTO event(
		id, topic, source, correlation_id, payload_hash, payload_json,
		dispatch_status, parent_event_id, created_at
	) VALUES(?, 'webhook.test', 'webhook', '', 'hash', '{}', 'pending', ?, 1)`)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("prepare event fixture insert: %v", err)
	}
	defer func() { _ = statement.Close() }()
	if _, err := statement.ExecContext(ctx, "event-1", ""); err != nil {
		_ = tx.Rollback()
		t.Fatalf("insert root event: %v", err)
	}
	for index := 2; index <= 1001; index++ {
		if _, err := statement.ExecContext(ctx, "event-"+strconv.Itoa(index), "event-1"); err != nil {
			_ = tx.Rollback()
			t.Fatalf("insert child event %d: %v", index, err)
		}
	}
	if err := statement.Close(); err != nil {
		_ = tx.Rollback()
		t.Fatalf("close event fixture statement: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit event fixture: %v", err)
	}

	ids, err := store.ListDescendantEventIDs(ctx, "event-1", 1001)
	if err != nil {
		t.Fatalf("ListDescendantEventIDs returned error: %v", err)
	}
	if len(ids) != 1001 {
		t.Fatalf("descendant event count=%d, want 1001", len(ids))
	}
}

func TestCreateEventReturnsSequencedRecordWhenContextIsCanceledAfterCommit(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "events.db")
	setup, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatalf("open setup database: %v", err)
	}
	if err := storagesqlite.Migrate(context.Background(), setup); err != nil {
		_ = setup.Close()
		t.Fatalf("migrate setup database: %v", err)
	}
	if err := setup.Close(); err != nil {
		t.Fatalf("close setup database: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	driverName := "sqlite_cancel_after_event_commit:" + databasePath
	sql.Register(driverName, &cancelAfterEventCommitDriver{
		delegate: &modernsqlite.Driver{},
		cancel:   cancel,
	})
	database, err := sql.Open(driverName, databasePath)
	if err != nil {
		t.Fatalf("open instrumented database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close instrumented database: %v", err)
		}
	})

	created, err := FromDB(database).CreateEvent(ctx, domain.TopicEventRecord{
		ID:             "event-committed",
		Topic:          "webhook.github.push",
		Source:         domain.TopicEventSourceWebhook,
		PayloadJSON:    `{"sequence":0,"body":{"branch":"main"}}`,
		DispatchStatus: domain.TopicEventDispatchPending,
	})
	if err != nil {
		t.Fatalf("CreateEvent returned error after commit: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("context was not canceled after COMMIT")
	}
	if created.ID != "event-committed" || created.Sequence == 0 {
		t.Fatalf("CreateEvent returned %#v", created)
	}
	wantSequence := `"sequence":` + strconv.FormatInt(created.Sequence, 10)
	if !strings.Contains(created.PayloadJSON, wantSequence) {
		t.Fatalf("CreateEvent payload = %s, want %s", created.PayloadJSON, wantSequence)
	}

	var storedPayload string
	if err := database.QueryRowContext(context.Background(), `SELECT payload_json FROM event WHERE id = ?`, created.ID).Scan(&storedPayload); err != nil {
		t.Fatalf("query committed event: %v", err)
	}
	if storedPayload != created.PayloadJSON {
		t.Fatalf("stored payload = %s, want %s", storedPayload, created.PayloadJSON)
	}
}

type cancelAfterEventCommitDriver struct {
	delegate driver.Driver
	cancel   context.CancelFunc
	once     sync.Once
}

func (d *cancelAfterEventCommitDriver) Open(name string) (driver.Conn, error) {
	connection, err := d.delegate.Open(name)
	if err != nil {
		return nil, err
	}
	return &cancelAfterEventCommitConn{Conn: connection, owner: d}, nil
}

type cancelAfterEventCommitConn struct {
	driver.Conn
	owner *cancelAfterEventCommitDriver
}

func (c *cancelAfterEventCommitConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	beginner, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, driver.ErrSkip
	}
	transaction, err := beginner.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &cancelAfterEventCommitTx{Tx: transaction, owner: c.owner}, nil
}

type cancelAfterEventCommitTx struct {
	driver.Tx
	owner *cancelAfterEventCommitDriver
}

func (t *cancelAfterEventCommitTx) Commit() error {
	if err := t.Tx.Commit(); err != nil {
		return err
	}
	t.owner.once.Do(t.owner.cancel)
	return nil
}

func TestCancelEventDispatchWithdrawsWaitingAndStaleEvents(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}

	statuses := map[string]string{
		"waiting-pending":   domain.TopicEventDispatchPending,
		"waiting-retrying":  domain.TopicEventDispatchRetrying,
		"expired-claim":     domain.TopicEventDispatchPublishing,
		"active-claim":      domain.TopicEventDispatchPublishing,
		"already-published": domain.TopicEventDispatchPublishedToBus,
		"dead":              domain.TopicEventDispatchDeadLetter,
	}
	ids := make([]string, 0, len(statuses))
	activeClaimUntil := time.Now().UTC().Add(time.Hour).UnixMilli()
	for id, status := range statuses {
		ids = append(ids, id)
		claimUntil := int64(99)
		if id == "active-claim" {
			claimUntil = activeClaimUntil
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO event(
			id, topic, source, correlation_id, payload_hash, payload_json,
			dispatch_status, parent_event_id, created_at, claim_id, claim_until, next_attempt_at
		) VALUES(?, 'webhook.test', 'webhook', '', 'hash', '{}', ?, '', 1, 'claim-1', ?, 99)`, id, status, claimUntil); err != nil {
			t.Fatalf("insert %s event: %v", id, err)
		}
	}

	cancellation, err := store.CancelEventDispatch(ctx, append(ids, "", "waiting-pending"), "business canceled")
	if err != nil {
		t.Fatalf("CancelEventDispatch returned error: %v", err)
	}
	if cancellation.Canceled != 3 {
		t.Fatalf("canceled=%d, want 3", cancellation.Canceled)
	}
	// The two publishing events must not be lumped together: the expired claim
	// is waiting for another dispatch pass and is withdrawn above, while the one
	// whose claim still holds produces its run in a moment and stays in flight.
	if cancellation.InFlight != 1 {
		t.Fatalf("in flight=%d, want 1", cancellation.InFlight)
	}
	if cancellation.Stale != 0 {
		t.Fatalf("stale=%d, want 0: the expired claim was canceled", cancellation.Stale)
	}

	for id, original := range statuses {
		event, err := store.GetEvent(ctx, id)
		if err != nil {
			t.Fatalf("get %s event: %v", id, err)
		}
		want := original
		switch {
		case original == domain.TopicEventDispatchPending, original == domain.TopicEventDispatchRetrying:
			want = domain.TopicEventDispatchCanceled
		case id == "expired-claim":
			want = domain.TopicEventDispatchCanceled
		}
		if event.DispatchStatus != want {
			t.Fatalf("event %s dispatch_status=%q, want %q", id, event.DispatchStatus, want)
		}
	}

	// Waiting and stale events must leave the dispatch queue, and their claims
	// must be released. A publishing event with a held claim remains in flight
	// so its worker can finish delivery and release the claim safely.
	dispatchable, err := store.ListDispatchableEvents(ctx, time.UnixMilli(1000).UTC(), 100)
	if err != nil {
		t.Fatalf("ListDispatchableEvents returned error: %v", err)
	}
	for _, item := range dispatchable {
		if item.ID == "waiting-pending" || item.ID == "waiting-retrying" || item.ID == "expired-claim" {
			t.Fatalf("withdrawn event %s is still dispatchable", item.ID)
		}
	}
	claimed, err := store.ClaimEvent(ctx, "waiting-pending", "claim-2", time.UnixMilli(1000).UTC(), time.UnixMilli(31000).UTC())
	if err != nil {
		t.Fatalf("ClaimEvent returned error: %v", err)
	}
	if claimed {
		t.Fatal("withdrawn event was claimed for dispatch")
	}

	// A withdrawn event must survive the canonical dispatch-status validator.
	// When "canceled" is missing from it the filter is silently dropped and the
	// query answers with every event instead of the withdrawn ones, so this
	// asserts the count rather than just the absence of an error.
	withdrawn, total, err := store.ListEvents(ctx, domain.TopicEventFilter{
		Topic: "webhook.test", DispatchStatus: domain.TopicEventDispatchCanceled, Limit: 100,
	})
	if err != nil {
		t.Fatalf("ListEvents returned error: %v", err)
	}
	if total != 3 || len(withdrawn) != 3 {
		t.Fatalf("canceled events=%d total=%d, want 3 and 3", len(withdrawn), total)
	}
	for _, item := range withdrawn {
		if item.DispatchStatus != domain.TopicEventDispatchCanceled {
			t.Fatalf("event %s dispatch_status=%q, want canceled", item.ID, item.DispatchStatus)
		}
	}

	// A canceled stale event must not be reclaimable: that is the behavior that
	// made /stop ineffective in #895.
	reclaimed, err := store.ClaimEvent(ctx, "expired-claim", "claim-3", time.UnixMilli(1000).UTC(), time.UnixMilli(31000).UTC())
	if err != nil {
		t.Fatalf("ClaimEvent returned error: %v", err)
	}
	if reclaimed {
		t.Fatal("canceled stale event was claimed for dispatch")
	}
}

// TestCancelEventDispatchCancelsStalePublishingClaim is the regression test for
// #895: an event left in publishing_to_bus with an expired claim is admitted by
// both ListDispatchableEvents and ClaimEvent, so a stop request that only
// counted it left the dispatcher free to reclaim it and start a run after the
// caller had been told the event was withdrawn.
func TestCancelEventDispatchCancelsStalePublishingClaim(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	now := time.Now().UTC()
	insertPublishingEvent := func(id string, claimUntil int64) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, `INSERT INTO event(
			id, topic, source, correlation_id, payload_hash, payload_json,
			dispatch_status, parent_event_id, created_at, claim_id, claim_until, next_attempt_at
		) VALUES(?, 'webhook.test', 'webhook', '', 'hash', '{}', ?, '', 1, ?, ?, 0)`,
			id, domain.TopicEventDispatchPublishing, "claim-"+id, claimUntil); err != nil {
			t.Fatalf("insert %s event: %v", id, err)
		}
	}
	insertPublishingEvent("stale-publishing", now.Add(-time.Minute).UnixMilli())
	insertPublishingEvent("inflight-publishing", now.Add(time.Minute).UnixMilli())

	// The stale row is queued for another dispatch pass before the stop
	// request, which is what made the old behavior start a run after /stop.
	dispatchable, err := store.ListDispatchableEvents(ctx, now, 100)
	if err != nil {
		t.Fatalf("ListDispatchableEvents returned error: %v", err)
	}
	if !containsEventID(dispatchable, "stale-publishing") {
		t.Fatal("stale publishing event is not dispatchable, so the regression case is not reproducing the bug")
	}
	if containsEventID(dispatchable, "inflight-publishing") {
		t.Fatal("event with a live claim must not be dispatchable")
	}

	first, err := store.CancelEventDispatch(ctx, []string{"stale-publishing", "inflight-publishing"}, "operator stop")
	if err != nil {
		t.Fatalf("CancelEventDispatch returned error: %v", err)
	}
	if first.Canceled != 1 || first.InFlight != 1 || first.Stale != 0 {
		t.Fatalf("cancellation=%+v, want 1 canceled, 1 in flight and 0 stale", first)
	}

	staleEvent, err := store.GetEvent(ctx, "stale-publishing")
	if err != nil {
		t.Fatalf("get stale event: %v", err)
	}
	if staleEvent.DispatchStatus != domain.TopicEventDispatchCanceled {
		t.Fatalf("stale event dispatch_status=%q, want %q", staleEvent.DispatchStatus, domain.TopicEventDispatchCanceled)
	}
	if !staleEvent.ClaimUntil.IsZero() || !staleEvent.NextAttemptAt.IsZero() || staleEvent.LastError != "operator stop" {
		t.Fatalf("stale event was not released by the cancel: %+v", staleEvent)
	}
	dispatchable, err = store.ListDispatchableEvents(ctx, now.Add(time.Hour), 100)
	if err != nil {
		t.Fatalf("ListDispatchableEvents returned error: %v", err)
	}
	if containsEventID(dispatchable, "stale-publishing") {
		t.Fatal("canceled stale event is still dispatchable")
	}
	claimed, err := store.ClaimEvent(ctx, "stale-publishing", "claim-reclaimed", now.Add(time.Hour), now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("ClaimEvent returned error: %v", err)
	}
	if claimed {
		t.Fatal("canceled stale event was claimed for dispatch")
	}

	// A claim that still holds is not revoked: its delivery may be creating the
	// run right now, so the caller must repeat the request later instead.
	inflightEvent, err := store.GetEvent(ctx, "inflight-publishing")
	if err != nil {
		t.Fatalf("get in-flight event: %v", err)
	}
	if inflightEvent.DispatchStatus != domain.TopicEventDispatchPublishing ||
		inflightEvent.ClaimID != "claim-inflight-publishing" ||
		inflightEvent.ClaimUntil.UnixMilli() != now.Add(time.Minute).UnixMilli() {
		t.Fatalf("in-flight event was changed by the cancel: %+v", inflightEvent)
	}

	second, err := store.CancelEventDispatch(ctx, []string{"stale-publishing", "inflight-publishing"}, "operator stop")
	if err != nil {
		t.Fatalf("repeated CancelEventDispatch returned error: %v", err)
	}
	if second.Canceled != 0 || second.InFlight != 1 || second.Stale != 0 {
		t.Fatalf("repeated cancellation=%+v, want 0 canceled, 1 in flight and 0 stale", second)
	}
	repeated, err := store.GetEvent(ctx, "stale-publishing")
	if err != nil {
		t.Fatalf("get stale event after the repeat: %v", err)
	}
	if repeated.DispatchStatus != domain.TopicEventDispatchCanceled {
		t.Fatalf("repeat changed the canceled event to %q", repeated.DispatchStatus)
	}

	// Once the held claim expires the event is stale again, so the retried
	// stop request must withdraw it instead of reporting it forever.
	if _, err := store.db.ExecContext(ctx, `UPDATE event SET claim_until = ? WHERE id = 'inflight-publishing'`,
		now.Add(-time.Second).UnixMilli()); err != nil {
		t.Fatalf("expire in-flight claim: %v", err)
	}
	third, err := store.CancelEventDispatch(ctx, []string{"inflight-publishing"}, "operator stop")
	if err != nil {
		t.Fatalf("CancelEventDispatch after claim expiry returned error: %v", err)
	}
	if third.Canceled != 1 || third.InFlight != 0 || third.Stale != 0 {
		t.Fatalf("cancellation after expiry=%+v, want 1 canceled and none pending", third)
	}
	expired, err := store.GetEvent(ctx, "inflight-publishing")
	if err != nil {
		t.Fatalf("get expired event: %v", err)
	}
	if expired.DispatchStatus != domain.TopicEventDispatchCanceled {
		t.Fatalf("expired event dispatch_status=%q, want %q", expired.DispatchStatus, domain.TopicEventDispatchCanceled)
	}
}

// TestLateDeliveryOutcomeCannotReviveCanceledClaim is the regression test for
// the delivery-claim fence in #895: once a stop request clears the claim, a
// worker that had already prepared a run must be told its claim is gone
// instead of silently acknowledging (or retrying) the canceled event and
// letting the prepared run execute.
func TestLateDeliveryOutcomeCannotReviveCanceledClaim(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	now := time.Now().UTC()
	ids := []string{"late-ack", "late-no-subscriber", "late-retry"}
	for _, id := range ids {
		if _, err := store.db.ExecContext(ctx, `INSERT INTO event(
			id, topic, source, correlation_id, payload_hash, payload_json,
			dispatch_status, parent_event_id, created_at, claim_id, claim_until, next_attempt_at
		) VALUES(?, 'webhook.test', 'webhook', '', 'hash', '{}', ?, '', 1, ?, ?, 0)`,
			id, domain.TopicEventDispatchPublishing, "claim-"+id, now.Add(-time.Minute).UnixMilli()); err != nil {
			t.Fatalf("insert %s event: %v", id, err)
		}
	}
	cancellation, err := store.CancelEventDispatch(ctx, ids, "operator stop")
	if err != nil {
		t.Fatalf("CancelEventDispatch returned error: %v", err)
	}
	if cancellation.Canceled != len(ids) {
		t.Fatalf("canceled=%d, want %d", cancellation.Canceled, len(ids))
	}

	lateOutcomes := []struct {
		name string
		call func() error
	}{
		{"published ack", func() error {
			return store.MarkEventPublished(ctx, "late-ack", "claim-late-ack", now)
		}},
		{"no-subscriber ack", func() error {
			return store.MarkEventNoSubscriber(ctx, "late-no-subscriber", "claim-late-no-subscriber", now)
		}},
		{"retry release", func() error {
			return store.ReleaseEventClaim(ctx, events.ReleaseEventClaimRequest{
				EventID:       "late-retry",
				ClaimID:       "claim-late-retry",
				Status:        domain.TopicEventDispatchRetrying,
				LastError:     "transient failure",
				NextAttemptAt: now.Add(time.Minute),
			})
		}},
	}
	for _, outcome := range lateOutcomes {
		if err := outcome.call(); !errors.Is(err, events.ErrEventClaimLost) {
			t.Fatalf("%s error = %v, want ErrEventClaimLost", outcome.name, err)
		}
	}

	canceled, total, err := store.ListEvents(ctx, domain.TopicEventFilter{
		Topic: "webhook.test", DispatchStatus: domain.TopicEventDispatchCanceled, Limit: 100,
	})
	if err != nil {
		t.Fatalf("ListEvents returned error: %v", err)
	}
	if total != len(ids) || len(canceled) != len(ids) {
		t.Fatalf("canceled events=%d total=%d, want %d and %d", len(canceled), total, len(ids), len(ids))
	}
	for _, item := range canceled {
		if item.DispatchStatus != domain.TopicEventDispatchCanceled || item.ClaimID != "" {
			t.Fatalf("late outcome revived event %s: %+v", item.ID, item)
		}
	}

	// A vanished event is reported both as not found and as a lost claim, so a
	// worker treats it like any other loss.
	missingErr := store.MarkEventPublished(ctx, "gone", "claim-gone", now)
	if !errors.Is(missingErr, events.ErrEventClaimLost) || !errors.Is(missingErr, domain.ErrNotFound) {
		t.Fatalf("missing event error = %v, want claim lost and not found", missingErr)
	}
}

// TestStaleClaimAckCannotReplayAnotherClaimsSettlement is the regression test
// for claim attribution in the replay fix: one dispatch can be acknowledged by
// several runs, so a repeated ack of the same claim is a replay. The settled
// row keeps the claim id that settled it, which is what distinguishes that
// replay from a claim a later dispatch pass replaced.
func TestStaleClaimAckCannotReplayAnotherClaimsSettlement(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	now := time.Now().UTC()
	if _, err := store.db.ExecContext(ctx, `INSERT INTO event(
		id, topic, source, correlation_id, payload_hash, payload_json,
		dispatch_status, parent_event_id, created_at, claim_id, claim_until, next_attempt_at
	) VALUES(?, 'webhook.test', 'webhook', '', 'hash', '{}', ?, '', 1, ?, ?, 0)`,
		"stale-ack", domain.TopicEventDispatchPublishing, "claim-old", now.Add(-time.Minute).UnixMilli()); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	// The old claim expired, so the next dispatch pass takes the event over.
	claimed, err := store.ClaimEvent(ctx, "stale-ack", "claim-new", now, now.Add(time.Minute))
	if err != nil || !claimed {
		t.Fatalf("ClaimEvent claimed=%v err=%v", claimed, err)
	}
	if err := store.MarkEventPublished(ctx, "stale-ack", "claim-new", now); err != nil {
		t.Fatalf("MarkEventPublished returned error: %v", err)
	}
	// The superseded worker still holds claim-old: the stored outcome looks
	// like the one it wanted to record, but the claim is not its own, so it
	// must abort its prepared run instead of treating the ack as a replay.
	if err := store.MarkEventPublished(ctx, "stale-ack", "claim-old", now); !errors.Is(err, events.ErrEventClaimLost) {
		t.Fatalf("stale ack error = %v, want ErrEventClaimLost", err)
	}
	// The claim that recorded the outcome can replay its ack.
	if err := store.MarkEventPublished(ctx, "stale-ack", "claim-new", now); err != nil {
		t.Fatalf("settling ack replay error = %v, want nil", err)
	}
}

func containsEventID(events []domain.TopicEventRecord, id string) bool {
	for _, event := range events {
		if event.ID == id {
			return true
		}
	}
	return false
}
