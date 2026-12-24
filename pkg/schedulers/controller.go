package schedulers

import (
	"context"
	"fmt"
	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type ControllerStore interface {
	RunStore
	SchedulerStore
	EventDeliveryStore

	ListSchedulers(ctx context.Context) ([]domain.Scheduler, error)
	GetScheduler(ctx context.Context, schedulerID string) (domain.Scheduler, error)
	ReplaceSchedulerTriggers(ctx context.Context, schedulerID string, triggers []domain.SchedulerTrigger) ([]domain.SchedulerTrigger, error)
	SetSchedulerTriggerNextFireAt(ctx context.Context, schedulerID, triggerID string, nextFireAt time.Time) error
	SetSchedulerEnabled(ctx context.Context, schedulerID string, enabled bool) error
	SetSchedulerTriggerEnabled(ctx context.Context, schedulerID, triggerID string, enabled bool) error
	AddSchedulerEvent(ctx context.Context, event domain.SchedulerEvent) error
}

type ControllerNotifier interface {
	Notify(reason string)
}

// Observer receives scheduler lifecycle notifications after persistence. The
// implementation must not block the scheduler execution path.
type Observer interface {
	SchedulerEventAdded(ctx context.Context, event domain.SchedulerEvent, projectID, agentName string)
	SchedulerRunStatusChanged(ctx context.Context, previousStatus string, run domain.SchedulerRunSummary, projectID, agentName string)
	SchedulerUpdated(ctx context.Context, scheduler domain.Scheduler, change SchedulerChange)
}

// SchedulerChange explains why a scheduler.updated event was emitted.
type SchedulerChange struct {
	Reason         string
	TriggerID      string
	TriggerEnabled bool
}

const (
	SchedulerChangeEnabled    = "scheduler_enabled"
	SchedulerChangeDisabled   = "scheduler_disabled"
	SchedulerChangeTriggerOn  = "trigger_enabled"
	SchedulerChangeTriggerOff = "trigger_disabled"
	SchedulerChangeConfig     = "config_changed"
	SchedulerChangeRemoved    = "scheduler_removed"
)

type ControllerPublisher interface {
	Publish(event domain.SchedulerTopicEvent) bool
}

type ControllerArtifacts interface {
	RunDir(schedulerID, runID string) string
	Write(dir, name, content string) error
}

type FSArtifacts struct {
	DataRoot string
	// ArchiveRoot is RUN_LOG_ARCHIVE_ROOT, where a run's archived step logs
	// are kept; removing the run removes them as well.
	ArchiveRoot string
}

func (a FSArtifacts) RunDir(schedulerID, runID string) string {
	parts := []string{a.DataRoot, "schedulers", strings.TrimSpace(schedulerID), "runs"}
	if strings.TrimSpace(runID) != "" {
		parts = append(parts, strings.TrimSpace(runID))
	}
	return filepath.Join(parts...)
}

// CellLogPath is where a shell/exec cell of a scheduler run logs its output.
func (a FSArtifacts) CellLogPath(schedulerID, runID, cellID string) string {
	return ArtifactDirs{DataRoot: a.DataRoot}.SchedulerCellLogPath(schedulerID, runID, cellID)
}

func (a FSArtifacts) Write(dir, name, content string) error {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(name) == "" || strings.TrimSpace(content) == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), []byte(strings.TrimSpace(content)+"\n"), 0o644)
}

type ControllerDependencies struct {
	RootCtx      context.Context
	Store        ControllerStore
	Engine       SchedulerEngine
	HostFactory  RunHostFactory
	Notifier     ControllerNotifier
	Observer     Observer
	Publisher    ControllerPublisher
	Artifacts    ControllerArtifacts
	Wake         chan struct{}
	RunTimeout   func(time.Duration) time.Duration
	ReserveSlots func(event domain.SchedulerTopicEvent, count int) ([]*events.Reservation, bool)
	// EventDeliveryScope bounds which Projects receive a published event. An
	// empty value selects the Project scope.
	EventDeliveryScope domain.EventDeliveryScope
	// MaxEventHopDepth bounds vertical event-trigger chaining depth before
	// further dispatch is dead-lettered as max_hop_depth_exceeded.
	MaxEventHopDepth int
	Schedulers       map[string]domain.Scheduler
	Running            map[string]int
	Now                func() time.Time
	NewID              func() string
}

type Controller struct {
	deps ControllerDependencies

	startOnce       sync.Once
	mu              sync.RWMutex
	schedulers      map[string]domain.Scheduler
	running         map[string]int
	historyRemoving map[string]bool
	skipRecording   map[string]int
	runExecutor     *RunExecutor
	invocations     *InvocationExecutor
	schedulerRuns   *SchedulerRunSupervisor
	scheduler       *Scheduler
	eventDispatcher *EventDispatcher
}

// SchedulerRuns returns the capability that owns scheduler-run lifecycle and state.
func (c *Controller) SchedulerRuns() *SchedulerRunSupervisor {
	return c.schedulerRuns
}

func NewController(deps ControllerDependencies) *Controller {
	if deps.RootCtx == nil {
		deps.RootCtx = context.Background()
	}
	if deps.Wake == nil {
		deps.Wake = make(chan struct{}, 1)
	}
	if deps.Schedulers == nil {
		deps.Schedulers = map[string]domain.Scheduler{}
	}
	if deps.Running == nil {
		deps.Running = map[string]int{}
	}
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	if deps.NewID == nil {
		deps.NewID = uuid.NewString
	}
	if deps.EventDeliveryScope == "" {
		deps.EventDeliveryScope = domain.EventDeliveryScopeProject
	}
	c := &Controller{
		deps:       deps,
		schedulers: deps.Schedulers,
		running:    deps.Running,
	}
	c.init()
	return c
}

func (c *Controller) init() {
	if c.runExecutor == nil {
		c.runExecutor = NewRunExecutor(RunExecutorDependencies{
			Store:                      c.deps.Store,
			Engine:                     c.deps.Engine,
			HostFactory:                c.deps.HostFactory,
			ArtifactsDir:               c.RunArtifactsDir,
			WriteArtifact:              c.WriteRunArtifact,
			RemoveArtifacts:            c.RemoveRunArtifacts,
			EnterRun:                   c.EnterRun,
			LeaveRun:                   c.LeaveRun,
			BeginSkipRecord:            c.BeginSkipRecord,
			AddSchedulerEvent:          c.AddSchedulerEvent,
			UpdateTriggerEventDelivery: c.UpdateTriggerEventDelivery,
			Notify:                     c.notify,
			Observer:                   c.deps.Observer,
			Refresh:                    c.Refresh,
			NewCorrelationID:           c.newID,
		})
	}
	if c.invocations == nil {
		c.invocations = NewInvocationExecutor(InvocationExecutorDependencies{
			Engine:          c.deps.Engine,
			HostFactory:     c.deps.HostFactory,
			EnterRun:        c.EnterRun,
			LeaveRun:        c.LeaveRun,
			HistoryRemoving: c.HistoryRemoving,
			NewID:           c.deps.NewID,
		})
	}
	if c.schedulerRuns == nil {
		runStore, _ := c.deps.Store.(schedulerRunStore)
		c.schedulerRuns = newSchedulerRunSupervisor(schedulerRunSupervisorDependencies{
			RootCtx:             c.deps.RootCtx,
			Store:               runStore,
			LoadSchedulerForRun: c.LoadSchedulerForRun,
			Prepare:             c.Prepare,
			Execute:             c.Execute,
			Abort:               c.Abort,
			RunTimeout:          c.runTimeout,
		})
	}
	if c.scheduler == nil {
		c.scheduler = NewScheduler(SchedulerDependencies{
			RootCtx:       c.deps.RootCtx,
			Wake:          c.deps.Wake,
			Store:         c.deps.Store,
			Snapshot:      c.CachedSchedulersMap,
			ReplaceCached: c.ReplaceCachedSchedulers,
			Run:           c.schedulerRuns.runTrigger,
			RunTimeout:    c.runTimeout,
		})
	}
	if c.eventDispatcher == nil {
		c.eventDispatcher = NewEventDispatcher(EventDispatcherDependencies{
			RootCtx: c.deps.RootCtx,
			Store:   c.deps.Store,
			Targets: func(event domain.SchedulerTopicEvent) []EventTarget {
				return CollectEventTargets(c.SnapshotSchedulers(), event, c.EventDeliveryScope())
			},
			IsBusy:       c.AnyTargetBusy,
			ReserveSlots: c.deps.ReserveSlots,
			Prepare:      c.Prepare,
			Execute:      c.schedulerRuns.runPrepared,
			Abort:        c.Abort,
			Rollback:     c.Rollback,
			RunTimeout:   c.runTimeout,
			MaxHopDepth:  c.deps.MaxEventHopDepth,
			EnterRun:     c.EnterRun,
			LeaveRun:     c.LeaveRun,
		})
	}
}

func (c *Controller) Start() {
	if c == nil {
		return
	}
	c.startOnce.Do(func() {
		if err := c.Refresh(c.deps.RootCtx); err != nil {
			slog.Warn("failed to refresh schedulers on startup", "error", err)
		}
		go c.scheduler.Loop()
		go c.EventLoop()
	})
}

func (c *Controller) ScheduleLoop() {
	c.scheduler.Loop()
}

func (c *Controller) Refresh(ctx context.Context) error {
	items, err := c.deps.Store.ListSchedulers(ctx)
	if err != nil {
		return err
	}
	if err := c.initializeCronSchedules(ctx, items); err != nil {
		return err
	}
	next := make(map[string]domain.Scheduler, len(items))
	for _, item := range items {
		next[item.Summary.ID] = CloneScheduler(item)
	}
	previous := c.CachedSchedulersMap()
	c.mu.Lock()
	clear(c.schedulers)
	for id, item := range next {
		c.schedulers[id] = item
	}
	c.mu.Unlock()
	c.observeSchedulerConfigChanges(ctx, previous, next)
	c.WakeScheduler()
	return nil
}

func (c *Controller) Validate(ctx context.Context, runtime, script string) (SchedulerValidationResult, error) {
	return c.deps.Engine.Validate(ctx, runtime, script)
}

func (c *Controller) SetSchedulerEnabled(ctx context.Context, schedulerID string, enabled bool) (domain.Scheduler, error) {
	if err := c.deps.Store.SetSchedulerEnabled(ctx, schedulerID, enabled); err != nil {
		return domain.Scheduler{}, err
	}
	if err := c.Refresh(ctx); err != nil {
		return domain.Scheduler{}, err
	}
	c.notify("scheduler_updated")
	scheduler, err := c.deps.Store.GetScheduler(ctx, schedulerID)
	if err != nil {
		return domain.Scheduler{}, err
	}
	reason := SchedulerChangeDisabled
	if enabled {
		reason = SchedulerChangeEnabled
	}
	c.observeSchedulerUpdated(ctx, scheduler, SchedulerChange{Reason: reason})
	return scheduler, nil
}

func (c *Controller) SetSchedulerTriggerEnabled(ctx context.Context, schedulerID, triggerID string, enabled bool) (domain.Scheduler, error) {
	if err := c.deps.Store.SetSchedulerTriggerEnabled(ctx, schedulerID, triggerID, enabled); err != nil {
		return domain.Scheduler{}, err
	}
	if err := c.Refresh(ctx); err != nil {
		return domain.Scheduler{}, err
	}
	c.notify("scheduler_updated")
	scheduler, err := c.deps.Store.GetScheduler(ctx, schedulerID)
	if err != nil {
		return domain.Scheduler{}, err
	}
	reason := SchedulerChangeTriggerOff
	if enabled {
		reason = SchedulerChangeTriggerOn
	}
	c.observeSchedulerUpdated(ctx, scheduler, SchedulerChange{Reason: reason, TriggerID: triggerID, TriggerEnabled: enabled})
	return scheduler, nil
}

// RunNowRequest describes a manually triggered scheduler run.
type RunNowRequest struct {
	SchedulerID string
	TriggerID   string
	PayloadJSON string
	Timeout     time.Duration
}

func (c *Controller) RunNow(ctx context.Context, req RunNowRequest) (domain.SchedulerRunSummary, error) {
	scheduler, trigger, err := c.LoadSchedulerForRun(ctx, req.SchedulerID, req.TriggerID)
	if err != nil {
		return domain.SchedulerRunSummary{}, err
	}
	runCtx, cancel := context.WithTimeout(c.deps.RootCtx, effectiveSchedulerRunTimeout(scheduler, req.Timeout, c.deps.RunTimeout))
	defer cancel()
	return c.Run(runCtx, RunTriggerRequest{Scheduler: scheduler, Trigger: trigger, PayloadJSON: req.PayloadJSON, Source: "manual"})
}

func (c *Controller) Run(ctx context.Context, req RunTriggerRequest, triggerEventAck ...func(context.Context) error) (domain.SchedulerRunSummary, error) {
	return c.schedulerRuns.runTrigger(ctx, req, triggerEventAck...)
}

func (c *Controller) Prepare(ctx context.Context, req RunTriggerRequest) (PreparedRun, error) {
	return c.runExecutor.Prepare(ctx, req)
}

func (c *Controller) Execute(ctx context.Context, prepared PreparedRun) (domain.SchedulerRunSummary, error) {
	return c.runExecutor.Execute(ctx, prepared)
}

func (c *Controller) Abort(ctx context.Context, prepared PreparedRun, reason string) {
	c.runExecutor.Abort(ctx, prepared, reason)
}

func (c *Controller) Rollback(ctx context.Context, prepared PreparedRun) {
	c.runExecutor.Rollback(ctx, prepared)
}

// Publish raises a system topic attributed to the Project that ctx acts for.
func (c *Controller) Publish(ctx context.Context, topic string, payload map[string]any) {
	if c.deps.Publisher == nil {
		return
	}
	_ = c.deps.Publisher.Publish(domain.SchedulerTopicEvent{
		Topic:              strings.TrimSpace(topic),
		PublisherProjectID: events.PublisherProject(ctx),
		Payload:            payload,
		CreatedAt:          c.now(),
	})
}

func (c *Controller) EventLoop() {
	bus, ok := c.deps.Publisher.(interface {
		Events() <-chan domain.SchedulerTopicEvent
	})
	if !ok || bus == nil {
		return
	}
	for {
		select {
		case <-c.deps.RootCtx.Done():
			return
		case event, ok := <-bus.Events():
			if !ok {
				return
			}
			c.DispatchEvent(event)
		}
	}
}

func (c *Controller) DispatchEvent(event domain.SchedulerTopicEvent) {
	c.eventDispatcher.Dispatch(event)
}

func (c *Controller) CollectDueScheduledRuns(now time.Time) []ScheduledRun {
	return c.scheduler.CollectDue(now)
}

func (c *Controller) DispatchScheduledRuns(jobs []ScheduledRun) {
	c.scheduler.Dispatch(jobs)
}

func (c *Controller) NextScheduledFireAt() (time.Time, bool) {
	return c.scheduler.NextFireAt()
}

func (c *Controller) WakeScheduler() {
	if c == nil || c.deps.Wake == nil {
		return
	}
	select {
	case c.deps.Wake <- struct{}{}:
	default:
	}
}

func (c *Controller) CachedSchedulersMap() map[string]domain.Scheduler {
	c.mu.RLock()
	defer c.mu.RUnlock()
	items := make(map[string]domain.Scheduler, len(c.schedulers))
	for id, item := range c.schedulers {
		items[id] = CloneScheduler(item)
	}
	return items
}

func (c *Controller) ReplaceCachedSchedulers(updatedSchedulers map[string]domain.Scheduler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, item := range updatedSchedulers {
		c.schedulers[id] = CloneScheduler(item)
	}
}

// EventDeliveryScope reports the scope that bounds which Projects receive a
// published event.
func (c *Controller) EventDeliveryScope() domain.EventDeliveryScope {
	return c.deps.EventDeliveryScope
}

func (c *Controller) SnapshotSchedulers() []domain.Scheduler {
	c.mu.RLock()
	defer c.mu.RUnlock()
	items := make([]domain.Scheduler, 0, len(c.schedulers))
	for _, item := range c.schedulers {
		items = append(items, CloneScheduler(item))
	}
	return items
}

func (c *Controller) LoadSchedulerForRun(ctx context.Context, schedulerID, triggerID string) (domain.Scheduler, *domain.SchedulerTrigger, error) {
	scheduler, err := c.deps.Store.GetScheduler(ctx, schedulerID)
	if err != nil {
		return domain.Scheduler{}, nil, err
	}
	if strings.TrimSpace(triggerID) == "" {
		return scheduler, nil, nil
	}
	triggerID = strings.TrimSpace(triggerID)
	for _, item := range scheduler.Triggers {
		if item.ID == triggerID {
			current := item
			return scheduler, &current, nil
		}
	}
	id := strings.TrimSpace(schedulerID) + "/" + triggerID
	return domain.Scheduler{}, nil, domain.ResourceError(domain.ErrNotFound, "scheduler trigger", id, fmt.Sprintf("scheduler trigger %s not found", id), nil)
}

func (c *Controller) UpdateTriggerEventDelivery(ctx context.Context, run domain.SchedulerRunSummary) {
	if c == nil || c.deps.Store == nil {
		return
	}
	eventID := strings.TrimSpace(run.TriggerEventID)
	if eventID == "" || run.SchedulerID == "" || run.TriggerID == "" {
		return
	}
	status := domain.EventDeliveryStatusRunStarted
	errText := ""
	switch run.Status {
	case domain.SchedulerRunStatusSucceeded:
		status = domain.EventDeliveryStatusRunSucceeded
	case domain.SchedulerRunStatusFailed:
		status = domain.EventDeliveryStatusRunFailed
		errText = run.Error
	case domain.SchedulerRunStatusCanceled:
		status = domain.EventDeliveryStatusRunFailed
		errText = run.Error
	case domain.SchedulerRunStatusSkipped:
		status = domain.EventDeliveryStatusSkipped
		errText = run.Error
	}
	if err := c.deps.Store.UpsertEventDelivery(ctx, domain.EventDelivery{
		EventID:     eventID,
		SchedulerID: run.SchedulerID,
		TriggerID:   run.TriggerID,
		RunID:       run.ID,
		Status:      status,
		Error:       errText,
	}); err != nil {
		slog.Warn("failed to update event delivery", "event_id", eventID, "scheduler_id", run.SchedulerID, "trigger_id", run.TriggerID, "run_id", run.ID, "error", err)
	}
}

func (c *Controller) EnterRun(scheduler domain.Scheduler) bool {
	schedulerID := strings.TrimSpace(scheduler.Summary.ID)
	policy := NormalizeConcurrencyPolicy(scheduler.Summary.ConcurrencyPolicy)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.historyRemoving[schedulerID] || (policy != domain.SchedulerConcurrencyPolicyParallel && c.running[schedulerID] > 0) {
		return false
	}
	c.running[schedulerID]++
	return true
}

func (c *Controller) LeaveRun(schedulerID string) {
	schedulerID = strings.TrimSpace(schedulerID)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[schedulerID] <= 1 {
		delete(c.running, schedulerID)
		return
	}
	c.running[schedulerID]--
}

func (c *Controller) AnyTargetBusy(targets []EventTarget) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return AnyTargetBusy(targets, c.running)
}

func (c *Controller) observeSchedulerUpdated(ctx context.Context, scheduler domain.Scheduler, change SchedulerChange) {
	if c.deps.Observer != nil {
		c.deps.Observer.SchedulerUpdated(ctx, scheduler, change)
	}
}

func (c *Controller) observeSchedulerConfigChanges(ctx context.Context, previous, next map[string]domain.Scheduler) {
	if c.deps.Observer == nil {
		return
	}
	for id, scheduler := range next {
		old, existed := previous[id]
		if !existed || old.Summary.ProjectRevision != scheduler.Summary.ProjectRevision {
			c.observeSchedulerUpdated(ctx, scheduler, SchedulerChange{Reason: SchedulerChangeConfig})
		}
	}
	for id, scheduler := range previous {
		if _, exists := next[id]; !exists {
			c.observeSchedulerUpdated(ctx, scheduler, SchedulerChange{Reason: SchedulerChangeRemoved})
		}
	}
}

func (c *Controller) schedulerIdentity(ctx context.Context, schedulerID string) (string, string) {
	schedulerID = strings.TrimSpace(schedulerID)
	if schedulerID == "" {
		return "", ""
	}
	c.mu.RLock()
	scheduler, ok := c.schedulers[schedulerID]
	c.mu.RUnlock()
	if !ok {
		if c.deps.Store == nil {
			return "", ""
		}
		loaded, err := c.deps.Store.GetScheduler(ctx, schedulerID)
		if err != nil {
			return "", ""
		}
		scheduler = loaded
	}
	return scheduler.Summary.ProjectID, scheduler.Summary.AgentName
}

func (c *Controller) AddSchedulerEvent(ctx context.Context, event SchedulerEventInput) error {
	_, err := c.AddSchedulerEventRecord(ctx, event)
	return err
}

func (c *Controller) AddSchedulerEventRecord(ctx context.Context, input SchedulerEventInput) (domain.SchedulerEvent, error) {
	payloadJSON, err := domain.MarshalJSONCompact(input.Payload)
	if err != nil {
		return domain.SchedulerEvent{}, err
	}
	event := domain.SchedulerEvent{
		ID:                  c.newID(),
		SchedulerID:         strings.TrimSpace(input.SchedulerID),
		RunID:               strings.TrimSpace(input.RunID),
		TriggerID:           strings.TrimSpace(input.TriggerID),
		Type:                strings.TrimSpace(input.EventType),
		Level:               firstNonEmpty(strings.TrimSpace(input.Level), "info"),
		Message:             strings.TrimSpace(input.Message),
		PayloadJSON:         payloadJSON,
		LinkedSandboxID:     strings.TrimSpace(input.LinkedSandboxID),
		LinkedCellID:        strings.TrimSpace(input.LinkedCellID),
		LinkedAgentThreadID: strings.TrimSpace(input.LinkedAgentThreadID),
		CreatedAt:           c.now(),
	}
	if err := c.deps.Store.AddSchedulerEvent(ctx, event); err != nil {
		return domain.SchedulerEvent{}, err
	}
	if c.deps.Observer != nil {
		projectID, agentName := strings.TrimSpace(input.ProjectID), strings.TrimSpace(input.AgentName)
		if projectID == "" || agentName == "" {
			resolvedProjectID, resolvedAgentName := c.schedulerIdentity(ctx, event.SchedulerID)
			if projectID == "" {
				projectID = resolvedProjectID
			}
			if agentName == "" {
				agentName = resolvedAgentName
			}
		}
		c.deps.Observer.SchedulerEventAdded(ctx, event, projectID, agentName)
	}
	return event, nil
}

func (c *Controller) RunArtifactsDir(schedulerID, runID string) string {
	if c.deps.Artifacts == nil {
		return ""
	}
	return c.deps.Artifacts.RunDir(schedulerID, runID)
}

func (c *Controller) WriteRunArtifact(dir, name, content string) error {
	if c.deps.Artifacts == nil {
		return nil
	}
	return c.deps.Artifacts.Write(dir, name, content)
}

func (c *Controller) RemoveRunArtifacts(schedulerID, runID, recordedDir string) error {
	if c.deps.Artifacts == nil {
		return nil
	}
	pruner, ok := c.deps.Artifacts.(SchedulerRunArtifactPruner)
	if !ok {
		return nil
	}
	_, err := pruner.RemoveRunArtifacts(schedulerID, runID, recordedDir)
	return err
}

func (c *Controller) notify(reason string) {
	if c.deps.Notifier != nil {
		c.deps.Notifier.Notify(reason)
	}
}

func (c *Controller) runTimeout(override time.Duration) time.Duration {
	if c.deps.RunTimeout != nil {
		return c.deps.RunTimeout(override)
	}
	if override > 0 {
		return override
	}
	return 20 * time.Minute
}

func (c *Controller) now() time.Time {
	if c.deps.Now == nil {
		return time.Now().UTC()
	}
	return c.deps.Now().UTC()
}

func (c *Controller) newID() string {
	if c.deps.NewID == nil {
		return uuid.NewString()
	}
	return c.deps.NewID()
}
