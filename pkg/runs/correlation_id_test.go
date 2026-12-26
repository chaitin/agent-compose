package runs

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

type concurrentRunStoreFake struct {
	mu           sync.Mutex
	project      domain.ProjectRecord
	revision     domain.ProjectRevisionRecord
	projectAgent domain.ProjectAgentRecord
	runs         map[string]domain.ProjectRunRecord
}

func (s *concurrentRunStoreFake) GetProject(context.Context, string) (domain.ProjectRecord, error) {
	return s.project, nil
}

func (s *concurrentRunStoreFake) GetProjectRevision(context.Context, string, int64) (domain.ProjectRevisionRecord, error) {
	return s.revision, nil
}

func (s *concurrentRunStoreFake) GetProjectAgent(context.Context, string, string) (domain.ProjectAgentRecord, error) {
	return s.projectAgent, nil
}

func (s *concurrentRunStoreFake) CreateProjectRun(_ context.Context, run domain.ProjectRunRecord) (domain.ProjectRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.runs[run.RunID]; ok {
		return existing, sql.ErrNoRows
	}
	s.runs[run.RunID] = run
	return run, nil
}

func (s *concurrentRunStoreFake) CreateProjectRunWithEvents(_ context.Context, run domain.ProjectRunRecord, _ []domain.ProjectRunEventRecord) (domain.ProjectRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Mirrors ON CONFLICT(run_id) DO NOTHING: returns the first committed row unchanged.
	if existing, ok := s.runs[run.RunID]; ok {
		return existing, nil
	}
	s.runs[run.RunID] = run
	return run, nil
}

func (s *concurrentRunStoreFake) GetProjectRun(_ context.Context, runID string) (domain.ProjectRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, ok := s.runs[runID]
	if !ok {
		return domain.ProjectRunRecord{}, sql.ErrNoRows
	}
	return run, nil
}

func (s *concurrentRunStoreFake) UpdateProjectRun(_ context.Context, run domain.ProjectRunRecord) (domain.ProjectRunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing := s.runs[run.RunID]
	// Mirror storage immutability of correlation_id on update.
	run.CorrelationID = existing.CorrelationID
	s.runs[run.RunID] = run
	return run, nil
}

func (s *concurrentRunStoreFake) UpdateProjectRunWithEvents(ctx context.Context, run domain.ProjectRunRecord, _ []domain.ProjectRunEventRecord) (domain.ProjectRunRecord, error) {
	return s.UpdateProjectRun(ctx, run)
}

func newCorrelationTestStore() *concurrentRunStoreFake {
	return &concurrentRunStoreFake{
		project: domain.ProjectRecord{ID: "project-1", Name: "Project 1", CurrentRevision: 1},
		revision: domain.ProjectRevisionRecord{
			ProjectID: "project-1",
			Revision:  1,
			SpecJSON:  `{"name":"project-1","agents":[{"name":"worker","provider":"codex","image":"guest:latest","driver":{"name":"docker"},"enabled":true}]}`,
		},
		projectAgent: domain.ProjectAgentRecord{
			ProjectID: "project-1", AgentName: "worker", ID: "agent-1", Driver: "docker", Image: "guest:latest",
		},
		runs: map[string]domain.ProjectRunRecord{},
	}
}

func TestStartProjectRunCorrelationID(t *testing.T) {
	f := newControllerRunFixture(t)
	req := commandRunRequest()
	req.CorrelationID = "invalid group"
	if _, err := f.controller.StartProjectRun(f.ctx, req); !errors.Is(err, ErrInvalidRequest) || len(f.configDB.runs) != 0 {
		t.Fatalf("invalid id: err=%v runs=%d", err, len(f.configDB.runs))
	}
	req.CorrelationID = " task-123 "
	req.ClientRequestID = "request-1"
	first, err := f.controller.StartProjectRun(f.ctx, req)
	if err != nil || first.Run.CorrelationID != "task-123" {
		t.Fatalf("first group=%q err=%v", first.Run.CorrelationID, err)
	}
	// Valid replay with a different group keeps the original run's group.
	req.CorrelationID = "other"
	replay, err := f.controller.StartProjectRun(f.ctx, req)
	if err != nil || replay.Run.RunID != first.Run.RunID || replay.Run.CorrelationID != "task-123" || replay.AdmittedRequest.CorrelationID != "task-123" {
		t.Fatalf("replay run=%q group=%q admitted=%q err=%v", replay.Run.RunID, replay.Run.CorrelationID, replay.AdmittedRequest.CorrelationID, err)
	}
	// Malformed correlation_id is rejected consistently even on idempotent replay.
	req.CorrelationID = "invalid replay group"
	if _, err := f.controller.StartProjectRun(f.ctx, req); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("invalid replay group error = %v, want ErrInvalidRequest", err)
	}
}

func TestCoordinatorGeneratesInheritsAndPreservesCorrelationID(t *testing.T) {
	ctx := context.Background()
	store := newCorrelationTestStore()
	coord := NewCoordinator(store, func(projectID, agentName, source, idempotencyKey string) (string, error) {
		return strings.Join([]string{projectID, agentName, source, idempotencyKey}, ":"), nil
	})

	// 1. Standalone runs generate distinct non-empty CorrelationIDs.
	standalone1, err := coord.BeginRun(ctx, StartRequest{ProjectID: "project-1", AgentName: "worker", Source: domain.ProjectRunSourceManual, Prompt: "hello"})
	if err != nil {
		t.Fatalf("BeginRun standalone1: %v", err)
	}
	standalone2, err := coord.BeginRun(ctx, StartRequest{ProjectID: "project-1", AgentName: "worker", Source: domain.ProjectRunSourceManual, Prompt: "hello"})
	if err != nil {
		t.Fatalf("BeginRun standalone2: %v", err)
	}
	if standalone1.CorrelationID == "" || standalone2.CorrelationID == "" || standalone1.CorrelationID == standalone2.CorrelationID {
		t.Fatalf("standalone correlation IDs = %q / %q, want distinct non-empty IDs", standalone1.CorrelationID, standalone2.CorrelationID)
	}

	// 2. Child run from SchedulerRun inherits CorrelationID and SchedulerRunID.
	child, err := coord.BeginRun(ctx, StartRequest{
		ProjectID:      "project-1",
		AgentName:      "worker",
		Source:         domain.ProjectRunSourceScheduler,
		SchedulerID:    "sched-1",
		SchedulerRunID: "srun-1",
		CorrelationID:  "corr-sched-1",
		Prompt:         "child work",
	})
	if err != nil {
		t.Fatalf("BeginRun child: %v", err)
	}
	if child.CorrelationID != "corr-sched-1" || child.SchedulerRunID != "srun-1" {
		t.Fatalf("child run = %+v", child)
	}

	// 3. Invocation child run inherits CorrelationID with empty SchedulerRunID.
	invChild, err := coord.BeginRun(ctx, StartRequest{
		ProjectID:     "project-1",
		AgentName:     "worker",
		Source:        domain.ProjectRunSourceScheduler,
		SchedulerID:   "sched-1",
		CorrelationID: "corr-invoke-1",
		Prompt:        "invoke work",
	})
	if err != nil {
		t.Fatalf("BeginRun invChild: %v", err)
	}
	if invChild.CorrelationID != "corr-invoke-1" || invChild.SchedulerRunID != "" {
		t.Fatalf("invChild = %+v, want CorrelationID=corr-invoke-1 and empty SchedulerRunID", invChild)
	}

	// 4. Concurrent keyed replay preserves original CorrelationID under -race.
	const callers = 8
	got := make([]domain.ProjectRunRecord, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			got[idx], errs[idx] = coord.BeginRun(ctx, StartRequest{
				ProjectID:       "project-1",
				AgentName:       "worker",
				Source:          domain.ProjectRunSourceAPI,
				ClientRequestID: "idem-run-1",
				Prompt:          "work",
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d BeginRun: %v", i, err)
		}
		if got[i].RunID != got[0].RunID || got[i].CorrelationID != got[0].CorrelationID || got[i].CorrelationID == "" {
			t.Fatalf("caller %d got (%q, %q), want (%q, %q)", i, got[i].RunID, got[i].CorrelationID, got[0].RunID, got[0].CorrelationID)
		}
	}

	// 5. Transitions preserve CorrelationID.
	running, err := coord.MarkRunning(ctx, got[0].RunID, "sbx-1")
	if err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}
	succeeded, err := coord.MarkSucceeded(ctx, TransitionRequest{RunID: got[0].RunID, Output: "ok"})
	if err != nil {
		t.Fatalf("MarkSucceeded: %v", err)
	}
	if running.CorrelationID != got[0].CorrelationID || succeeded.CorrelationID != got[0].CorrelationID {
		t.Fatalf("correlation_id changed across transitions: orig=%q running=%q succeeded=%q", got[0].CorrelationID, running.CorrelationID, succeeded.CorrelationID)
	}
}
