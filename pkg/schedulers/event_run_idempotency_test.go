package schedulers

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// conflictRunStore keeps runs by id and refuses a second insert of the same id,
// like the durable store's ON CONFLICT DO NOTHING.
type conflictRunStore struct {
	mu      sync.Mutex
	runs    map[string]domain.SchedulerRunSummary
	updates []domain.SchedulerRunSummary
}

func newConflictRunStore() *conflictRunStore {
	return &conflictRunStore{runs: map[string]domain.SchedulerRunSummary{}}
}

func (s *conflictRunStore) CreateSchedulerRun(_ context.Context, run domain.SchedulerRunSummary) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.runs[run.ID]; ok {
		return ErrSchedulerRunExists
	}
	s.runs[run.ID] = run
	return nil
}

func (s *conflictRunStore) GetSchedulerRun(_ context.Context, schedulerID, runID string) (domain.SchedulerRunSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, ok := s.runs[runID]
	if !ok || run.SchedulerID != schedulerID {
		return domain.SchedulerRunSummary{}, domain.ErrNotFound
	}
	return run, nil
}

func (s *conflictRunStore) UpdateSchedulerRun(_ context.Context, run domain.SchedulerRunSummary) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[run.ID] = run
	s.updates = append(s.updates, run)
	return nil
}

func (s *conflictRunStore) UpdateSchedulerLastError(context.Context, string, string) error {
	return nil
}

func (s *conflictRunStore) RollbackSchedulerRun(_ context.Context, run domain.SchedulerRunSummary) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runs, run.ID)
	return true, nil
}

func (s *conflictRunStore) createdRuns() []domain.SchedulerRunSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	runs := make([]domain.SchedulerRunSummary, 0, len(s.runs))
	for _, run := range s.runs {
		runs = append(runs, run)
	}
	return runs
}

func (s *conflictRunStore) updateCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.updates)
}

func (s *conflictRunStore) runUpdates() []domain.SchedulerRunSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.SchedulerRunSummary(nil), s.updates...)
}

type countingEngine struct {
	mu    sync.Mutex
	calls int
}

func (e *countingEngine) Validate(context.Context, string, string) (SchedulerValidationResult, error) {
	return SchedulerValidationResult{}, nil
}

func (e *countingEngine) Execute(context.Context, SchedulerExecutionRequest, SchedulerHost) (SchedulerExecutionResult, error) {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	return SchedulerExecutionResult{ResultJSON: `{"ok":true}`}, nil
}

func (e *countingEngine) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

// deliveryProjectionFake stores one delivery row per (event, scheduler,
// trigger) and reports each finished projection, so a test can wait for a run
// instead of sleeping.
type deliveryProjectionFake struct {
	mu       sync.Mutex
	rows     map[string]domain.EventDelivery
	upserts  int
	finished chan domain.EventDelivery
}

func newDeliveryProjectionFake() *deliveryProjectionFake {
	return &deliveryProjectionFake{rows: map[string]domain.EventDelivery{}, finished: make(chan domain.EventDelivery, 8)}
}

func deliveryRowKey(eventID, schedulerID, triggerID string) string {
	return eventID + "\x00" + schedulerID + "\x00" + triggerID
}

func (s *deliveryProjectionFake) UpsertEventDelivery(_ context.Context, delivery domain.EventDelivery) error {
	s.mu.Lock()
	s.rows[deliveryRowKey(delivery.EventID, delivery.SchedulerID, delivery.TriggerID)] = delivery
	s.upserts++
	s.mu.Unlock()
	switch delivery.Status {
	case domain.EventDeliveryStatusRunSucceeded, domain.EventDeliveryStatusRunFailed, domain.EventDeliveryStatusSkipped:
		s.finished <- delivery
	}
	return nil
}

func (s *deliveryProjectionFake) GetEventDelivery(_ context.Context, eventID, schedulerID, triggerID string) (domain.EventDelivery, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delivery, ok := s.rows[deliveryRowKey(eventID, schedulerID, triggerID)]
	return delivery, ok, nil
}

func (s *deliveryProjectionFake) upsertCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.upserts
}

func (s *deliveryProjectionFake) seed(delivery domain.EventDelivery) {
	_ = s.UpsertEventDelivery(context.Background(), delivery)
}

// newIdempotentExecutor wires a RunExecutor whose delivery projection mirrors
// what the daemon stores: the run id plus the status derived from the run.
func newIdempotentExecutor(t *testing.T, store RunStore, engine SchedulerEngine, deliveries *deliveryProjectionFake, eventID string) *RunExecutor {
	t.Helper()
	return newIdempotentExecutorEntering(t, store, engine, deliveries, eventID, func(domain.Scheduler) bool { return true })
}

func newIdempotentExecutorEntering(t *testing.T, store RunStore, engine SchedulerEngine, deliveries *deliveryProjectionFake, eventID string, enter func(domain.Scheduler) bool) *RunExecutor {
	t.Helper()
	artifactsDir := t.TempDir()
	return NewRunExecutor(RunExecutorDependencies{
		Store:       store,
		Engine:      engine,
		HostFactory: func(domain.Scheduler, RuntimeExecutionContext, TriggerEventMetadata) RunHost { return nil },
		ArtifactsDir: func(schedulerID, runID string) string {
			return filepath.Join(artifactsDir, schedulerID, runID)
		},
		WriteArtifact:     func(string, string, string) error { return nil },
		EnterRun:          enter,
		LeaveRun:          func(string) {},
		AddSchedulerEvent: func(context.Context, SchedulerEventInput) error { return nil },
		UpdateTriggerEventDelivery: func(ctx context.Context, run domain.SchedulerRunSummary) {
			if deliveries == nil {
				return
			}
			status := domain.EventDeliveryStatusRunStarted
			switch run.Status {
			case domain.SchedulerRunStatusSucceeded:
				status = domain.EventDeliveryStatusRunSucceeded
			case domain.SchedulerRunStatusFailed, domain.SchedulerRunStatusCanceled:
				status = domain.EventDeliveryStatusRunFailed
			case domain.SchedulerRunStatusSkipped:
				status = domain.EventDeliveryStatusSkipped
			}
			_ = deliveries.UpsertEventDelivery(ctx, domain.EventDelivery{
				EventID: eventID, SchedulerID: run.SchedulerID, TriggerID: run.TriggerID,
				RunID: run.ID, Status: status, Error: run.Error,
			})
		},
	})
}

func eventTriggeredScheduler() (domain.Scheduler, domain.SchedulerTrigger) {
	scheduler := domain.Scheduler{
		Summary: domain.SchedulerSummary{ID: "scheduler-1", ProjectID: "project-1", AgentName: "worker", Enabled: true, Runtime: domain.SchedulerRuntimeScheduler},
		Script:  "script",
	}
	trigger := domain.SchedulerTrigger{ID: "trigger-1", Kind: domain.SchedulerTriggerKindEvent, Topic: "runtime.demo", Enabled: true}
	return scheduler, trigger
}

func TestEventExecutorReusesRunForRedeliveredEvent(t *testing.T) {
	ctx := context.Background()
	scheduler, trigger := eventTriggeredScheduler()
	store := newConflictRunStore()
	engine := &countingEngine{}
	deliveries := newDeliveryProjectionFake()
	executor := newIdempotentExecutor(t, store, engine, deliveries, "evt-1")
	request := RunTriggerRequest{
		Scheduler: scheduler, Trigger: &trigger, EventID: "evt-1",
		PayloadJSON: `{"payload":{"eventId":"evt-1"}}`, Source: "runtime.demo",
	}

	first, err := executor.Run(ctx, request)
	if err != nil {
		t.Fatalf("first run returned error: %v", err)
	}
	request.CorrelationID = "different-group"
	request.PayloadJSON = `{"changed":true}`
	second, err := executor.Run(ctx, request)
	if err != nil {
		t.Fatalf("redelivered run returned error: %v", err)
	}

	wantID := eventRunID("evt-1", "scheduler-1", "trigger-1")
	if first.ID != wantID || second.ID != wantID {
		t.Fatalf("run ids = %q/%q, want the stable %q", first.ID, second.ID, wantID)
	}
	if second.CorrelationID != first.CorrelationID || second.Status != first.Status || second.PayloadJSON != first.PayloadJSON || !second.CompletedAt.Equal(first.CompletedAt) {
		t.Fatalf("redelivery returned a new summary: first=%+v second=%+v", first, second)
	}
	if runs := store.createdRuns(); len(runs) != 1 || runs[0].ID != wantID {
		t.Fatalf("created runs = %#v, want exactly the stable run", runs)
	}
	if calls := engine.callCount(); calls != 1 {
		t.Fatalf("engine calls = %d, want the redelivery to reuse the run", calls)
	}
	if updates := store.updateCount(); updates != 1 {
		t.Fatalf("run updates = %d, want the redelivery to leave the run untouched", updates)
	}
	delivery, found, err := deliveries.GetEventDelivery(ctx, "evt-1", "scheduler-1", "trigger-1")
	if err != nil || !found {
		t.Fatalf("delivery = %+v/%v/%v", delivery, found, err)
	}
	if delivery.RunID != wantID || delivery.Status != domain.EventDeliveryStatusRunSucceeded {
		t.Fatalf("delivery = %+v, want the succeeded stable run", delivery)
	}
}

func TestDuplicateManualRunWhileBusyReturnsExistingSummary(t *testing.T) {
	store := newConflictRunStore()
	scheduler, trigger := eventTriggeredScheduler()
	existing := domain.SchedulerRunSummary{ID: "manual", SchedulerID: scheduler.Summary.ID, Status: domain.SchedulerRunStatusSucceeded, CorrelationID: "original"}
	if err := store.CreateSchedulerRun(t.Context(), existing); err != nil {
		t.Fatal(err)
	}
	executor := newIdempotentExecutorEntering(t, store, &countingEngine{}, nil, "", func(domain.Scheduler) bool { return false })
	got, err := executor.Run(t.Context(), RunTriggerRequest{RunID: existing.ID, Scheduler: scheduler, Trigger: &trigger, Source: "manual", PayloadJSON: `{}`})
	if err != nil || got.ID != existing.ID || got.Status != existing.Status || got.CorrelationID != existing.CorrelationID {
		t.Fatalf("replay while busy = %+v, %v", got, err)
	}
}

func TestConcurrentEventRunsCreateOneRun(t *testing.T) {
	ctx := context.Background()
	scheduler, trigger := eventTriggeredScheduler()
	store := newConflictRunStore()
	engine := &countingEngine{}
	executor := newIdempotentExecutor(t, store, engine, nil, "")
	request := RunTriggerRequest{
		Scheduler: scheduler, Trigger: &trigger, EventID: "evt-2",
		PayloadJSON: `{"payload":{"eventId":"evt-2"}}`, Source: "runtime.demo",
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for index := range errs {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			_, errs[index] = executor.Run(ctx, request)
		}(index)
	}
	wg.Wait()

	for index, err := range errs {
		if err != nil {
			t.Fatalf("concurrent run %d returned error: %v", index, err)
		}
	}
	if runs := store.createdRuns(); len(runs) != 1 {
		t.Fatalf("created runs = %#v, want one run for the raced event", runs)
	}
	if calls := engine.callCount(); calls != 1 {
		t.Fatalf("engine calls = %d, want one execution", calls)
	}
}

func TestEventDispatcherAcksEventWhoseRunAlreadyExists(t *testing.T) {
	ctx := context.Background()
	scheduler, trigger := eventTriggeredScheduler()
	deliveries := newDeliveryProjectionFake()
	deliveries.seed(domain.EventDelivery{
		EventID: "evt-3", SchedulerID: scheduler.Summary.ID, TriggerID: trigger.ID,
		RunID: "run-stable", Status: domain.EventDeliveryStatusRunSucceeded,
	})
	upsertsBefore := deliveries.upsertCount()

	var prepareCalls, acks, retries int
	dispatcher := NewEventDispatcher(EventDispatcherDependencies{
		RootCtx: ctx,
		Store:   deliveries,
		Targets: func(domain.SchedulerTopicEvent) []EventTarget {
			return []EventTarget{{Scheduler: scheduler, Trigger: trigger}}
		},
		Prepare: func(context.Context, RunTriggerRequest) (PreparedRun, error) {
			prepareCalls++
			return PreparedRun{}, nil
		},
		EnterRun: func(domain.Scheduler) bool { return true },
	})
	dispatcher.Dispatch(domain.SchedulerTopicEvent{
		EventID: "evt-3", Topic: "runtime.demo", CreatedAt: time.Now().UTC(),
		Payload: map[string]any{"eventId": "evt-3"},
		Ack: func(context.Context) error {
			acks++
			return nil
		},
		Retry: func(context.Context, string, string) error {
			retries++
			return nil
		},
	})

	if prepareCalls != 0 {
		t.Fatalf("prepare calls = %d, want the delivered event to skip the run", prepareCalls)
	}
	if acks != 1 {
		t.Fatalf("acks = %d, want the redelivered event acknowledged", acks)
	}
	if retries != 0 {
		t.Fatalf("retries = %d, want no retry for a delivered event", retries)
	}
	if upserts := deliveries.upsertCount(); upserts != upsertsBefore {
		t.Fatalf("delivery upserts = %d, want the recorded delivery left alone", upserts)
	}
}

// Two dispatchers may claim and dispatch the same event at the same time; only
// one of them may create the run.
func TestConcurrentDispatchersCreateOneRun(t *testing.T) {
	ctx := context.Background()
	scheduler, trigger := eventTriggeredScheduler()
	store := newConflictRunStore()
	engine := &countingEngine{}
	deliveries := newDeliveryProjectionFake()
	acked := make(chan struct{}, 2)
	event := domain.SchedulerTopicEvent{
		EventID: "evt-5", Topic: "runtime.demo", CreatedAt: time.Now().UTC(),
		Payload: map[string]any{"eventId": "evt-5"},
		Ack: func(context.Context) error {
			acked <- struct{}{}
			return nil
		},
	}
	newDispatcher := func(executor *RunExecutor) *EventDispatcher {
		return NewEventDispatcher(EventDispatcherDependencies{
			RootCtx: ctx,
			Store:   deliveries,
			Targets: func(domain.SchedulerTopicEvent) []EventTarget {
				return []EventTarget{{Scheduler: scheduler, Trigger: trigger}}
			},
			Prepare:  executor.Prepare,
			Execute:  executor.Execute,
			Abort:    executor.Abort,
			EnterRun: func(domain.Scheduler) bool { return true },
			LeaveRun: func(string) {},
		})
	}

	var wg sync.WaitGroup
	for _, executor := range []*RunExecutor{
		newIdempotentExecutor(t, store, engine, deliveries, "evt-5"),
		newIdempotentExecutor(t, store, engine, deliveries, "evt-5"),
	} {
		dispatcher := newDispatcher(executor)
		wg.Add(1)
		go func() {
			defer wg.Done()
			dispatcher.Dispatch(event)
		}()
	}
	select {
	case <-deliveries.finished:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the raced dispatch to finish")
	}
	for index := 0; index < 2; index++ {
		select {
		case <-acked:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for ack %d of the raced event", index+1)
		}
	}
	wg.Wait()

	if runs := store.createdRuns(); len(runs) != 1 {
		t.Fatalf("created runs = %#v, want one run for the raced event", runs)
	}
	if calls := engine.callCount(); calls != 1 {
		t.Fatalf("engine calls = %d, want one execution", calls)
	}
}

// A dispatcher whose ack did not confirm settlement fences the prepared run off
// instead of executing it, and the recorded delivery absorbs the redelivery:
// the redelivery is a pure ack and the event never executes. Restoring
// execution on redelivery needs the abort and the stable run id to agree, which
// is tracked in #913; this test pins the current contract.
func TestEventDispatcherLostAckFencesExecutionAndRedeliveryOnlyAcks(t *testing.T) {
	ctx := context.Background()
	scheduler, trigger := eventTriggeredScheduler()
	store := newConflictRunStore()
	engine := &countingEngine{}
	deliveries := newDeliveryProjectionFake()
	executor := newIdempotentExecutor(t, store, engine, deliveries, "evt-4")

	ackErr := errors.New("connection reset while marking the event published")
	var acks int
	ack := func(context.Context) error {
		acks++
		if acks == 1 {
			return ackErr
		}
		return nil
	}
	dispatcher := NewEventDispatcher(EventDispatcherDependencies{
		RootCtx: ctx,
		Store:   deliveries,
		Targets: func(domain.SchedulerTopicEvent) []EventTarget {
			return []EventTarget{{Scheduler: scheduler, Trigger: trigger}}
		},
		Prepare:  executor.Prepare,
		Execute:  executor.Execute,
		Abort:    executor.Abort,
		EnterRun: func(domain.Scheduler) bool { return true },
		LeaveRun: func(string) {},
	})
	event := domain.SchedulerTopicEvent{
		EventID: "evt-4", Topic: "runtime.demo", CreatedAt: time.Now().UTC(),
		Payload: map[string]any{"eventId": "evt-4"},
		Ack:     ack,
	}
	wantID := eventRunID("evt-4", "scheduler-1", "trigger-1")

	dispatcher.Dispatch(event)
	select {
	case delivery := <-deliveries.finished:
		if delivery.RunID != wantID || delivery.Status != domain.EventDeliveryStatusRunFailed {
			t.Fatalf("finished delivery = %+v, want the aborted run %q", delivery, wantID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the dispatch whose ack failed")
	}
	if acks != 1 {
		t.Fatalf("acks = %d, want the failed ack attempted once", acks)
	}
	if calls := engine.callCount(); calls != 0 {
		t.Fatalf("engine calls = %d, want no execution before a confirmed ack", calls)
	}
	if updates := store.runUpdates(); len(updates) != 1 || updates[0].Status != domain.SchedulerRunStatusFailed || updates[0].Error != ackErr.Error() {
		t.Fatalf("run updates = %+v, want the prepared run aborted with the ack error", updates)
	}
	if runs := store.createdRuns(); len(runs) != 1 {
		t.Fatalf("created runs after the failed ack = %#v, want the prepared run", runs)
	}

	dispatcher.Dispatch(event)

	if acks != 2 {
		t.Fatalf("acks = %d, want the redelivery acknowledged", acks)
	}
	if calls := engine.callCount(); calls != 0 {
		t.Fatalf("engine calls = %d, want the fenced run to stay unexecuted", calls)
	}
	if runs := store.createdRuns(); len(runs) != 1 {
		t.Fatalf("created runs after redelivery = %#v, want the single aborted run", runs)
	}
	delivery, found, err := deliveries.GetEventDelivery(ctx, "evt-4", "scheduler-1", "trigger-1")
	if err != nil || !found {
		t.Fatalf("delivery = %+v/%v/%v", delivery, found, err)
	}
	if delivery.RunID != wantID || delivery.Status != domain.EventDeliveryStatusRunFailed || delivery.Error != ackErr.Error() {
		t.Fatalf("delivery = %+v, want the failed run %q and the ack error", delivery, wantID)
	}
}
