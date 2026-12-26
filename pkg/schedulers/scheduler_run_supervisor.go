package schedulers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/events"
	"github.com/chaitin/agent-compose/pkg/identity"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"golang.org/x/sync/singleflight"
)

var errSchedulerRunTimedOut = errors.New("scheduler run timed out")

type SchedulerRunRequest struct {
	ClientRequestID string
	CorrelationID   string
	SchedulerID     string
	TriggerID       string
	PayloadJSON     string
	Timeout         time.Duration
}

type schedulerRunStore interface {
	GetSchedulerRunByClientRequestID(ctx context.Context, key string) (domain.SchedulerRunSummary, error)
	GetSchedulerRun(ctx context.Context, schedulerID, runID string) (domain.SchedulerRunSummary, error)
	ListSchedulerRuns(ctx context.Context, schedulerID string, limit int) ([]domain.SchedulerRunSummary, error)
}

type schedulerRunSupervisorDependencies struct {
	RootCtx             context.Context
	Store               schedulerRunStore
	LoadSchedulerForRun func(ctx context.Context, schedulerID, triggerID string) (domain.Scheduler, *domain.SchedulerTrigger, error)
	Prepare             func(ctx context.Context, req RunTriggerRequest) (PreparedRun, error)
	Execute             func(ctx context.Context, prepared PreparedRun) (domain.SchedulerRunSummary, error)
	Abort               func(ctx context.Context, prepared PreparedRun, reason string)
	RunTimeout          func(override time.Duration) time.Duration
}

// SchedulerRunSupervisor owns scheduler-run execution, cancellation, and lookup.
type SchedulerRunSupervisor struct {
	deps   schedulerRunSupervisorDependencies
	starts singleflight.Group // serialize starts of the same keyed Run before concurrency admission

	mu     sync.Mutex
	active map[SchedulerRunKey]*activeSchedulerRun
}

type activeSchedulerRun struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
	result domain.SchedulerRunSummary
	err    error
}

func newSchedulerRunSupervisor(deps schedulerRunSupervisorDependencies) *SchedulerRunSupervisor {
	if deps.RootCtx == nil {
		deps.RootCtx = context.Background()
	}
	return &SchedulerRunSupervisor{
		deps:   deps,
		active: map[SchedulerRunKey]*activeSchedulerRun{},
	}
}

// runTrigger prepares and executes a scheduler trigger while keeping the run
// visible to lifecycle operations such as StopSchedulerRun.
func (s *SchedulerRunSupervisor) runTrigger(ctx context.Context, request RunTriggerRequest, triggerEventAck ...func(context.Context) error) (domain.SchedulerRunSummary, error) {
	prepared, err := s.deps.Prepare(ctx, request)
	if err != nil {
		return domain.SchedulerRunSummary{}, err
	}
	if len(triggerEventAck) > 0 && triggerEventAck[0] != nil {
		if err := triggerEventAck[0](ctx); err != nil {
			// Only a confirmed settlement may be followed by execution. Any
			// ack error leaves the stored outcome unknown: the event may have
			// been canceled while the run was being prepared. Discard the run
			// and leave the event row alone so an unconfirmed settlement is
			// retried after its claim expires.
			if !errors.Is(err, events.ErrEventClaimLost) {
				slog.Warn("failed to mark scheduler topic event published", "topic", request.Source, "error", err)
			}
			if s.deps.Abort != nil {
				s.deps.Abort(context.WithoutCancel(ctx), prepared, err.Error())
			}
			return domain.SchedulerRunSummary{}, err
		}
	}
	return s.runPrepared(ctx, prepared)
}

// runPrepared executes an already-persisted scheduler run under supervisor
// ownership. Event delivery uses this after preparing all matched webhook runs.
func (s *SchedulerRunSupervisor) runPrepared(ctx context.Context, prepared PreparedRun) (domain.SchedulerRunSummary, error) {
	if prepared.Duplicate {
		// The run for this event already exists and keeps its own execution
		// owner; a redelivery must only ack the event.
		return prepared.Run, nil
	}
	if SchedulerRunStatusIsTerminal(prepared.Run.Status) {
		return prepared.Run, nil
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	active := &activeSchedulerRun{cancel: cancel, done: make(chan struct{})}
	s.register(prepared.Run.SchedulerID, prepared.Run.ID, active)
	s.execute(runCtx, func() { cancel(context.Canceled) }, prepared, active)
	return active.result, active.err
}

func (s *SchedulerRunSupervisor) RunScheduler(ctx context.Context, request SchedulerRunRequest) (domain.SchedulerRunSummary, error) {
	request, err := normalizeSchedulerRunRequest(request)
	if err != nil {
		return domain.SchedulerRunSummary{}, err
	}
	started, active, err := s.start(ctx, request, request.runID())
	if err != nil || active == nil {
		return started, err
	}
	select {
	case <-active.done:
		return active.result, active.err
	case <-ctx.Done():
		active.cancel(context.Cause(ctx))
		return domain.SchedulerRunSummary{}, ctx.Err()
	}
}

func (s *SchedulerRunSupervisor) StartSchedulerRun(ctx context.Context, request SchedulerRunRequest) (domain.SchedulerRunSummary, error) {
	request, err := normalizeSchedulerRunRequest(request)
	if err != nil {
		return domain.SchedulerRunSummary{}, err
	}
	if request.ClientRequestID == "" {
		started, _, err := s.start(ctx, request, "")
		return started, err
	}
	if err := ctx.Err(); err != nil {
		return domain.SchedulerRunSummary{}, err
	}
	runID := request.runID()
	// Cancellation only ends one caller's wait. Shared preparation still
	// observes daemon shutdown and uses the first caller's trusted metadata.
	startCtx := domain.NewContextWithRequestMetadata(s.deps.RootCtx, domain.RequestMetadataFromContext(ctx))
	pending := s.starts.DoChan(runID, func() (any, error) {
		started, _, err := s.start(startCtx, request, runID)
		return started, err
	})
	select {
	case <-ctx.Done():
		return domain.SchedulerRunSummary{}, ctx.Err()
	case result := <-pending:
		if result.Err != nil {
			return domain.SchedulerRunSummary{}, result.Err
		}
		return result.Val.(domain.SchedulerRunSummary), nil
	}
}

// Keep the released run ID and singleflight scope: callers for a different
// target must get a conflict, not the first caller's response.
func (request SchedulerRunRequest) runID() string {
	if request.ClientRequestID == "" {
		return ""
	}
	return identity.NewID(identity.ResourceRun, "scheduler-manual", request.SchedulerID, request.TriggerID, request.ClientRequestID)
}

func normalizeSchedulerRunRequest(request SchedulerRunRequest) (SchedulerRunRequest, error) {
	request.SchedulerID = strings.TrimSpace(request.SchedulerID)
	request.TriggerID = strings.TrimSpace(request.TriggerID)
	request.ClientRequestID = strings.TrimSpace(request.ClientRequestID)
	if request.SchedulerID == "" {
		return request, domain.ClassifyError(domain.ErrRequired, "scheduler id is required", nil)
	}
	if request.TriggerID == "" {
		return request, domain.ClassifyError(domain.ErrRequired, "scheduler trigger id is required", nil)
	}
	correlationID, err := events.ValidateCorrelationID(request.CorrelationID)
	if err != nil {
		return request, apierror.NotApplied(domain.ClassifyError(domain.ErrInvalidArgument, err.Error(), err))
	}
	request.CorrelationID = correlationID
	return request, nil
}

func (s *SchedulerRunSupervisor) start(ctx context.Context, request SchedulerRunRequest, runID string) (domain.SchedulerRunSummary, *activeSchedulerRun, error) {
	if err := context.Cause(s.deps.RootCtx); err != nil {
		return domain.SchedulerRunSummary{}, nil, err
	}
	if runID != "" {
		if s.deps.Store == nil {
			return domain.SchedulerRunSummary{}, nil, fmt.Errorf("scheduler run store is unavailable")
		}
		existing, err := s.deps.Store.GetSchedulerRunByClientRequestID(ctx, request.ClientRequestID)
		if err == nil {
			if existing.SchedulerID != request.SchedulerID || existing.TriggerID != request.TriggerID {
				return domain.SchedulerRunSummary{}, nil, domain.ClassifyError(domain.ErrAlreadyExists, "client_request_id belongs to another execution", nil)
			}
			return existing, nil, nil
		}
		if !errors.Is(err, domain.ErrNotFound) {
			return domain.SchedulerRunSummary{}, nil, err
		}
	}
	scheduler, trigger, err := s.deps.LoadSchedulerForRun(ctx, request.SchedulerID, request.TriggerID)
	if err != nil {
		return domain.SchedulerRunSummary{}, nil, err
	}
	prepared, err := s.deps.Prepare(ctx, RunTriggerRequest{
		Scheduler: scheduler, Trigger: trigger, PayloadJSON: request.PayloadJSON, Source: "manual", RunID: runID, ClientRequestID: request.ClientRequestID,
		CorrelationID: request.CorrelationID,
	})
	if err != nil {
		return domain.SchedulerRunSummary{}, nil, err
	}
	if prepared.Duplicate || SchedulerRunStatusIsTerminal(prepared.Run.Status) {
		return prepared.Run, nil, nil
	}

	// Execution outlives the RPC, but not its authority. A replay returns the
	// existing run above, never replacing the original caller's binding.
	parent := domain.NewContextWithRequestMetadata(s.deps.RootCtx, domain.RequestMetadataFromContext(ctx))
	parent = domain.WithRootExecution(parent, domain.ExecutionScheduler, request.ClientRequestID)
	runCtx, cancel := context.WithCancelCause(parent)
	cleanup := func() { cancel(context.Canceled) }
	if timeout := effectiveSchedulerRunTimeout(scheduler, request.Timeout, s.deps.RunTimeout); timeout > 0 {
		var timeoutCancel context.CancelFunc
		runCtx, timeoutCancel = context.WithTimeoutCause(runCtx, timeout, errSchedulerRunTimedOut)
		cleanup = func() {
			timeoutCancel()
			cancel(context.Canceled)
		}
	}
	active := &activeSchedulerRun{cancel: cancel, done: make(chan struct{})}
	s.register(request.SchedulerID, prepared.Run.ID, active)
	go s.execute(runCtx, cleanup, prepared, active)
	return prepared.Run, active, nil
}

func (s *SchedulerRunSupervisor) execute(ctx context.Context, cleanup func(), prepared PreparedRun, active *activeSchedulerRun) {
	defer cleanup()
	active.result, active.err = s.deps.Execute(ctx, prepared)
	close(active.done)
	s.unregister(prepared.Run.SchedulerID, prepared.Run.ID, active)
}

func (s *SchedulerRunSupervisor) GetSchedulerRun(ctx context.Context, schedulerID, runID string) (domain.SchedulerRunSummary, error) {
	if s.deps.Store == nil {
		return domain.SchedulerRunSummary{}, fmt.Errorf("scheduler run store is unavailable")
	}
	return s.deps.Store.GetSchedulerRun(ctx, strings.TrimSpace(schedulerID), strings.TrimSpace(runID))
}

func (s *SchedulerRunSupervisor) ListSchedulerRuns(ctx context.Context, schedulerID string, limit int) ([]domain.SchedulerRunSummary, error) {
	if s.deps.Store == nil {
		return nil, fmt.Errorf("scheduler run store is unavailable")
	}
	return s.deps.Store.ListSchedulerRuns(ctx, strings.TrimSpace(schedulerID), limit)
}

func (s *SchedulerRunSupervisor) StopSchedulerRun(ctx context.Context, schedulerID, runID, reason string) (domain.SchedulerRunSummary, bool, error) {
	active, current, requested, err := s.requestSchedulerRunStop(ctx, schedulerID, runID, reason)
	if err != nil || !requested {
		return current, requested, err
	}
	select {
	case <-active.done:
		return active.result, true, active.err
	case <-ctx.Done():
		return domain.SchedulerRunSummary{}, true, ctx.Err()
	}
}

// RequestSchedulerRunStop requests cancellation without waiting for the run to
// reach a terminal state.
func (s *SchedulerRunSupervisor) RequestSchedulerRunStop(ctx context.Context, schedulerID, runID, reason string) (bool, error) {
	_, _, requested, err := s.requestSchedulerRunStop(ctx, schedulerID, runID, reason)
	return requested, err
}

func (s *SchedulerRunSupervisor) requestSchedulerRunStop(ctx context.Context, schedulerID, runID, reason string) (*activeSchedulerRun, domain.SchedulerRunSummary, bool, error) {
	schedulerID = strings.TrimSpace(schedulerID)
	runID = strings.TrimSpace(runID)
	active := s.lookup(schedulerID, runID)
	if active == nil {
		current, err := s.GetSchedulerRun(ctx, schedulerID, runID)
		if err != nil || SchedulerRunStatusIsTerminal(current.Status) {
			return nil, current, false, err
		}
		id := schedulerID + "/" + runID
		return nil, current, false, domain.ResourceError(domain.ErrFailedPrecondition, "scheduler run", id, fmt.Sprintf("scheduler run %s is not active in this process", id), nil)
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "stop requested"
	}
	active.cancel(errors.New(reason))
	return active, domain.SchedulerRunSummary{}, true, nil
}

func (s *SchedulerRunSupervisor) register(schedulerID, runID string, active *activeSchedulerRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active[schedulerRunKey(schedulerID, runID)] = active
}

func (s *SchedulerRunSupervisor) unregister(schedulerID, runID string, active *activeSchedulerRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := schedulerRunKey(schedulerID, runID)
	if s.active[key] == active {
		delete(s.active, key)
	}
}

func (s *SchedulerRunSupervisor) lookup(schedulerID, runID string) *activeSchedulerRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[schedulerRunKey(schedulerID, runID)]
}

func schedulerRunKey(schedulerID, runID string) SchedulerRunKey {
	return SchedulerRunKey{SchedulerID: strings.TrimSpace(schedulerID), RunID: strings.TrimSpace(runID)}
}

func SchedulerRunStatusIsTerminal(status string) bool {
	switch NormalizeRunStatus(status) {
	case domain.SchedulerRunStatusSucceeded, domain.SchedulerRunStatusFailed, domain.SchedulerRunStatusCanceled, domain.SchedulerRunStatusSkipped:
		return true
	default:
		return false
	}
}
