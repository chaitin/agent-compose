package schedulers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/chaitin/agent-compose/pkg/events"
	"github.com/chaitin/agent-compose/pkg/identity"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

type RunStore interface {
	GetSchedulerRun(ctx context.Context, schedulerID, runID string) (domain.SchedulerRunSummary, error)
	CreateSchedulerRun(ctx context.Context, run domain.SchedulerRunSummary) error
	UpdateSchedulerRun(ctx context.Context, run domain.SchedulerRunSummary) error
	UpdateSchedulerLastError(ctx context.Context, schedulerID, lastError string) error
	// RollbackSchedulerRun removes a run prepared for an event batch that was
	// abandoned before the event settled. The run never executed, so it must
	// not keep the stable event run id a redelivery treats as delivered. It
	// reports false when the run is no longer a prepared running run, so the
	// caller leaves another owner's run alone.
	RollbackSchedulerRun(ctx context.Context, run domain.SchedulerRunSummary) (bool, error)
}

type RunHost interface {
	SchedulerHost
	CleanupCommandSessions(ctx context.Context)
}

type ExecutionKind string

const (
	ExecutionKindTrigger    ExecutionKind = "trigger"
	ExecutionKindInvocation ExecutionKind = "invocation"
)

type RuntimeExecutionContext struct {
	ID            string
	TriggerID     string
	Kind          ExecutionKind
	CorrelationID string
}

type RunHostFactory func(scheduler domain.Scheduler, execution RuntimeExecutionContext, triggerEvent TriggerEventMetadata) RunHost

type RunOptions struct {
	RetryWhenBusy  bool
	AlreadyEntered bool
	// Event batches can still be rolled back until their shared claim settles.
	deferStartNotification bool
}

// RunTriggerRequest bundles the scheduler, trigger, payload, source, and
// options identifying which run to prepare/execute, shared by Run and
// Prepare on both Controller and RunExecutor.
type RunTriggerRequest struct {
	RunID           string // daemon-derived identity for a keyed manual start
	ClientRequestID string
	CorrelationID   string
	Scheduler       domain.Scheduler
	Trigger         *domain.SchedulerTrigger
	// TriggerEvent carries runtime-verified provenance for a persisted topic
	// event. It is set only by EventDispatcher for persisted topic events and
	// never parsed from untrusted payload JSON.
	TriggerEvent TriggerEventMetadata
	// EventID is a shorthand for TriggerEvent.EventID kept for existing
	// callers; when TriggerEvent.EventID is empty, Prepare uses it as
	// TriggerEvent.EventID without reading PayloadJSON.
	EventID     string
	PayloadJSON string
	Source      string
	Options     RunOptions
}

type PreparedRun struct {
	deferredStart bool
	Scheduler     domain.Scheduler
	Trigger       *domain.SchedulerTrigger
	Run           domain.SchedulerRunSummary
	TriggerEvent  TriggerEventMetadata
	PayloadJSON   string
	// Duplicate reports that a run for this (event, scheduler, trigger) is
	// already stored. The event must be acked but the run must not execute a
	// second time.
	Duplicate bool
}

type RunExecutorDependencies struct {
	Store         RunStore
	Engine        SchedulerEngine
	HostFactory   RunHostFactory
	ArtifactsDir  func(schedulerID, runID string) string
	WriteArtifact func(dir, name, content string) error
	// RemoveArtifacts removes the artifacts of a rolled-back run. A nil value
	// leaves the directory for an operator to clean up.
	RemoveArtifacts func(schedulerID, runID, recordedDir string) error
	EnterRun        func(scheduler domain.Scheduler) bool
	LeaveRun        func(schedulerID string)
	// BeginSkipRecord registers a refused entry that records a skipped run.
	// It reports false while history removal holds the scheduler; otherwise
	// removal waits until release, so a removed run cannot be rewritten.
	BeginSkipRecord            func(schedulerID string) (release func(), ok bool)
	AddSchedulerEvent          func(ctx context.Context, event SchedulerEventInput) error
	UpdateTriggerEventDelivery func(ctx context.Context, run domain.SchedulerRunSummary)
	Notify                     func(reason string)
	Observer                   Observer
	Refresh                    func(ctx context.Context) error
	NewCorrelationID           func() string
}

type RunExecutor struct {
	deps RunExecutorDependencies
}

var ErrRunBusyForRetry = errors.New("scheduler is already running")

// ErrSchedulerRunExists reports that a scheduler run with the same id is
// already stored. Event-triggered runs use a stable id per (event, scheduler,
// trigger), so a redelivered event maps to the run that already exists.
var ErrSchedulerRunExists = errors.New("scheduler run already exists")

const schedulerHistoryRemovingMessage = "scheduler run history removal in progress"

func NewRunExecutor(deps RunExecutorDependencies) *RunExecutor {
	return &RunExecutor{deps: deps}
}

func (e *RunExecutor) observeRunStatus(ctx context.Context, previousStatus string, run domain.SchedulerRunSummary, scheduler domain.Scheduler) {
	if e.deps.Observer == nil {
		return
	}
	e.deps.Observer.SchedulerRunStatusChanged(ctx, previousStatus, run, scheduler.Summary.ProjectID, scheduler.Summary.AgentName)
}

func (e *RunExecutor) Run(ctx context.Context, req RunTriggerRequest, triggerEventAck ...func(context.Context) error) (domain.SchedulerRunSummary, error) {
	prepared, err := e.Prepare(ctx, req)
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
				slog.Warn("failed to mark scheduler topic event published", "topic", req.Source, "error", err)
			}
			e.Abort(context.WithoutCancel(ctx), prepared, err.Error())
			return domain.SchedulerRunSummary{}, err
		}
	}
	return e.Execute(ctx, prepared)
}

func (e *RunExecutor) Prepare(ctx context.Context, req RunTriggerRequest) (PreparedRun, error) {
	scheduler, trigger, source, options := req.Scheduler, req.Trigger, req.Source, req.Options
	payloadJSON, err := domain.NormalizeJSONDocument(req.PayloadJSON)
	if err != nil {
		if options.AlreadyEntered {
			e.leaveRun(scheduler.Summary.ID)
		}
		return PreparedRun{}, err
	}
	triggerEvent := normalizeTriggerEventMetadata(req.TriggerEvent)
	if triggerEvent.EventID == "" {
		triggerEvent.EventID = strings.TrimSpace(req.EventID)
	}
	runID := req.RunID
	if runID == "" {
		runID = identity.NewRandomID(identity.ResourceRun)
	}
	stableRunID := ""
	if trigger != nil && triggerEvent.EventID != "" {
		stableRunID = eventRunID(triggerEvent.EventID, scheduler.Summary.ID, trigger.ID)
		if stableRunID != "" {
			runID = stableRunID
		}
	}
	correlationID := strings.TrimSpace(req.CorrelationID)
	if triggerEvent.EventID == "" {
		triggerEvent = TriggerEventMetadata{}
	} else if triggerEvent.CorrelationID != "" {
		correlationID = triggerEvent.CorrelationID
	}
	if correlationID == "" {
		correlationID = e.newCorrelationID()
	}
	if triggerEvent.EventID != "" {
		triggerEvent.CorrelationID = correlationID
	}
	now := time.Now().UTC()
	run := domain.SchedulerRunSummary{
		ID:                    runID,
		ClientRequestID:       req.ClientRequestID,
		SchedulerID:           scheduler.Summary.ID,
		TriggerSource:         strings.TrimSpace(source),
		CorrelationID:         correlationID,
		TriggerEventID:        triggerEvent.EventID,
		TriggerPublisherRunID: triggerEvent.PublisherRunID,
		TriggerPublisherType:  triggerEvent.PublisherType,
		Status:                domain.SchedulerRunStatusRunning,
		StartedAt:             now,
		PayloadJSON:           payloadJSON,
		SourceScriptHash:      SourceSHA(scheduler.Script),
		ArtifactsDir:          e.artifactsDir(scheduler.Summary.ID, ""),
	}
	if trigger != nil {
		run.TriggerID = trigger.ID
		run.TriggerKind = trigger.Kind
	}
	run.ArtifactsDir = e.artifactsDir(scheduler.Summary.ID, run.ID)

	entered := options.AlreadyEntered
	if !entered && !e.enterRun(scheduler) {
		if options.RetryWhenBusy || stableRunID != "" {
			// An event-triggered run must not spend its stable id on a skipped
			// record: the redelivery would match that id and never execute.
			// Leave the event undelivered so the dispatcher retries it.
			return PreparedRun{}, ErrRunBusyForRetry
		}
		release, ok := e.beginSkipRecord(scheduler.Summary.ID)
		if !ok {
			// Not a concurrency skip: recording a skipped run, last error, or
			// artifacts here would invent history and invalidate the removal.
			return PreparedRun{}, domain.ResourceError(domain.ErrFailedPrecondition, "scheduler", scheduler.Summary.ID, schedulerHistoryRemovingMessage, nil)
		}
		defer release()
		if err := os.MkdirAll(run.ArtifactsDir, 0o755); err != nil {
			return PreparedRun{}, fmt.Errorf("create scheduler run artifacts dir: %w", err)
		}
		run.Status = domain.SchedulerRunStatusSkipped
		run.CompletedAt = now
		run.Error = "scheduler is already running"
		if err := e.deps.Store.CreateSchedulerRun(ctx, run); err != nil {
			if req.RunID != "" && errors.Is(err, ErrSchedulerRunExists) {
				return e.existingRun(ctx, scheduler, run.ID)
			}
			return PreparedRun{}, err
		}
		_ = e.writeArtifact(run.ArtifactsDir, "payload.json", payloadJSON)
		e.updateTriggerEventDelivery(ctx, run)
		e.notify("scheduler_run_updated")
		e.observeRunStatus(ctx, "", run, scheduler)
		_ = e.deps.Store.UpdateSchedulerLastError(ctx, scheduler.Summary.ID, run.Error)
		_ = e.addSchedulerEvent(ctx, schedulerRunEventInput{
			SchedulerID: scheduler.Summary.ID,
			RunID:       run.ID,
			TriggerID:   run.TriggerID,
			EventType:   "scheduler.run.skipped",
			Level:       "warn",
			Message:     run.Error,
		})
		_ = e.writeArtifact(run.ArtifactsDir, "error.txt", run.Error)
		return PreparedRun{Scheduler: scheduler, Trigger: trigger, Run: run, TriggerEvent: triggerEvent, PayloadJSON: payloadJSON}, nil
	}

	if err := os.MkdirAll(run.ArtifactsDir, 0o755); err != nil {
		e.leaveRun(scheduler.Summary.ID)
		return PreparedRun{}, fmt.Errorf("create scheduler run artifacts dir: %w", err)
	}
	err = e.deps.Store.CreateSchedulerRun(ctx, run)
	if errors.Is(err, ErrSchedulerRunExists) {
		// An event redelivery or a caller-provided identity can name an
		// existing run. Release the slot without changing its artifacts.
		e.leaveRun(scheduler.Summary.ID)
		return e.existingRun(ctx, scheduler, run.ID)
	}
	if err != nil {
		e.leaveRun(scheduler.Summary.ID)
		return PreparedRun{}, err
	}
	_ = e.writeArtifact(run.ArtifactsDir, "payload.json", payloadJSON)
	e.updateTriggerEventDelivery(ctx, run)
	// Batch admission is provisional until the dispatcher settles the event.
	// A failed sibling can still cause this run and its delivery to be removed.
	if !options.deferStartNotification {
		e.reportRunStarted(ctx, scheduler, run)
	}
	return PreparedRun{Scheduler: scheduler, Trigger: trigger, Run: run, deferredStart: options.deferStartNotification, TriggerEvent: triggerEvent, PayloadJSON: payloadJSON}, nil
}

// Only the winning insert owns the run's group, payload and lifecycle state.
func (e *RunExecutor) existingRun(ctx context.Context, scheduler domain.Scheduler, runID string) (PreparedRun, error) {
	run, err := e.deps.Store.GetSchedulerRun(ctx, scheduler.Summary.ID, runID)
	if err != nil {
		return PreparedRun{}, fmt.Errorf("load existing scheduler run %s: %w", runID, err)
	}
	return PreparedRun{Scheduler: scheduler, Run: run, PayloadJSON: run.PayloadJSON, Duplicate: true}, nil
}

func (e *RunExecutor) reportRunStarted(ctx context.Context, scheduler domain.Scheduler, run domain.SchedulerRunSummary) {
	e.notify("scheduler_run_updated")
	e.observeRunStatus(ctx, "", run, scheduler)
	_ = e.addSchedulerEvent(ctx, schedulerRunEventInput{
		SchedulerID: scheduler.Summary.ID,
		RunID:       run.ID,
		TriggerID:   run.TriggerID,
		EventType:   "scheduler.run.started",
		Level:       "info",
		Message:     "scheduler run started",
		Payload:     map[string]any{"source": run.TriggerSource},
	})
}

func (e *RunExecutor) Execute(ctx context.Context, prepared PreparedRun) (domain.SchedulerRunSummary, error) {
	if prepared.Duplicate {
		return prepared.Run, nil
	}
	if prepared.Run.Status == domain.SchedulerRunStatusSkipped {
		return prepared.Run, nil
	}
	defer e.leaveRun(prepared.Scheduler.Summary.ID)
	ctx = events.WithPublisherProject(ctx, prepared.Scheduler.Summary.ProjectID)
	run := prepared.Run
	if prepared.deferredStart {
		e.reportRunStarted(ctx, prepared.Scheduler, run)
	}
	previousStatus := run.Status
	host := e.deps.HostFactory(prepared.Scheduler, RuntimeExecutionContext{
		ID:            run.ID,
		TriggerID:     run.TriggerID,
		Kind:          ExecutionKindTrigger,
		CorrelationID: run.CorrelationID,
	}, prepared.TriggerEvent)
	maxAsyncLLM, maxAsyncAgent := AsyncConcurrencyFromSchedulerEnv(prepared.Scheduler.EnvItems)
	execution, execErr := e.deps.Engine.Execute(ctx, SchedulerExecutionRequest{
		Runtime:                  prepared.Scheduler.Summary.Runtime,
		Script:                   prepared.Scheduler.Script,
		Trigger:                  prepared.Trigger,
		PayloadJSON:              prepared.PayloadJSON,
		MaxAsyncLLMConcurrency:   maxAsyncLLM,
		MaxAsyncAgentConcurrency: maxAsyncAgent,
	}, host)

	writeCtx := context.WithoutCancel(ctx)
	if host != nil {
		host.CleanupCommandSessions(writeCtx)
	}
	for _, warning := range execution.Warnings {
		_ = e.addSchedulerEvent(writeCtx, schedulerRunEventInput{
			SchedulerID: prepared.Scheduler.Summary.ID,
			RunID:       run.ID,
			TriggerID:   run.TriggerID,
			EventType:   "scheduler.deprecated_alias.warning",
			Level:       "warning",
			Message:     warning,
		})
	}

	completedAt := time.Now().UTC()
	run.CompletedAt = completedAt
	run.DurationMs = completedAt.Sub(run.StartedAt).Milliseconds()
	if cancelCause := context.Cause(ctx); cancelCause != nil {
		run.Status = domain.SchedulerRunStatusCanceled
		run.Error = cancelCause.Error()
		_ = e.writeArtifact(run.ArtifactsDir, "error.txt", run.Error)
		_ = e.deps.Store.UpdateSchedulerLastError(writeCtx, prepared.Scheduler.Summary.ID, run.Error)
		_ = e.addSchedulerEvent(writeCtx, schedulerRunEventInput{
			SchedulerID: prepared.Scheduler.Summary.ID,
			RunID:       run.ID,
			TriggerID:   run.TriggerID,
			EventType:   "scheduler.run.canceled",
			Level:       "warn",
			Message:     run.Error,
		})
	} else if execErr != nil {
		run.Status = domain.SchedulerRunStatusFailed
		run.Error = execErr.Error()
		_ = e.writeArtifact(run.ArtifactsDir, "error.txt", run.Error)
		_ = e.deps.Store.UpdateSchedulerLastError(writeCtx, prepared.Scheduler.Summary.ID, run.Error)
		_ = e.addSchedulerEvent(writeCtx, schedulerRunEventInput{
			SchedulerID: prepared.Scheduler.Summary.ID,
			RunID:       run.ID,
			TriggerID:   run.TriggerID,
			EventType:   "scheduler.run.failed",
			Level:       "error",
			Message:     run.Error,
		})
	} else {
		run.Status = domain.SchedulerRunStatusSucceeded
		run.ResultJSON = execution.ResultJSON
		if execution.ResultJSON != "" {
			_ = e.writeArtifact(run.ArtifactsDir, "result.json", execution.ResultJSON)
		}
		_ = e.deps.Store.UpdateSchedulerLastError(writeCtx, prepared.Scheduler.Summary.ID, "")
		_ = e.addSchedulerEvent(writeCtx, schedulerRunEventInput{
			SchedulerID: prepared.Scheduler.Summary.ID,
			RunID:       run.ID,
			TriggerID:   run.TriggerID,
			EventType:   "scheduler.run.completed",
			Level:       "info",
			Message:     "scheduler run completed",
			Payload:     map[string]any{"resultJson": execution.ResultJSON},
		})
	}
	if err := e.deps.Store.UpdateSchedulerRun(writeCtx, run); err != nil {
		return domain.SchedulerRunSummary{}, err
	}
	e.observeRunStatus(writeCtx, previousStatus, run, prepared.Scheduler)
	e.updateTriggerEventDelivery(writeCtx, run)
	e.notify("scheduler_run_updated")
	if e.deps.Refresh != nil {
		if err := e.deps.Refresh(writeCtx); err != nil {
			slog.Warn("failed to refresh schedulers after run", "scheduler_id", prepared.Scheduler.Summary.ID, "error", err)
		}
	}
	return run, nil
}

func (e *RunExecutor) Abort(ctx context.Context, prepared PreparedRun, reason string) {
	if prepared.Duplicate {
		// The run belongs to an earlier dispatch that is still executing it;
		// aborting here would rewrite another dispatch's history.
		return
	}
	if prepared.Run.Status == domain.SchedulerRunStatusSkipped {
		return
	}
	defer e.leaveRun(prepared.Scheduler.Summary.ID)
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "scheduler run aborted before execution"
	}
	run := prepared.Run
	previousStatus := run.Status
	if prepared.deferredStart {
		previousStatus = ""
	}
	completedAt := time.Now().UTC()
	run.Status = domain.SchedulerRunStatusFailed
	run.CompletedAt = completedAt
	run.DurationMs = completedAt.Sub(run.StartedAt).Milliseconds()
	run.Error = reason
	_ = e.writeArtifact(run.ArtifactsDir, "error.txt", run.Error)
	_ = e.deps.Store.UpdateSchedulerLastError(ctx, prepared.Scheduler.Summary.ID, run.Error)
	_ = e.addSchedulerEvent(ctx, schedulerRunEventInput{
		SchedulerID: prepared.Scheduler.Summary.ID,
		RunID:       run.ID,
		TriggerID:   run.TriggerID,
		EventType:   "scheduler.run.failed",
		Level:       "error",
		Message:     run.Error,
	})
	if err := e.deps.Store.UpdateSchedulerRun(ctx, run); err != nil {
		slog.Warn("failed to abort prepared scheduler run", "scheduler_id", prepared.Scheduler.Summary.ID, "run_id", run.ID, "error", err)
	} else {
		e.observeRunStatus(ctx, previousStatus, run, prepared.Scheduler)
	}
	e.updateTriggerEventDelivery(ctx, run)
	e.notify("scheduler_run_updated")
}

// Rollback discards a prepared run whose event batch never settled. The run
// never executed, so its stable event run id must not survive: a redelivery
// would treat the delivery as already run and skip it. Removing the run and its
// projection lets the next attempt prepare it again.
func (e *RunExecutor) Rollback(ctx context.Context, prepared PreparedRun) {
	if prepared.Duplicate {
		// The run belongs to an earlier dispatch that may still execute it.
		return
	}
	if prepared.Run.Status == domain.SchedulerRunStatusSkipped {
		// A skipped run never took a concurrency slot; releasing one here
		// would decrement the count of a run that is still executing.
		return
	}
	defer e.leaveRun(prepared.Scheduler.Summary.ID)
	run := prepared.Run
	removed, err := e.deps.Store.RollbackSchedulerRun(ctx, run)
	if err != nil {
		slog.Warn("failed to roll back prepared scheduler run", "scheduler_id", prepared.Scheduler.Summary.ID, "run_id", run.ID, "error", err)
		return
	}
	if !removed {
		return
	}
	if e.deps.RemoveArtifacts != nil {
		if err := e.deps.RemoveArtifacts(run.SchedulerID, run.ID, run.ArtifactsDir); err != nil {
			slog.Warn("failed to remove rolled back scheduler run artifacts", "scheduler_id", prepared.Scheduler.Summary.ID, "run_id", run.ID, "error", err)
		}
	}
	e.notify("scheduler_run_updated")
}

func (e *RunExecutor) artifactsDir(schedulerID, runID string) string {
	if e.deps.ArtifactsDir == nil {
		return ""
	}
	return e.deps.ArtifactsDir(schedulerID, runID)
}

func (e *RunExecutor) writeArtifact(dir, name, content string) error {
	if e.deps.WriteArtifact == nil {
		return nil
	}
	return e.deps.WriteArtifact(dir, name, content)
}

func (e *RunExecutor) enterRun(scheduler domain.Scheduler) bool {
	if e.deps.EnterRun == nil {
		return true
	}
	return e.deps.EnterRun(scheduler)
}

func (e *RunExecutor) beginSkipRecord(schedulerID string) (func(), bool) {
	if e.deps.BeginSkipRecord == nil {
		return func() {}, true
	}
	return e.deps.BeginSkipRecord(schedulerID)
}

func (e *RunExecutor) leaveRun(schedulerID string) {
	if e.deps.LeaveRun != nil {
		e.deps.LeaveRun(schedulerID)
	}
}

// schedulerRunEventInput groups a single run's scheduler event, including the
// run identity, for the RunExecutor event-recording helper.
type schedulerRunEventInput struct {
	SchedulerID string
	RunID       string
	TriggerID   string
	EventType   string
	Level       string
	Message     string
	Payload     any
}

func (e *RunExecutor) addSchedulerEvent(ctx context.Context, event schedulerRunEventInput) error {
	if e.deps.AddSchedulerEvent == nil {
		return nil
	}
	return e.deps.AddSchedulerEvent(ctx, SchedulerEventInput{
		SchedulerID: event.SchedulerID, RunID: event.RunID, TriggerID: event.TriggerID,
		EventType: event.EventType, Level: event.Level, Message: event.Message, Payload: event.Payload,
	})
}

func (e *RunExecutor) updateTriggerEventDelivery(ctx context.Context, run domain.SchedulerRunSummary) {
	if e.deps.UpdateTriggerEventDelivery != nil {
		e.deps.UpdateTriggerEventDelivery(ctx, run)
	}
}

func (e *RunExecutor) notify(reason string) {
	if e.deps.Notify != nil {
		e.deps.Notify(reason)
	}
}

func (e *RunExecutor) newCorrelationID() string {
	if e.deps.NewCorrelationID != nil {
		if id := strings.TrimSpace(e.deps.NewCorrelationID()); id != "" {
			return id
		}
	}
	return uuid.NewString()
}
