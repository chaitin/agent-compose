package configstore

import (
	"context"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func readEventDelivery(t *testing.T, store *ConfigStore, eventID, schedulerID, triggerID string) domain.EventDelivery {
	t.Helper()
	var (
		status string
		runID  string
		errMsg string
	)
	if err := store.db.QueryRowContext(context.Background(),
		`SELECT status, scheduler_run_id, error FROM event_delivery WHERE event_id=? AND scheduler_id=? AND trigger_id=?`,
		eventID, schedulerID, triggerID,
	).Scan(&status, &runID, &errMsg); err != nil {
		t.Fatal(err)
	}
	return domain.EventDelivery{EventID: eventID, SchedulerID: schedulerID, TriggerID: triggerID, RunID: runID, Status: status, Error: errMsg}
}

// A delivered event stays delivered: a duplicate dispatch that produces a
// skipped or running run must not downgrade the recorded success.
func TestEventDeliverySuccessIsAbsorbing(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatal(err)
	}
	const eventID, schedulerID, triggerID = "evt-1", "sched-1", "trigger-1"
	if err := store.UpsertEventDelivery(ctx, domain.EventDelivery{
		EventID: eventID, SchedulerID: schedulerID, TriggerID: triggerID,
		RunID: "run-1", Status: domain.EventDeliveryStatusRunSucceeded,
	}); err != nil {
		t.Fatal(err)
	}

	for _, status := range []string{domain.EventDeliveryStatusSkipped, domain.EventDeliveryStatusRunStarted, domain.EventDeliveryStatusRunFailed} {
		if err := store.UpsertEventDelivery(ctx, domain.EventDelivery{
			EventID: eventID, SchedulerID: schedulerID, TriggerID: triggerID,
			RunID: "run-2", Status: status, Error: "later attempt",
		}); err != nil {
			t.Fatal(err)
		}
		got := readEventDelivery(t, store, eventID, schedulerID, triggerID)
		if got.Status != domain.EventDeliveryStatusRunSucceeded || got.RunID != "run-1" || got.Error != "" {
			t.Fatalf("delivery after %s = %+v, want the absorbed run_succeeded", status, got)
		}
	}
}

func TestEventDeliveryFailureCanBeUpgraded(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatal(err)
	}
	const eventID, schedulerID, triggerID = "evt-2", "sched-2", "trigger-2"
	if err := store.UpsertEventDelivery(ctx, domain.EventDelivery{
		EventID: eventID, SchedulerID: schedulerID, TriggerID: triggerID,
		RunID: "run-1", Status: domain.EventDeliveryStatusRunFailed, Error: "boom",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertEventDelivery(ctx, domain.EventDelivery{
		EventID: eventID, SchedulerID: schedulerID, TriggerID: triggerID,
		RunID: "run-2", Status: domain.EventDeliveryStatusRunSucceeded,
	}); err != nil {
		t.Fatal(err)
	}
	got := readEventDelivery(t, store, eventID, schedulerID, triggerID)
	if got.Status != domain.EventDeliveryStatusRunSucceeded || got.RunID != "run-2" || got.Error != "" {
		t.Fatalf("delivery = %+v, want the later success", got)
	}
}
