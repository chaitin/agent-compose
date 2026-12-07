package schedulers_test

import (
	"context"
	"errors"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

type tickCASStore struct {
	fired       bool
	err         error
	latest      domain.Scheduler
	getCalls    int
	gotExpected time.Time
}

func (s *tickCASStore) MarkSchedulerTriggerFired(_ context.Context, mark schedulers.SchedulerFireMark) (bool, error) {
	s.gotExpected = mark.ExpectedNextFireAt
	return s.fired, s.err
}

func (s *tickCASStore) GetScheduler(context.Context, string) (domain.Scheduler, error) {
	s.getCalls++
	return s.latest, nil
}

func newTickCASLoop(store *tickCASStore, cached map[string]domain.Scheduler, replaced *map[string]domain.Scheduler) *schedulers.Scheduler {
	return schedulers.NewScheduler(schedulers.SchedulerDependencies{
		RootCtx:       context.Background(),
		Store:         store,
		Snapshot:      func() map[string]domain.Scheduler { return cached },
		ReplaceCached: func(updated map[string]domain.Scheduler) { *replaced = updated },
		RunTimeout:    func(time.Duration) time.Duration { return time.Second },
		Run: func(context.Context, schedulers.RunTriggerRequest, ...func(context.Context) error) (domain.SchedulerRunSummary, error) {
			return domain.SchedulerRunSummary{}, nil
		},
	})
}

func tickCASFixture(now time.Time) (domain.Scheduler, time.Time) {
	due := now.Add(-time.Second)
	return domain.Scheduler{
		Summary: domain.SchedulerSummary{ID: "scheduler-1", Enabled: true},
		Triggers: []domain.SchedulerTrigger{{
			ID: "interval-1", Kind: domain.SchedulerTriggerKindInterval, Enabled: true,
			IntervalMs: 1000, NextFireAt: due,
		}},
	}, due
}

// A collector that loses the fire-mark compare-and-swap must drop the tick and
// reload the winner's schedule, not dispatch the same due time again.
func TestSchedulerCollectDueDropsTickThatLosesFireCAS(t *testing.T) {
	now := time.Date(2026, 6, 2, 9, 0, 0, 0, time.UTC)
	scheduler, due := tickCASFixture(now)
	latest := scheduler
	latest.Triggers = []domain.SchedulerTrigger{{
		ID: "interval-1", Kind: domain.SchedulerTriggerKindInterval, Enabled: true,
		IntervalMs: 1000, NextFireAt: now.Add(time.Hour),
	}}
	store := &tickCASStore{fired: false, latest: latest}
	cached := map[string]domain.Scheduler{scheduler.Summary.ID: scheduler}
	var replaced map[string]domain.Scheduler
	loop := newTickCASLoop(store, cached, &replaced)

	jobs := loop.CollectDue(now)
	if len(jobs) != 0 {
		t.Fatalf("jobs = %#v, want the duplicate tick dropped", jobs)
	}
	if !store.gotExpected.Equal(due) {
		t.Fatalf("expected next_fire_at = %s, want %s", store.gotExpected, due)
	}
	if store.getCalls != 1 {
		t.Fatalf("GetScheduler calls = %d, want 1", store.getCalls)
	}
	if got := replaced[scheduler.Summary.ID].Triggers[0].NextFireAt; !got.Equal(latest.Triggers[0].NextFireAt) {
		t.Fatalf("cached next_fire_at = %s, want the winner's %s", got, latest.Triggers[0].NextFireAt)
	}
}

func TestSchedulerCollectDueDispatchesWhenFireCASWins(t *testing.T) {
	now := time.Date(2026, 6, 2, 9, 0, 0, 0, time.UTC)
	scheduler, _ := tickCASFixture(now)
	store := &tickCASStore{fired: true}
	cached := map[string]domain.Scheduler{scheduler.Summary.ID: scheduler}
	var replaced map[string]domain.Scheduler
	loop := newTickCASLoop(store, cached, &replaced)

	jobs := loop.CollectDue(now)
	if len(jobs) != 1 || jobs[0].Trigger.ID != "interval-1" {
		t.Fatalf("jobs = %#v, want one confirmed tick", jobs)
	}
	if store.getCalls != 0 {
		t.Fatalf("GetScheduler calls = %d, want 0", store.getCalls)
	}
	if got := replaced[scheduler.Summary.ID].Triggers[0].NextFireAt; !got.Equal(now.Add(time.Second)) {
		t.Fatalf("cached next_fire_at = %s, want %s", got, now.Add(time.Second))
	}
}

// A persistence failure must not drop the tick: no other path retries it, and
// the released behaviour keeps the run. The cache still advances so the loop
// does not spin on the same due time.
func TestSchedulerCollectDueKeepsTickWhenFireMarkFails(t *testing.T) {
	now := time.Date(2026, 6, 2, 9, 0, 0, 0, time.UTC)
	scheduler, _ := tickCASFixture(now)
	store := &tickCASStore{err: errors.New("database unavailable")}
	cached := map[string]domain.Scheduler{scheduler.Summary.ID: scheduler}
	var replaced map[string]domain.Scheduler
	loop := newTickCASLoop(store, cached, &replaced)

	jobs := loop.CollectDue(now)
	if len(jobs) != 1 || jobs[0].Trigger.ID != "interval-1" {
		t.Fatalf("jobs = %#v, want the tick kept on a persistence failure", jobs)
	}
	if got := replaced[scheduler.Summary.ID].Triggers[0].NextFireAt; !got.Equal(now.Add(time.Second)) {
		t.Fatalf("cached next_fire_at = %s, want %s", got, now.Add(time.Second))
	}
}

// A loop without a store cannot persist the fire mark, but it must still advance
// its in-memory schedule. Otherwise every loop iteration collects the same due
// tick again and dispatches it forever.
func TestSchedulerCollectDueAdvancesCacheWithoutStore(t *testing.T) {
	now := time.Date(2026, 6, 2, 9, 0, 0, 0, time.UTC)
	scheduler, _ := tickCASFixture(now)
	cached := map[string]domain.Scheduler{scheduler.Summary.ID: scheduler}
	var replaced map[string]domain.Scheduler
	loop := schedulers.NewScheduler(schedulers.SchedulerDependencies{
		RootCtx:       context.Background(),
		Snapshot:      func() map[string]domain.Scheduler { return cached },
		ReplaceCached: func(updated map[string]domain.Scheduler) { replaced = updated },
		RunTimeout:    func(time.Duration) time.Duration { return time.Second },
		Run: func(context.Context, schedulers.RunTriggerRequest, ...func(context.Context) error) (domain.SchedulerRunSummary, error) {
			return domain.SchedulerRunSummary{}, nil
		},
	})

	jobs := loop.CollectDue(now)
	if len(jobs) != 1 || jobs[0].Trigger.ID != "interval-1" {
		t.Fatalf("jobs = %#v, want the due tick without a store", jobs)
	}
	if got := replaced[scheduler.Summary.ID].Triggers[0].NextFireAt; !got.Equal(now.Add(time.Second)) {
		t.Fatalf("cached next_fire_at = %s, want %s", got, now.Add(time.Second))
	}
}
