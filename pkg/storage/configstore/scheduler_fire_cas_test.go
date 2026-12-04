package configstore

import (
	"context"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

func schedulerTriggerNextFireAt(t *testing.T, store *ConfigStore, schedulerID, triggerID string) time.Time {
	t.Helper()
	scheduler, err := store.GetScheduler(context.Background(), schedulerID)
	if err != nil {
		t.Fatal(err)
	}
	for _, trigger := range scheduler.Triggers {
		if trigger.ID == triggerID {
			return trigger.NextFireAt
		}
	}
	t.Fatalf("scheduler %s has no trigger %s", schedulerID, triggerID)
	return time.Time{}
}

// The fire mark must only advance a trigger whose stored next_fire_at still
// matches the value the collector read; otherwise a second collector can
// advance the same due time and dispatch the tick twice.
func TestMarkSchedulerTriggerFiredRequiresExpectedNextFireAt(t *testing.T) {
	ctx := context.Background()
	store, record, _ := newSchedulerReenableFixture(t, domain.SchedulerTriggerKindInterval, true)
	storedNext := schedulerTriggerNextFireAt(t, store, record.ID, "tick")
	lastFiredAt := time.Now().UTC()
	nextFireAt := time.Now().UTC().Add(time.Hour)

	won, err := store.MarkSchedulerTriggerFired(ctx, schedulers.SchedulerFireMark{SchedulerID: record.ID, TriggerID: "tick", ExpectedNextFireAt: storedNext.Add(time.Second), LastFiredAt: lastFiredAt, NextFireAt: nextFireAt})
	if err != nil {
		t.Fatalf("MarkSchedulerTriggerFired returned error: %v", err)
	}
	if won {
		t.Fatal("MarkSchedulerTriggerFired won with a stale expected next_fire_at")
	}
	if got := schedulerTriggerNextFireAt(t, store, record.ID, "tick"); got.UnixMilli() != storedNext.UnixMilli() {
		t.Fatalf("next_fire_at after losing CAS = %s, want unchanged %s", got, storedNext)
	}

	won, err = store.MarkSchedulerTriggerFired(ctx, schedulers.SchedulerFireMark{SchedulerID: record.ID, TriggerID: "tick", ExpectedNextFireAt: storedNext, LastFiredAt: lastFiredAt, NextFireAt: nextFireAt})
	if err != nil {
		t.Fatalf("MarkSchedulerTriggerFired returned error: %v", err)
	}
	if !won {
		t.Fatal("MarkSchedulerTriggerFired lost with the stored next_fire_at")
	}
	if got := schedulerTriggerNextFireAt(t, store, record.ID, "tick"); got.UnixMilli() != nextFireAt.UnixMilli() {
		t.Fatalf("next_fire_at after winning CAS = %s, want %s", got, nextFireAt)
	}
}
