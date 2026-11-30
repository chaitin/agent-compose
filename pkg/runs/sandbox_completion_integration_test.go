package runs

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestIntegrationSandboxReuseWaitsForRetainedCompletion(t *testing.T) {
	for _, mode := range []string{"explicit", "sticky"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newControllerRunFixture(t)
			store := &sandboxCompletionFaultStore{fakeControllerStore: fixture.configDB, err: errors.New("completion write unavailable")}
			sandbox, err := fixture.store.CreateSandbox(fixture.ctx, "shared", "", "docker", "guest:latest", "", domain.SandboxTypeManual, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			sandbox.Summary.VMStatus = domain.VMStatusRunning
			if err := fixture.store.UpdateSandbox(fixture.ctx, sandbox); err != nil {
				t.Fatal(err)
			}
			run := domain.ProjectRunRecord{RunID: "older-run", ProjectID: "project-1", AgentID: "agent-1", AgentName: "worker", SandboxID: sandbox.Summary.ID, Status: domain.ProjectRunStatusRunning}
			if _, err := store.CreateProjectRun(fixture.ctx, run); err != nil {
				t.Fatal(err)
			}
			next := run
			next.RunID, next.SandboxID, next.Status = "newer-run", "", domain.ProjectRunStatusPending
			if _, err := store.CreateProjectRun(fixture.ctx, next); err != nil {
				t.Fatal(err)
			}
			manager := NewCompletionManager(CompletionManagerDeps{Store: store, Sandboxes: fixture.store, Lifecycle: controllerCompletionStopper{controller: fixture.controller}})
			fixture.controller.configDB, fixture.controller.completion = store, manager
			if _, err := manager.Complete(fixture.ctx, TransitionRequest{RunID: run.RunID, SandboxID: run.SandboxID, Status: domain.ProjectRunStatusSucceeded}); !errors.Is(err, store.err) {
				t.Fatalf("first completion write = %v; want injected failure", err)
			}
			if _, err := store.GetProjectRunCompletion(fixture.ctx, run.RunID); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("failed write left a durable completion: %v", err)
			}
			fixture.configDB.bindings = map[string]domain.SchedulerBinding{
				"scheduler-1/trigger-1": {SchedulerID: "scheduler-1", TriggerID: "trigger-1", SandboxID: run.SandboxID},
			}
			var reuseErr error
			if mode == "explicit" {
				_, reuseErr = fixture.controller.ensureProjectRunSandbox(fixture.ctx, next, Preparation{}, RunAgentRequest{SandboxID: run.SandboxID})
			} else {
				_, _, _, reuseErr = fixture.controller.resolveStickySchedulerBinding(fixture.ctx, fixture.configDB, stickyBindingKey{SchedulerID: "scheduler-1", TriggerID: "trigger-1"})
			}
			if !errors.Is(reuseErr, domain.ErrFailedPrecondition) {
				t.Fatalf("sandbox reuse = %v; want failed precondition while the older result is retained", reuseErr)
			}
			storedNext, err := store.GetProjectRun(fixture.ctx, next.RunID)
			if err != nil || storedNext.SandboxID != "" || fixture.driver.started || fixture.driver.stopped {
				t.Fatalf("refused reuse changed sandbox ownership or runtime: run=%#v err=%v started=%v stopped=%v", storedNext, err, fixture.driver.started, fixture.driver.stopped)
			}
			// Advance the retry clock without sleeping. Once staging succeeds,
			// reuse must remain blocked by the durable completion until cleanup.
			store.err = nil
			retryAt := time.Now().UTC().Add(time.Hour)
			manager.now = func() time.Time { return retryAt }
			manager.stageDueCompletions(fixture.ctx)
			if id, pending, err := fixture.controller.pendingCompletionForSandbox(fixture.ctx, run.SandboxID); err != nil || !pending || id != run.RunID {
				t.Fatalf("durable completion lost sandbox ownership: %q, %v, %v", id, pending, err)
			}
			completed, err := manager.process(fixture.ctx, run.RunID)
			if err != nil || completed.Status != domain.ProjectRunStatusSucceeded || !fixture.driver.stopped {
				t.Fatalf("completion cleanup = %#v, %v; stopped=%v", completed, err, fixture.driver.stopped)
			}
			if id, pending, err := fixture.controller.pendingCompletionForSandbox(fixture.ctx, run.SandboxID); err != nil || pending || id != "" {
				t.Fatalf("finished completion still blocks reuse: %q, %v, %v", id, pending, err)
			}
		})
	}
}

type sandboxCompletionFaultStore struct {
	*fakeControllerStore
	CompletionStore
	err    error
	staged *domain.ProjectRunCompletionRecord
}

func (s *sandboxCompletionFaultStore) GetProjectRun(ctx context.Context, runID string) (domain.ProjectRunRecord, error) {
	return s.fakeControllerStore.GetProjectRun(ctx, runID)
}

func (s *sandboxCompletionFaultStore) StageProjectRunCompletion(ctx context.Context, record domain.ProjectRunCompletionRecord, events []domain.ProjectRunEventRecord) (domain.ProjectRunCompletionRecord, bool, error) {
	if s.err != nil {
		return domain.ProjectRunCompletionRecord{}, false, s.err
	}
	s.staged = &record
	return record, true, nil
}

func (s *sandboxCompletionFaultStore) GetProjectRunCompletion(context.Context, string) (domain.ProjectRunCompletionRecord, error) {
	if s.staged == nil {
		return domain.ProjectRunCompletionRecord{}, sql.ErrNoRows
	}
	return *s.staged, nil
}

func (s *sandboxCompletionFaultStore) ProjectRunCompletionForSandbox(ctx context.Context, sandboxID string) (string, bool, error) {
	if s.staged == nil {
		return "", false, nil
	}
	run, err := s.GetProjectRun(ctx, s.staged.RunID)
	return run.RunID, err == nil && run.SandboxID == sandboxID, err
}

func (s *sandboxCompletionFaultStore) FinalizeProjectRunCompletion(ctx context.Context, run domain.ProjectRunRecord, _ domain.ProjectRunEventRecord) (domain.ProjectRunRecord, error) {
	updated, err := s.UpdateProjectRun(ctx, run)
	if err == nil {
		s.staged = nil
	}
	return updated, err
}
