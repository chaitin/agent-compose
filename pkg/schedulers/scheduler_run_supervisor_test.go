package schedulers

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestRunExecutorCancellationWritesCanceledTerminalState(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	store := &cancelRunStore{}
	engine := &cancelRunEngine{started: make(chan struct{})}
	var events []string
	artifactsDir := t.TempDir()
	executor := NewRunExecutor(RunExecutorDependencies{
		Store:       store,
		Engine:      engine,
		HostFactory: func(domain.Scheduler, RuntimeExecutionContext, TriggerEventMetadata) RunHost { return nil },
		ArtifactsDir: func(schedulerID, runID string) string {
			return filepath.Join(artifactsDir, schedulerID, runID)
		},
		WriteArtifact: func(string, string, string) error { return nil },
		AddSchedulerEvent: func(_ context.Context, event SchedulerEventInput) error {
			eventType := event.EventType
			events = append(events, eventType)
			return nil
		},
	})
	result := make(chan domain.SchedulerRunSummary, 1)
	errResult := make(chan error, 1)
	go func() {
		run, err := executor.Run(ctx, RunTriggerRequest{
			Scheduler: domain.Scheduler{
				Summary: domain.SchedulerSummary{ID: "scheduler-1", Runtime: domain.SchedulerRuntimeScheduler},
				Script:  "function main() {}",
			},
			PayloadJSON: `{}`,
			Source:      "manual",
		})
		result <- run
		errResult <- err
	}()

	<-engine.started
	cancel(errors.New("user stop"))
	run := <-result
	if err := <-errResult; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if run.Status != domain.SchedulerRunStatusCanceled || run.Error != "user stop" {
		t.Fatalf("run = %#v", run)
	}
	if len(store.updated) != 1 || store.updated[0].Status != domain.SchedulerRunStatusCanceled {
		t.Fatalf("updated runs = %#v", store.updated)
	}
	if !slices.Contains(events, "scheduler.run.canceled") || slices.Contains(events, "scheduler.run.failed") {
		t.Fatalf("events = %#v", events)
	}
}

func TestSchedulerRunSupervisorRunReturnsFinalResult(t *testing.T) {
	store := newSupervisorRunStore()
	supervisor := newSchedulerRunSupervisor(schedulerRunSupervisorDependencies{
		RootCtx: context.Background(),
		Store:   store,
		LoadSchedulerForRun: func(context.Context, string, string) (domain.Scheduler, *domain.SchedulerTrigger, error) {
			return domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1"}}, nil, nil
		},
		Prepare: func(_ context.Context, req RunTriggerRequest) (PreparedRun, error) {
			scheduler := req.Scheduler
			return PreparedRun{Scheduler: scheduler, Run: domain.SchedulerRunSummary{ID: "run-success", SchedulerID: scheduler.Summary.ID, Status: domain.SchedulerRunStatusRunning}}, nil
		},
		Execute: func(_ context.Context, prepared PreparedRun) (domain.SchedulerRunSummary, error) {
			run := prepared.Run
			run.Status = domain.SchedulerRunStatusSucceeded
			run.ResultJSON = `{"ok":true}`
			store.set(run)
			return run, nil
		},
	})

	run, err := supervisor.RunScheduler(context.Background(), SchedulerRunRequest{SchedulerID: "scheduler-1", TriggerID: "trigger-1"})
	if err != nil || run.Status != domain.SchedulerRunStatusSucceeded || run.ResultJSON != `{"ok":true}` {
		t.Fatalf("Run run=%#v err=%v", run, err)
	}
}

// TestSchedulerRunSupervisorAbortsPreparedRunWhenAckFails covers the
// non-webhook event door: when the delivery ack does not confirm settlement,
// the prepared run must be discarded, never executed.
func TestSchedulerRunSupervisorAbortsPreparedRunWhenAckFails(t *testing.T) {
	cases := []struct {
		name   string
		ackErr error
	}{
		{name: "claim lost", ackErr: fmt.Errorf("mark event published: %w", events.ErrEventClaimLost)},
		{name: "settlement write failed", ackErr: errors.New("mark event published: database is locked")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			executed, aborted := 0, 0
			abortReason := ""
			supervisor := newSchedulerRunSupervisor(schedulerRunSupervisorDependencies{
				RootCtx: ctx,
				Prepare: func(_ context.Context, req RunTriggerRequest) (PreparedRun, error) {
					return PreparedRun{
						Scheduler: req.Scheduler,
						Trigger:   req.Trigger,
						Run: domain.SchedulerRunSummary{
							ID:          "run-claim-lost",
							SchedulerID: req.Scheduler.Summary.ID,
							Status:      domain.SchedulerRunStatusRunning,
						},
					}, nil
				},
				Execute: func(context.Context, PreparedRun) (domain.SchedulerRunSummary, error) {
					executed++
					return domain.SchedulerRunSummary{}, nil
				},
				Abort: func(_ context.Context, _ PreparedRun, reason string) {
					aborted++
					abortReason = reason
				},
			})
			_, err := supervisor.runTrigger(ctx, RunTriggerRequest{
				Scheduler: domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1"}},
				Source:    domain.TopicEventSourceWebhook,
			}, func(context.Context) error {
				return tc.ackErr
			})
			if !errors.Is(err, tc.ackErr) {
				t.Fatalf("runTrigger error = %v, want %v", err, tc.ackErr)
			}
			if executed != 0 || aborted != 1 {
				t.Fatalf("executed=%d aborted=%d, want 0 and 1", executed, aborted)
			}
			if abortReason != tc.ackErr.Error() {
				t.Fatalf("abort reason = %q, want %q", abortReason, tc.ackErr.Error())
			}
		})
	}
}

func TestSchedulerRunSupervisorRejectsEmptyTriggerWithoutPreparingRun(t *testing.T) {
	prepareCalls := 0
	supervisor := newSchedulerRunSupervisor(schedulerRunSupervisorDependencies{
		LoadSchedulerForRun: func(context.Context, string, string) (domain.Scheduler, *domain.SchedulerTrigger, error) {
			t.Fatal("empty trigger must be rejected before loading")
			return domain.Scheduler{}, nil, nil
		},
		Prepare: func(context.Context, RunTriggerRequest) (PreparedRun, error) {
			prepareCalls++
			return PreparedRun{}, nil
		},
	})
	if _, err := supervisor.RunScheduler(context.Background(), SchedulerRunRequest{SchedulerID: "scheduler-1"}); !errors.Is(err, domain.ErrRequired) || prepareCalls != 0 {
		t.Fatalf("empty trigger err=%v prepareCalls=%d", err, prepareCalls)
	}
}

func TestSchedulerRunSupervisorTimeoutCancelsExecution(t *testing.T) {
	store := newSupervisorRunStore()
	supervisor := newSchedulerRunSupervisor(schedulerRunSupervisorDependencies{
		RootCtx: context.Background(),
		Store:   store,
		LoadSchedulerForRun: func(context.Context, string, string) (domain.Scheduler, *domain.SchedulerTrigger, error) {
			return domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1"}}, nil, nil
		},
		Prepare: func(_ context.Context, req RunTriggerRequest) (PreparedRun, error) {
			scheduler := req.Scheduler
			return PreparedRun{Scheduler: scheduler, Run: domain.SchedulerRunSummary{ID: "run-timeout", SchedulerID: scheduler.Summary.ID, Status: domain.SchedulerRunStatusRunning}}, nil
		},
		Execute: func(ctx context.Context, prepared PreparedRun) (domain.SchedulerRunSummary, error) {
			<-ctx.Done()
			run := prepared.Run
			run.Status = domain.SchedulerRunStatusCanceled
			run.Error = context.Cause(ctx).Error()
			store.set(run)
			return run, nil
		},
	})

	run, err := supervisor.RunScheduler(context.Background(), SchedulerRunRequest{SchedulerID: "scheduler-1", TriggerID: "trigger-1", Timeout: 10 * time.Millisecond})
	if err != nil || run.Status != domain.SchedulerRunStatusCanceled || run.Error != errSchedulerRunTimedOut.Error() {
		t.Fatalf("Run run=%#v err=%v", run, err)
	}
}

func TestSchedulerRunSupervisorFallsBackToDefaultWhenRunTimeoutDependencyUnset(t *testing.T) {
	store := newSupervisorRunStore()
	hasDeadline := make(chan bool, 1)
	supervisor := newSchedulerRunSupervisor(schedulerRunSupervisorDependencies{
		RootCtx: context.Background(),
		Store:   store,
		LoadSchedulerForRun: func(context.Context, string, string) (domain.Scheduler, *domain.SchedulerTrigger, error) {
			return domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1"}}, nil, nil
		},
		Prepare: func(_ context.Context, req RunTriggerRequest) (PreparedRun, error) {
			scheduler := req.Scheduler
			return PreparedRun{Scheduler: scheduler, Run: domain.SchedulerRunSummary{ID: "run-default-timeout", SchedulerID: scheduler.Summary.ID, Status: domain.SchedulerRunStatusRunning}}, nil
		},
		Execute: func(ctx context.Context, prepared PreparedRun) (domain.SchedulerRunSummary, error) {
			_, ok := ctx.Deadline()
			hasDeadline <- ok
			run := prepared.Run
			run.Status = domain.SchedulerRunStatusSucceeded
			store.set(run)
			return run, nil
		},
	})

	if _, err := supervisor.RunScheduler(context.Background(), SchedulerRunRequest{SchedulerID: "scheduler-1", TriggerID: "trigger-1"}); err != nil {
		t.Fatalf("RunScheduler err=%v", err)
	}
	select {
	case ok := <-hasDeadline:
		if !ok {
			t.Fatal("expected the run context to fall back to the hard-coded default timeout when the RunTimeout dependency and overrides are unset, got no deadline")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Execute to observe the run context")
	}
}

func TestSchedulerRunSupervisorStopWaitsForExecutorTerminalState(t *testing.T) {
	store := newSupervisorRunStore()
	started := make(chan struct{})
	supervisor := newSchedulerRunSupervisor(schedulerRunSupervisorDependencies{
		RootCtx: context.Background(),
		Store:   store,
		LoadSchedulerForRun: func(context.Context, string, string) (domain.Scheduler, *domain.SchedulerTrigger, error) {
			return domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1"}}, nil, nil
		},
		Prepare: func(_ context.Context, req RunTriggerRequest) (PreparedRun, error) {
			scheduler, payloadJSON, source := req.Scheduler, req.PayloadJSON, req.Source
			run := domain.SchedulerRunSummary{ID: "run-1", SchedulerID: scheduler.Summary.ID, Status: domain.SchedulerRunStatusRunning, PayloadJSON: payloadJSON, TriggerSource: source}
			store.set(run)
			return PreparedRun{Scheduler: scheduler, Run: run, PayloadJSON: payloadJSON}, nil
		},
		Execute: func(ctx context.Context, prepared PreparedRun) (domain.SchedulerRunSummary, error) {
			close(started)
			<-ctx.Done()
			run := prepared.Run
			run.Status = domain.SchedulerRunStatusCanceled
			run.Error = context.Cause(ctx).Error()
			store.set(run)
			return run, nil
		},
	})

	created, err := supervisor.StartSchedulerRun(context.Background(), SchedulerRunRequest{SchedulerID: "scheduler-1", TriggerID: "trigger-1", PayloadJSON: `{"key":true}`})
	if err != nil || created.Status != domain.SchedulerRunStatusRunning {
		t.Fatalf("Start run=%#v err=%v", created, err)
	}
	<-started
	stopped, requested, err := supervisor.StopSchedulerRun(context.Background(), "scheduler-1", created.ID, "user stop")
	if err != nil || !requested || stopped.Status != domain.SchedulerRunStatusCanceled || stopped.Error != "user stop" {
		t.Fatalf("Stop run=%#v requested=%v err=%v", stopped, requested, err)
	}
	current, requested, err := supervisor.StopSchedulerRun(context.Background(), "scheduler-1", created.ID, "stop again")
	if err != nil || requested || current.Status != domain.SchedulerRunStatusCanceled || current.Error != "user stop" {
		t.Fatalf("second Stop run=%#v requested=%v err=%v", current, requested, err)
	}
	runs, err := supervisor.ListSchedulerRuns(context.Background(), "scheduler-1", 10)
	if err != nil || len(runs) != 1 || runs[0].ID != created.ID {
		t.Fatalf("List runs=%#v err=%v", runs, err)
	}
}

func TestSchedulerRunSupervisorStopsQJSPendingPromise(t *testing.T) {
	store := newSupervisorRunStore()
	host := &pendingPromiseRunHost{
		engineCancellationHost: engineCancellationHost{started: make(chan struct{})},
	}
	var (
		eventMu sync.Mutex
		events  []string
	)
	artifactsDir := t.TempDir()
	executor := NewRunExecutor(RunExecutorDependencies{
		Store:  store,
		Engine: &QJSSchedulerEngine{},
		HostFactory: func(domain.Scheduler, RuntimeExecutionContext, TriggerEventMetadata) RunHost {
			return host
		},
		ArtifactsDir: func(schedulerID, runID string) string {
			return filepath.Join(artifactsDir, schedulerID, runID)
		},
		WriteArtifact: func(string, string, string) error { return nil },
		AddSchedulerEvent: func(_ context.Context, event SchedulerEventInput) error {
			eventType := event.EventType
			eventMu.Lock()
			defer eventMu.Unlock()
			events = append(events, eventType)
			return nil
		},
	})
	scheduler := domain.Scheduler{
		Summary: domain.SchedulerSummary{ID: "scheduler-qjs-pending", Runtime: domain.SchedulerRuntimeScheduler},
		Script: `
scheduler.interval("pending", async function pending() {
  scheduler.log("callback started");
  await new Promise(function neverResolve() {});
}, 86400000);`,
	}
	trigger := &domain.SchedulerTrigger{ID: "pending", Kind: "interval"}
	supervisor := newSchedulerRunSupervisor(schedulerRunSupervisorDependencies{
		RootCtx: context.Background(),
		Store:   store,
		LoadSchedulerForRun: func(context.Context, string, string) (domain.Scheduler, *domain.SchedulerTrigger, error) {
			return scheduler, trigger, nil
		},
		Prepare: executor.Prepare,
		Execute: executor.Execute,
	})

	created, err := supervisor.StartSchedulerRun(context.Background(), SchedulerRunRequest{
		SchedulerID: scheduler.Summary.ID,
		TriggerID:   trigger.ID,
	})
	if err != nil || created.Status != domain.SchedulerRunStatusRunning {
		t.Fatalf("Start run=%#v err=%v", created, err)
	}
	select {
	case <-host.started:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler callback did not start")
	}

	stopCtx, cancelStop := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelStop()
	stopped, requested, err := supervisor.StopSchedulerRun(stopCtx, scheduler.Summary.ID, created.ID, "operator stop")
	if err != nil || !requested {
		t.Fatalf("Stop run=%#v requested=%v err=%v", stopped, requested, err)
	}
	if stopped.Status != domain.SchedulerRunStatusCanceled || stopped.Error != "operator stop" || stopped.CompletedAt.IsZero() {
		t.Fatalf("stopped run = %#v", stopped)
	}
	eventMu.Lock()
	defer eventMu.Unlock()
	if !slices.Equal(events, []string{"scheduler.run.started", "scheduler.run.canceled"}) {
		t.Fatalf("events = %#v", events)
	}
}

func TestSchedulerRunSupervisorRootContextStopsBackgroundRun(t *testing.T) {
	root, cancelRoot := context.WithCancel(context.Background())
	store := newSupervisorRunStore()
	started := make(chan struct{})
	completed := make(chan struct{})
	supervisor := newSchedulerRunSupervisor(schedulerRunSupervisorDependencies{
		RootCtx: root,
		Store:   store,
		LoadSchedulerForRun: func(context.Context, string, string) (domain.Scheduler, *domain.SchedulerTrigger, error) {
			return domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1"}}, nil, nil
		},
		Prepare: func(_ context.Context, req RunTriggerRequest) (PreparedRun, error) {
			scheduler := req.Scheduler
			run := domain.SchedulerRunSummary{ID: "run-root", SchedulerID: scheduler.Summary.ID, Status: domain.SchedulerRunStatusRunning}
			store.set(run)
			return PreparedRun{Scheduler: scheduler, Run: run}, nil
		},
		Execute: func(ctx context.Context, prepared PreparedRun) (domain.SchedulerRunSummary, error) {
			close(started)
			<-ctx.Done()
			run := prepared.Run
			run.Status = domain.SchedulerRunStatusCanceled
			run.Error = context.Cause(ctx).Error()
			store.set(run)
			close(completed)
			return run, nil
		},
	})

	if _, err := supervisor.StartSchedulerRun(context.Background(), SchedulerRunRequest{SchedulerID: "scheduler-1", TriggerID: "trigger-1"}); err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
	<-started
	cancelRoot()
	<-completed
	run, err := supervisor.GetSchedulerRun(context.Background(), "scheduler-1", "run-root")
	if err != nil || run.Status != domain.SchedulerRunStatusCanceled || run.Error != context.Canceled.Error() {
		t.Fatalf("Get run=%#v err=%v", run, err)
	}
}

type cancelRunEngine struct {
	started chan struct{}
}

func (e *cancelRunEngine) Validate(context.Context, string, string) (SchedulerValidationResult, error) {
	return SchedulerValidationResult{}, nil
}

func (e *cancelRunEngine) Execute(ctx context.Context, _ SchedulerExecutionRequest, _ SchedulerHost) (SchedulerExecutionResult, error) {
	close(e.started)
	<-ctx.Done()
	return SchedulerExecutionResult{}, ctx.Err()
}

type cancelRunStore struct {
	created   []domain.SchedulerRunSummary
	updated   []domain.SchedulerRunSummary
	lastError string
}

func (s *cancelRunStore) GetSchedulerRun(_ context.Context, schedulerID, runID string) (domain.SchedulerRunSummary, error) {
	for _, runs := range [][]domain.SchedulerRunSummary{s.updated, s.created} {
		for i := len(runs) - 1; i >= 0; i-- {
			if runs[i].SchedulerID == schedulerID && runs[i].ID == runID {
				return runs[i], nil
			}
		}
	}
	return domain.SchedulerRunSummary{}, domain.ErrNotFound
}

func (s *cancelRunStore) CreateSchedulerRun(_ context.Context, run domain.SchedulerRunSummary) error {
	s.created = append(s.created, run)
	return nil
}

func (s *cancelRunStore) UpdateSchedulerRun(_ context.Context, run domain.SchedulerRunSummary) error {
	s.updated = append(s.updated, run)
	return nil
}

func (s *cancelRunStore) UpdateSchedulerLastError(_ context.Context, _ string, lastError string) error {
	s.lastError = lastError
	return nil
}

func (s *cancelRunStore) RollbackSchedulerRun(_ context.Context, run domain.SchedulerRunSummary) (bool, error) {
	created := s.created[:0]
	for _, existing := range s.created {
		if existing.SchedulerID == run.SchedulerID && existing.ID == run.ID {
			continue
		}
		created = append(created, existing)
	}
	s.created = created
	return true, nil
}

type supervisorRunStore struct {
	mu   sync.Mutex
	runs map[string]domain.SchedulerRunSummary
}

type pendingPromiseRunHost struct {
	engineCancellationHost
}

func (*pendingPromiseRunHost) CleanupCommandSessions(context.Context) {}

func newSupervisorRunStore() *supervisorRunStore {
	return &supervisorRunStore{runs: map[string]domain.SchedulerRunSummary{}}
}

func (s *supervisorRunStore) set(run domain.SchedulerRunSummary) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[run.SchedulerID+"/"+run.ID] = run
}

func (s *supervisorRunStore) CreateSchedulerRun(_ context.Context, run domain.SchedulerRunSummary) error {
	s.set(run)
	return nil
}

func (s *supervisorRunStore) UpdateSchedulerRun(_ context.Context, run domain.SchedulerRunSummary) error {
	s.set(run)
	return nil
}

func (*supervisorRunStore) UpdateSchedulerLastError(context.Context, string, string) error {
	return nil
}

func (s *supervisorRunStore) RollbackSchedulerRun(_ context.Context, run domain.SchedulerRunSummary) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := run.SchedulerID + "/" + run.ID
	if _, ok := s.runs[key]; !ok {
		return false, nil
	}
	delete(s.runs, key)
	return true, nil
}

func (s *supervisorRunStore) GetSchedulerRunByClientRequestID(_ context.Context, key string) (domain.SchedulerRunSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, run := range s.runs {
		if run.ClientRequestID == key {
			return run, nil
		}
	}
	return domain.SchedulerRunSummary{}, domain.ErrNotFound
}

func (s *supervisorRunStore) GetSchedulerRun(_ context.Context, schedulerID, runID string) (domain.SchedulerRunSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, ok := s.runs[schedulerID+"/"+runID]
	if !ok {
		return domain.SchedulerRunSummary{}, domain.ResourceError(domain.ErrNotFound, "scheduler run", schedulerID+"/"+runID, "scheduler run not found", nil)
	}
	return run, nil
}

func (s *supervisorRunStore) ListSchedulerRuns(_ context.Context, schedulerID string, limit int) ([]domain.SchedulerRunSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	runs := make([]domain.SchedulerRunSummary, 0, len(s.runs))
	for _, run := range s.runs {
		if run.SchedulerID == schedulerID {
			runs = append(runs, run)
		}
	}
	if limit > 0 && len(runs) > limit {
		runs = runs[:limit]
	}
	return runs, nil
}

func TestStartSchedulerRunReplaysClientRequestID(t *testing.T) {
	ctx := t.Context()
	store := newSupervisorRunStore()
	artifacts := t.TempDir()
	executor := NewRunExecutor(RunExecutorDependencies{
		ArtifactsDir: func(schedulerID, runID string) string { return filepath.Join(artifacts, schedulerID, runID) },
		Store:        store,
	})
	prepares := 0
	deps := schedulerRunSupervisorDependencies{
		RootCtx: ctx, Store: store,
		LoadSchedulerForRun: func(_ context.Context, id, trigger string) (domain.Scheduler, *domain.SchedulerTrigger, error) {
			return domain.Scheduler{Summary: domain.SchedulerSummary{ID: id}}, &domain.SchedulerTrigger{ID: trigger}, nil
		},
		Prepare: func(ctx context.Context, req RunTriggerRequest) (PreparedRun, error) {
			prepares++
			prepared, err := executor.Prepare(ctx, req)
			prepared.Run.Status = domain.SchedulerRunStatusSucceeded
			return prepared, err
		},
	}
	first := newSchedulerRunSupervisor(deps)
	req := SchedulerRunRequest{SchedulerID: "scheduler", TriggerID: "trigger", ClientRequestID: "request:one", PayloadJSON: `{"value":1}`}
	original, err := first.StartSchedulerRun(ctx, req)
	if err != nil || original.ID == "" || original.ID == req.ClientRequestID || original.ClientRequestID != req.ClientRequestID {
		t.Fatalf("start = %+v, %v", original, err)
	}
	// Simulate a lost start response followed by a retry on a fresh supervisor.
	retry := newSchedulerRunSupervisor(deps)
	req.SchedulerID, req.TriggerID, req.ClientRequestID = " scheduler ", " trigger ", " request:one "
	req.PayloadJSON = `{"value":2}`
	got, err := retry.StartSchedulerRun(ctx, req)
	if err != nil || got.ID != original.ID || got.PayloadJSON != original.PayloadJSON || prepares != 1 {
		t.Fatalf("retry = %+v, %v; prepares = %d", got, err, prepares)
	}
	req.TriggerID = "other-trigger"
	got, err = retry.StartSchedulerRun(ctx, req)
	if !errors.Is(err, domain.ErrAlreadyExists) || got.ID != "" || prepares != 1 {
		t.Fatalf("other trigger = %+v, %v; prepares = %d", got, err, prepares)
	}
	req.SchedulerID, req.TriggerID = "other-scheduler", "trigger"
	got, err = retry.StartSchedulerRun(ctx, req)
	if !errors.Is(err, domain.ErrAlreadyExists) || got.ID != "" || prepares != 1 {
		t.Fatalf("other scheduler returned a run or prepared a duplicate: %v", err)
	}
}

func TestStartSchedulerRunCallerCancellationDoesNotCancelSharedStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, shutdown := context.WithCancel(t.Context())
		defer shutdown()
		caller, disconnect := context.WithCancel(domain.NewContextWithTrustedHeaders(t.Context(), []domain.TrustedHeader{{Name: "x-mpi-user", Value: "first"}}))
		defer disconnect()
		store := newSupervisorRunStore()
		preparing, finish := make(chan struct{}), make(chan struct{})
		var prepares int
		var operator string
		supervisor := newSchedulerRunSupervisor(schedulerRunSupervisorDependencies{
			RootCtx: root,
			Store:   store,
			LoadSchedulerForRun: func(_ context.Context, id, trigger string) (domain.Scheduler, *domain.SchedulerTrigger, error) {
				return domain.Scheduler{Summary: domain.SchedulerSummary{ID: id}}, &domain.SchedulerTrigger{ID: trigger}, nil
			},
			Prepare: func(ctx context.Context, req RunTriggerRequest) (PreparedRun, error) {
				prepares++
				if prepares == 1 {
					close(preparing)
				}
				select {
				case <-ctx.Done():
					return PreparedRun{}, ctx.Err()
				case <-finish:
				}
				operator = domain.TrustedHeaderValue(ctx, "x-mpi-user")
				run := domain.SchedulerRunSummary{ID: req.RunID, SchedulerID: req.Scheduler.Summary.ID, ClientRequestID: req.ClientRequestID, Status: domain.SchedulerRunStatusSucceeded}
				store.set(run)
				return PreparedRun{Run: run}, nil
			},
		})
		request := SchedulerRunRequest{SchedulerID: "scheduler", TriggerID: "trigger", ClientRequestID: "request:one"}
		first := make(chan error, 1)
		go func() {
			_, err := supervisor.StartSchedulerRun(caller, request)
			first <- err
		}()
		<-preparing
		type outcome struct {
			run domain.SchedulerRunSummary
			err error
		}
		retry := make(chan outcome, 1)
		go func() {
			run, err := supervisor.StartSchedulerRun(t.Context(), request)
			retry <- outcome{run, err}
		}()
		synctest.Wait() // Both callers are waiting for the same preparation.
		disconnect()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Errorf("first caller error = %v, want context.Canceled", err)
		}
		close(finish)
		got := <-retry
		if got.err != nil || got.run.ClientRequestID != request.ClientRequestID || got.run.ID == "" {
			t.Fatalf("retry = %+v, %v", got.run, got.err)
		}
		if prepares != 1 || operator != "first" {
			t.Fatalf("prepares = %d, operator = %q; want a single preparation with first caller metadata", prepares, operator)
		}
	})
}

func TestStartSchedulerRunValidatesCorrelationIDBeforeSingleflight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, shutdown := context.WithCancel(t.Context())
		defer shutdown()
		store := newSupervisorRunStore()
		preparing, finish := make(chan struct{}), make(chan struct{})
		supervisor := newSchedulerRunSupervisor(schedulerRunSupervisorDependencies{
			RootCtx: root,
			Store:   store,
			LoadSchedulerForRun: func(_ context.Context, id, trigger string) (domain.Scheduler, *domain.SchedulerTrigger, error) {
				return domain.Scheduler{Summary: domain.SchedulerSummary{ID: id}}, &domain.SchedulerTrigger{ID: trigger}, nil
			},
			Prepare: func(ctx context.Context, req RunTriggerRequest) (PreparedRun, error) {
				close(preparing)
				select {
				case <-ctx.Done():
					return PreparedRun{}, ctx.Err()
				case <-finish:
				}
				run := domain.SchedulerRunSummary{
					ID:              req.RunID,
					SchedulerID:     req.Scheduler.Summary.ID,
					TriggerID:       req.Trigger.ID,
					ClientRequestID: req.ClientRequestID,
					CorrelationID:   req.CorrelationID,
					Status:          domain.SchedulerRunStatusSucceeded,
				}
				store.set(run)
				return PreparedRun{Run: run}, nil
			},
		})
		validReq := SchedulerRunRequest{
			SchedulerID:     "scheduler",
			TriggerID:       "trigger",
			ClientRequestID: "request:sf",
			CorrelationID:   "group-ok",
		}
		validResult := make(chan domain.SchedulerRunSummary, 1)
		validErr := make(chan error, 1)
		go func() {
			run, err := supervisor.StartSchedulerRun(t.Context(), validReq)
			validResult <- run
			validErr <- err
		}()
		<-preparing
		// A concurrent caller with a malformed correlation_id and the same
		// ClientRequestID must fail immediately without joining singleflight.
		invalidReq := validReq
		invalidReq.CorrelationID = "bad group"
		if _, err := supervisor.StartSchedulerRun(t.Context(), invalidReq); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Fatalf("concurrent invalid correlation_id error = %v, want ErrInvalidArgument", err)
		}
		close(finish)
		if err := <-validErr; err != nil {
			t.Fatalf("valid caller error = %v", err)
		}
		if run := <-validResult; run.CorrelationID != "group-ok" {
			t.Fatalf("valid caller run = %+v, want group-ok", run)
		}
	})
}
