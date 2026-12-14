package configstore

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

// TestPostgresSchedulerRunChangeSequenceIntegration proves the property the
// incremental StreamSchedulerRuns contract depends on under real concurrency:
// a reader that advances its cursor to the largest change_seq it has seen never
// misses a write that commits later. It also covers creating the counter row
// from concurrent first writes.
func TestPostgresSchedulerRunChangeSequenceIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	store := openPostgresStore(t, ctx)
	project, err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID: "project-change-seq", Name: "change-seq", SourcePath: "/tmp/change-seq", SourceJSON: `{}`, CurrentRevision: 1,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	createRunEventTestAgent(t, runEventTestAgentSpec{Ctx: ctx, Store: store, ProjectID: project.ID, AgentName: "worker"})
	scheduler, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ProjectID: project.ID, SchedulerID: "scheduler-change-seq", AgentName: "worker", Revision: 1, Enabled: true, SpecJSON: `{}`,
	})
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	if seq, err := store.CurrentSchedulerRunChangeSeq(ctx); err != nil || seq != 0 {
		t.Fatalf("change seq before any write = %d err=%v, want 0", seq, err)
	}

	const writers, runsPerWriter = 8, 15
	startedAt := time.UnixMilli(1_720_000_000_000).UTC()
	done := make(chan struct{})
	var writeWG sync.WaitGroup
	writeErrs := make(chan error, writers)
	for w := 0; w < writers; w++ {
		writeWG.Add(1)
		go func(w int) {
			defer writeWG.Done()
			for i := 0; i < runsPerWriter; i++ {
				run := domain.SchedulerRunSummary{
					ID: fmt.Sprintf("run-%d-%d", w, i), SchedulerID: scheduler.ID, TriggerID: "trigger",
					Status: domain.SchedulerRunStatusRunning, StartedAt: startedAt,
				}
				if err := store.CreateSchedulerRun(ctx, run); err != nil {
					writeErrs <- fmt.Errorf("create %s: %w", run.ID, err)
					return
				}
				if err := store.AddSchedulerEvent(ctx, domain.SchedulerEvent{
					ID:              fmt.Sprintf("event-%d-%d", w, i),
					SchedulerID:     scheduler.ID,
					RunID:           run.ID,
					TriggerID:       "trigger",
					Type:            "scheduler.agent.started",
					LinkedSandboxID: fmt.Sprintf("sandbox-%d-%d", w, i),
					CreatedAt:       startedAt.Add(time.Second),
				}); err != nil {
					writeErrs <- fmt.Errorf("link sandbox %s: %w", run.ID, err)
					return
				}
				run.Status = domain.SchedulerRunStatusSucceeded
				if err := store.UpdateSchedulerRun(ctx, run); err != nil {
					writeErrs <- fmt.Errorf("update %s: %w", run.ID, err)
					return
				}
			}
		}(w)
	}
	go func() { writeWG.Wait(); close(done) }()

	// The reader keeps only the latest status it saw per run and advances to
	// the scan's starting bound on untruncated completion, matching
	// sendChangedSchedulerRunPages. Any write committed below an already-read
	// bound would leave that run RUNNING forever or missing from seen.
	filter := schedulers.SchedulerRunChangeFilter{SchedulerIDs: []string{scheduler.ID}, RequireTrigger: true, Limit: 7}
	seen := map[string]string{}
	read := func() {
		t.Helper()
		filter.ThroughChangeSeq = currentChangeSeq(t, store)
		for {
			runs, err := store.ListSchedulerRunsChangedAfter(ctx, filter)
			if err != nil {
				t.Fatalf("list changed runs: %v", err)
			}
			for _, run := range runs {
				if run.ChangeSeq <= filter.AfterChangeSeq || run.ChangeSeq > filter.ThroughChangeSeq {
					t.Fatalf("change seq %d returned outside (%d, %d]", run.ChangeSeq, filter.AfterChangeSeq, filter.ThroughChangeSeq)
				}
				filter.AfterChangeSeq = run.ChangeSeq
				seen[run.ID] = run.Status
			}
			if len(runs) < filter.Limit {
				filter.AfterChangeSeq = filter.ThroughChangeSeq
				return
			}
		}
	}
	for polling := true; polling; {
		select {
		case <-done:
			polling = false
		default:
			read()
		}
	}
	close(writeErrs)
	for err := range writeErrs {
		t.Fatal(err)
	}
	read()

	if len(seen) != writers*runsPerWriter {
		t.Fatalf("reader saw %d runs, want %d", len(seen), writers*runsPerWriter)
	}
	keys := make([]schedulers.SchedulerRunKey, 0, len(seen))
	for id, status := range seen {
		if status != domain.SchedulerRunStatusSucceeded {
			t.Fatalf("run %s last seen as %q: a committed change was skipped", id, status)
		}
		keys = append(keys, schedulers.SchedulerRunKey{SchedulerID: scheduler.ID, RunID: id})
	}
	sandboxes, err := store.ListSchedulerRunSandboxIDs(ctx, keys)
	if err != nil {
		t.Fatalf("list run sandboxes: %v", err)
	}
	for _, key := range keys {
		if len(sandboxes[key]) != 1 {
			t.Fatalf("run %s sandboxes = %v, want 1 linked sandbox", key.RunID, sandboxes[key])
		}
	}
	if seq, err := store.CurrentSchedulerRunChangeSeq(ctx); err != nil || seq != int64(3*writers*runsPerWriter) {
		t.Fatalf("change seq = %d err=%v, want %d", seq, err, 3*writers*runsPerWriter)
	}
	assertSchedulerRunChangeBounds(t, ctx, store, scheduler.ID)
}
