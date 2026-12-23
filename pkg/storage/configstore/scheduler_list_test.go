package configstore

import (
	"context"
	"reflect"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestListSchedulersMatchesGetSchedulerBatchLoad(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}

	first, err := upsertNativeTestScheduler(ctx, store, domain.Scheduler{
		Summary: domain.SchedulerSummary{
			ID:        "sched-a",
			ProjectID: "project-1",
			AgentName: "worker-a",
			Enabled:   true,
			Runtime:   domain.SchedulerRuntimeScheduler,
		},
		Script: "function main() {}",
		Triggers: []domain.SchedulerTrigger{
			{ID: "trig-1", Kind: domain.SchedulerTriggerKindInterval, IntervalMs: 60000, Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("create first scheduler: %v", err)
	}
	second, err := upsertNativeTestScheduler(ctx, store, domain.Scheduler{
		Summary: domain.SchedulerSummary{
			ID:        "sched-b",
			ProjectID: "project-2",
			AgentName: "worker-b",
			Enabled:   false,
			Runtime:   domain.SchedulerRuntimeScheduler,
		},
		Script: "function main() {}",
		Triggers: []domain.SchedulerTrigger{
			{ID: "trig-2", Kind: domain.SchedulerTriggerKindInterval, IntervalMs: 120000, Enabled: true},
			{ID: "trig-3", Kind: domain.SchedulerTriggerKindEvent, Topic: "github.push", Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("create second scheduler: %v", err)
	}

	runTime := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	if err := store.CreateSchedulerRun(ctx, domain.SchedulerRunSummary{
		ID:          "run-1",
		SchedulerID: first.Summary.ID,
		TriggerID:   "trig-1",
		TriggerKind: domain.SchedulerTriggerKindInterval,
		Status:      domain.SchedulerRunStatusSucceeded,
		StartedAt:   runTime,
	}); err != nil {
		t.Fatalf("create scheduler run: %v", err)
	}

	listed, err := store.ListSchedulers(ctx)
	if err != nil {
		t.Fatalf("ListSchedulers() error = %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("len(ListSchedulers) = %d, want 2", len(listed))
	}
	summaries, err := store.ListSchedulerSummaries(ctx)
	if err != nil {
		t.Fatalf("ListSchedulerSummaries() error = %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("len(ListSchedulerSummaries) = %d, want 2", len(summaries))
	}

	for idx, item := range listed {
		got, err := store.GetScheduler(ctx, item.Summary.ID)
		if err != nil {
			t.Fatalf("GetScheduler(%s) error = %v", item.Summary.ID, err)
		}
		if !reflect.DeepEqual(item, got) {
			t.Fatalf("ListSchedulers()[%d] = %#v, want %#v", idx, item, got)
		}
		if !reflect.DeepEqual(summaries[idx], got.Summary) {
			t.Fatalf("ListSchedulerSummaries()[%d] = %#v, want %#v", idx, summaries[idx], got.Summary)
		}
	}

	gotFirst, err := store.GetScheduler(ctx, first.Summary.ID)
	if err != nil {
		t.Fatalf("GetScheduler(first) error = %v", err)
	}
	if gotFirst.Summary.TriggerCount != 1 || gotFirst.Summary.RunCount != 1 || !gotFirst.Summary.LatestRunAt.Equal(runTime) {
		t.Fatalf("first summary counts = %+v, want trigger=1 run=1 latest=%v", gotFirst.Summary, runTime)
	}
	gotSecond, err := store.GetScheduler(ctx, second.Summary.ID)
	if err != nil {
		t.Fatalf("GetScheduler(second) error = %v", err)
	}
	if gotSecond.Summary.TriggerCount != 2 || gotSecond.Summary.RunCount != 0 {
		t.Fatalf("second summary counts = %+v, want trigger=2 run=0", gotSecond.Summary)
	}
}
