package configstore

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

func newSchedulerRunIdempotencyFixture(t *testing.T) (context.Context, *ConfigStore, string) {
	t.Helper()
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	scheduler, err := upsertNativeTestScheduler(ctx, store, domain.Scheduler{
		Summary: domain.SchedulerSummary{ID: "scheduler-1", ProjectID: "project-1", AgentName: "worker", Enabled: true},
	})
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	return ctx, store, scheduler.Summary.ID
}

// A redelivered event recomputes the same run id; the insert must keep the
// stored run and report the conflict instead of failing or overwriting it.
func TestCreateSchedulerRunIsIdempotent(t *testing.T) {
	ctx, store, schedulerID := newSchedulerRunIdempotencyFixture(t)
	startedAt := time.Now().UTC().Round(0)
	run := domain.SchedulerRunSummary{
		ID: "run-stable", SchedulerID: schedulerID, TriggerID: "trigger-1", ClientRequestID: "request-key",
		TriggerKind: domain.SchedulerTriggerKindEvent, Status: domain.SchedulerRunStatusRunning,
		StartedAt: startedAt, PayloadJSON: `{"payload":{"eventId":"evt-1"}}`, SourceScriptHash: "hash-1",
	}
	if err := store.CreateSchedulerRun(ctx, run); err != nil {
		t.Fatalf("first insert: %v", err)
	}

	duplicate := run
	duplicate.Status = domain.SchedulerRunStatusSkipped
	duplicate.PayloadJSON = `{"payload":{"eventId":"evt-1"},"attempt":2}`
	duplicate.SourceScriptHash = "hash-2"
	duplicate.ClientRequestID = "different-key"
	if err := store.CreateSchedulerRun(ctx, duplicate); !errors.Is(err, schedulers.ErrSchedulerRunExists) {
		t.Fatalf("duplicate insert error = %v, want ErrSchedulerRunExists", err)
	}

	stored, err := store.GetSchedulerRun(ctx, schedulerID, run.ID)
	if err != nil {
		t.Fatalf("get stored run: %v", err)
	}
	if stored.Status != domain.SchedulerRunStatusRunning || stored.PayloadJSON != run.PayloadJSON || stored.SourceScriptHash != "hash-1" || stored.ClientRequestID != run.ClientRequestID {
		t.Fatalf("stored run = %+v, want the first dispatch's run", stored)
	}
}

func TestConcurrentSchedulerRunInsertCreatesOneRow(t *testing.T) {
	ctx, store, schedulerID := newSchedulerRunIdempotencyFixture(t)
	run := domain.SchedulerRunSummary{
		ID: "run-raced", SchedulerID: schedulerID, TriggerID: "trigger-1",
		TriggerKind: domain.SchedulerTriggerKindEvent, Status: domain.SchedulerRunStatusRunning,
		StartedAt: time.Now().UTC().Round(0),
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for index := range errs {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			errs[index] = store.CreateSchedulerRun(ctx, run)
		}(index)
	}
	wg.Wait()

	created, conflicts := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			created++
		case errors.Is(err, schedulers.ErrSchedulerRunExists):
			conflicts++
		default:
			t.Fatalf("concurrent insert error = %v", err)
		}
	}
	if created != 1 || conflicts != 1 {
		t.Fatalf("created/conflicts = %d/%d, want one insert and one conflict", created, conflicts)
	}
	runs, err := store.ListSchedulerRuns(ctx, schedulerID, 10)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != run.ID {
		t.Fatalf("runs = %+v, want only %q", runs, run.ID)
	}
}

func TestGetEventDeliveryFindsTheProjectedRun(t *testing.T) {
	ctx, store, schedulerID := newSchedulerRunIdempotencyFixture(t)
	if _, found, err := store.GetEventDelivery(ctx, "evt-missing", schedulerID, "trigger-1"); err != nil || found {
		t.Fatalf("missing delivery = %v/%v, want not found", found, err)
	}

	want := domain.EventDelivery{
		EventID: "evt-1", SchedulerID: schedulerID, TriggerID: "trigger-1",
		RunID: "run-stable", Status: domain.EventDeliveryStatusRunSucceeded,
	}
	if err := store.UpsertEventDelivery(ctx, want); err != nil {
		t.Fatalf("upsert delivery: %v", err)
	}
	got, found, err := store.GetEventDelivery(ctx, want.EventID, schedulerID, want.TriggerID)
	if err != nil || !found {
		t.Fatalf("delivery = %+v/%v/%v, want found", got, found, err)
	}
	if got.RunID != want.RunID || got.Status != want.Status || got.EventID != want.EventID || got.SchedulerID != want.SchedulerID || got.TriggerID != want.TriggerID {
		t.Fatalf("delivery = %+v, want %+v", got, want)
	}
}
