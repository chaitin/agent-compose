package configstore

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	storagesqlite "github.com/chaitin/agent-compose/pkg/storage/sqlite"
)

func newSchedulerRunChangeTestStore(t *testing.T, schedulerIDs ...string) *ConfigStore {
	t.Helper()
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	for _, schedulerID := range schedulerIDs {
		if _, err := upsertNativeTestScheduler(ctx, store, domain.Scheduler{
			Summary: domain.SchedulerSummary{
				ID: schedulerID, Name: schedulerID, Runtime: domain.SchedulerRuntimeScheduler,
				ProjectID: "project-1", AgentName: schedulerID, ProjectSchedulerID: "scheduler-" + schedulerID,
			},
			Script: "function main() {}",
		}); err != nil {
			t.Fatalf("upsert scheduler %s: %v", schedulerID, err)
		}
	}
	return store
}

func changedRunIDs(t *testing.T, store *ConfigStore, filter schedulers.SchedulerRunChangeFilter) ([]string, []int64) {
	t.Helper()
	runs, err := store.ListSchedulerRunsChangedAfter(context.Background(), filter)
	if err != nil {
		t.Fatalf("list changed runs: %v", err)
	}
	ids := make([]string, 0, len(runs))
	seqs := make([]int64, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.ID)
		seqs = append(seqs, run.ChangeSeq)
	}
	return ids, seqs
}

func currentChangeSeq(t *testing.T, store *ConfigStore) int64 {
	t.Helper()
	seq, err := store.CurrentSchedulerRunChangeSeq(context.Background())
	if err != nil {
		t.Fatalf("current change seq: %v", err)
	}
	return seq
}

func TestSchedulerRunWritesAdvanceChangeSequenceInCommitOrder(t *testing.T) {
	ctx := context.Background()
	store := newSchedulerRunChangeTestStore(t, "scheduler-a", "scheduler-b")
	if seq := currentChangeSeq(t, store); seq != 0 {
		t.Fatalf("change seq before any write = %d, want 0", seq)
	}
	startedAt := time.UnixMilli(1_720_000_000_000).UTC()
	runA := domain.SchedulerRunSummary{ID: "run-a", SchedulerID: "scheduler-a", TriggerID: "trigger-a", Status: domain.SchedulerRunStatusRunning, StartedAt: startedAt}
	runB := domain.SchedulerRunSummary{ID: "run-b", SchedulerID: "scheduler-b", TriggerID: "trigger-b", Status: domain.SchedulerRunStatusRunning, StartedAt: startedAt}
	if err := store.CreateSchedulerRun(ctx, runA); err != nil {
		t.Fatalf("create run-a: %v", err)
	}
	if err := store.CreateSchedulerRun(ctx, runB); err != nil {
		t.Fatalf("create run-b: %v", err)
	}
	runA.Status, runA.ResultJSON = domain.SchedulerRunStatusSucceeded, `{"finalText":"done"}`
	if err := store.UpdateSchedulerRun(ctx, runA); err != nil {
		t.Fatalf("update run-a: %v", err)
	}
	if seq := currentChangeSeq(t, store); seq != 3 {
		t.Fatalf("change seq after three writes = %d, want 3", seq)
	}

	all := schedulers.SchedulerRunChangeFilter{SchedulerIDs: []string{"scheduler-a", "scheduler-b"}, RequireTrigger: true, ThroughChangeSeq: 3, Limit: 10}
	ids, seqs := changedRunIDs(t, store, all)
	// run-a was rewritten last, so it now sorts after run-b and appears once.
	if len(ids) != 2 || ids[0] != "run-b" || ids[1] != "run-a" || seqs[0] != 2 || seqs[1] != 3 {
		t.Fatalf("changed runs = %v seqs=%v, want [run-b run-a] [2 3]", ids, seqs)
	}
	after := all
	after.AfterChangeSeq = 2
	if ids, _ := changedRunIDs(t, store, after); len(ids) != 1 || ids[0] != "run-a" {
		t.Fatalf("runs changed after 2 = %v, want [run-a]", ids)
	}
	after.AfterChangeSeq = 3
	if ids, _ := changedRunIDs(t, store, after); len(ids) != 0 {
		t.Fatalf("runs changed after 3 = %v, want none", ids)
	}
	byTrigger := all
	byTrigger.TriggerID = "trigger-b"
	if ids, _ := changedRunIDs(t, store, byTrigger); len(ids) != 1 || ids[0] != "run-b" {
		t.Fatalf("runs changed for trigger-b = %v, want [run-b]", ids)
	}
}

func TestSchedulerEventAdvancesRunChangeSequenceOnlyForNewSandboxLink(t *testing.T) {
	ctx := context.Background()
	store := newSchedulerRunChangeTestStore(t, "scheduler-a")
	startedAt := time.UnixMilli(1_720_000_000_000).UTC()
	if err := store.CreateSchedulerRun(ctx, domain.SchedulerRunSummary{ID: "run-a", SchedulerID: "scheduler-a", TriggerID: "trigger-a", Status: domain.SchedulerRunStatusRunning, StartedAt: startedAt}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	filter := schedulers.SchedulerRunChangeFilter{SchedulerIDs: []string{"scheduler-a"}, RequireTrigger: true, AfterChangeSeq: 1, ThroughChangeSeq: 1, Limit: 10}
	addEvent := func(id, sandboxID, runID string) {
		t.Helper()
		if err := store.AddSchedulerEvent(ctx, domain.SchedulerEvent{
			ID: id, SchedulerID: "scheduler-a", RunID: runID, TriggerID: "trigger-a", Type: "scheduler.agent.completed",
			LinkedSandboxID: sandboxID, CreatedAt: startedAt.Add(time.Second),
		}); err != nil {
			t.Fatalf("add event %s: %v", id, err)
		}
	}

	addEvent("event-log", "", "run-a")
	if ids, _ := changedRunIDs(t, store, filter); len(ids) != 0 || currentChangeSeq(t, store) != 1 {
		t.Fatalf("an event without a sandbox changed the run: %v", ids)
	}

	addEvent("event-ready", "sandbox-1", "run-a")
	filter.ThroughChangeSeq = currentChangeSeq(t, store)
	ids, seqs := changedRunIDs(t, store, filter)
	if len(ids) != 1 || ids[0] != "run-a" || seqs[0] != 2 {
		t.Fatalf("first sandbox link: changed runs = %v seqs=%v, want [run-a] [2]", ids, seqs)
	}

	addEvent("event-completed", "sandbox-1", "run-a")
	if seq := currentChangeSeq(t, store); seq != 2 {
		t.Fatalf("repeating an existing sandbox link advanced the sequence to %d", seq)
	}

	addEvent("event-second-sandbox", "sandbox-2", "run-a")
	filter.AfterChangeSeq = 2
	filter.ThroughChangeSeq = currentChangeSeq(t, store)
	if ids, seqs := changedRunIDs(t, store, filter); len(ids) != 1 || seqs[0] != 3 {
		t.Fatalf("second sandbox link: changed runs = %v seqs=%v, want one run at 3", ids, seqs)
	}
	sandboxes, err := store.ListSchedulerRunSandboxIDs(ctx, []schedulers.SchedulerRunKey{{SchedulerID: "scheduler-a", RunID: "run-a"}})
	if err != nil || len(sandboxes[schedulers.SchedulerRunKey{SchedulerID: "scheduler-a", RunID: "run-a"}]) != 2 {
		t.Fatalf("sandbox ids = %v err=%v, want both linked sandboxes", sandboxes, err)
	}

	// An event may reference a run that is not recorded; it is kept without
	// failing the write.
	addEvent("event-unknown-run", "sandbox-3", "run-missing")
	events, err := store.ListSchedulerEvents(ctx, "scheduler-a", 10)
	if err != nil || len(events) != 5 {
		t.Fatalf("events = %d err=%v, want 5", len(events), err)
	}
}

func TestSchedulerRunChangeScanBoundsAndDeferredUpdates(t *testing.T) {
	ctx := context.Background()
	store := newSchedulerRunChangeTestStore(t, "scheduler-a")
	assertSchedulerRunChangeBounds(t, ctx, store, "scheduler-a")
}

func assertSchedulerRunChangeBounds(t *testing.T, ctx context.Context, store *ConfigStore, schedulerID string) {
	t.Helper()
	before := currentChangeSeq(t, store)
	run := domain.SchedulerRunSummary{ID: "bounded-run", SchedulerID: schedulerID, TriggerID: "trigger-a", Status: domain.SchedulerRunStatusRunning, StartedAt: time.Unix(500, 0).UTC()}
	if err := store.CreateSchedulerRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	filter := schedulers.SchedulerRunChangeFilter{SchedulerIDs: []string{schedulerID}, RequireTrigger: true, AfterChangeSeq: before, ThroughChangeSeq: 0, Limit: 10}
	if ids, _ := changedRunIDs(t, store, filter); len(ids) != 0 {
		t.Fatalf("zero bound returned %v", ids)
	}
	filter.ThroughChangeSeq = currentChangeSeq(t, store)
	if ids, _ := changedRunIDs(t, store, filter); len(ids) != 1 {
		t.Fatalf("inclusive bound returned %v", ids)
	}
	run.Status = domain.SchedulerRunStatusSucceeded
	if err := store.UpdateSchedulerRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if ids, _ := changedRunIDs(t, store, filter); len(ids) != 0 {
		t.Fatalf("updated row should be deferred: %v", ids)
	}
	filter.AfterChangeSeq = filter.ThroughChangeSeq
	filter.ThroughChangeSeq = currentChangeSeq(t, store)
	rows, err := store.ListSchedulerRunsChangedAfter(ctx, filter)
	if err != nil || len(rows) != 1 || rows[0].Status != domain.SchedulerRunStatusSucceeded {
		t.Fatalf("next scan = %+v err=%v", rows, err)
	}
	filter.AfterChangeSeq = filter.ThroughChangeSeq
	if ids, _ := changedRunIDs(t, store, filter); len(ids) != 0 {
		t.Fatalf("exclusive lower bound returned %v", ids)
	}
}

func BenchmarkSchedulerRunChangeWrites(b *testing.B) {
	ctx := context.Background()
	startedAt := time.UnixMilli(1_720_000_000_000).UTC()
	newBenchStore := func(b *testing.B) *ConfigStore {
		b.Helper()
		db, err := storagesqlite.Open(filepath.Join(b.TempDir(), "bench.db"), 5*time.Second)
		if err != nil {
			b.Fatalf("open bench db: %v", err)
		}
		b.Cleanup(func() { _ = db.Close() })
		store := FromDB(db.DB())
		if _, err := upsertNativeTestScheduler(ctx, store, domain.Scheduler{
			Summary: domain.SchedulerSummary{
				ID: "scheduler-bench", Name: "scheduler-bench", Runtime: domain.SchedulerRuntimeScheduler,
				ProjectID: "project-bench", AgentName: "worker", ProjectSchedulerID: "scheduler-bench",
			},
			Script: "function main() {}",
		}); err != nil {
			b.Fatalf("upsert scheduler: %v", err)
		}
		return store
	}

	b.Run("CreateSchedulerRun", func(b *testing.B) {
		store := newBenchStore(b)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := store.CreateSchedulerRun(ctx, domain.SchedulerRunSummary{
				ID: fmt.Sprintf("run-%d", i), SchedulerID: "scheduler-bench", TriggerID: "trigger-a",
				Status: domain.SchedulerRunStatusRunning, StartedAt: startedAt,
			}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("UpdateSchedulerRun", func(b *testing.B) {
		store := newBenchStore(b)
		run := domain.SchedulerRunSummary{
			ID: "run-hot", SchedulerID: "scheduler-bench", TriggerID: "trigger-a",
			Status: domain.SchedulerRunStatusRunning, StartedAt: startedAt,
		}
		if err := store.CreateSchedulerRun(ctx, run); err != nil {
			b.Fatal(err)
		}
		run.Status = domain.SchedulerRunStatusSucceeded
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			run.DurationMs = int64(i)
			if err := store.UpdateSchedulerRun(ctx, run); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("AddSchedulerEvent_RepeatedSandboxLink", func(b *testing.B) {
		store := newBenchStore(b)
		if err := store.CreateSchedulerRun(ctx, domain.SchedulerRunSummary{
			ID: "run-linked", SchedulerID: "scheduler-bench", TriggerID: "trigger-a",
			Status: domain.SchedulerRunStatusRunning, StartedAt: startedAt,
		}); err != nil {
			b.Fatal(err)
		}
		if err := store.AddSchedulerEvent(ctx, domain.SchedulerEvent{
			ID: "event-seed", SchedulerID: "scheduler-bench", RunID: "run-linked", TriggerID: "trigger-a",
			Type: "scheduler.agent.started", LinkedSandboxID: "sandbox-1", CreatedAt: startedAt,
		}); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := store.AddSchedulerEvent(ctx, domain.SchedulerEvent{
				ID: fmt.Sprintf("event-repeat-%d", i), SchedulerID: "scheduler-bench", RunID: "run-linked", TriggerID: "trigger-a",
				Type: "scheduler.rpc.completed", LinkedSandboxID: "sandbox-1", CreatedAt: startedAt,
			}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("AddSchedulerEvent_NoSandboxLink", func(b *testing.B) {
		store := newBenchStore(b)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := store.AddSchedulerEvent(ctx, domain.SchedulerEvent{
				ID: fmt.Sprintf("event-plain-%d", i), SchedulerID: "scheduler-bench", RunID: "run-linked", TriggerID: "trigger-a",
				Type: "scheduler.log", CreatedAt: startedAt,
			}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
