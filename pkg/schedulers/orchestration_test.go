package schedulers_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

func TestRunExecutorLifecycleWorkflows(t *testing.T) {
	ctx := context.Background()
	scheduler := domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1", Runtime: domain.SchedulerRuntimeScheduler}, Script: "script"}
	trigger := domain.SchedulerTrigger{ID: "trigger-1", Kind: domain.SchedulerTriggerKindEvent}
	store := &runStoreFake{}
	engine := &schedulerEngineFake{result: schedulers.SchedulerExecutionResult{ResultJSON: `{"ok":true}`, Warnings: []string{"scheduler.session.getSession is deprecated; use scheduler.sandbox.getSandbox"}}}
	var events []string
	var deliveries []domain.SchedulerRunSummary
	var notifications []string
	var refreshes int
	var leaves []string
	executor := schedulers.NewRunExecutor(schedulers.RunExecutorDependencies{
		Store:  store,
		Engine: engine,
		HostFactory: func(domain.Scheduler, schedulers.RuntimeExecutionContext, schedulers.TriggerEventMetadata) schedulers.RunHost {
			return &runHostFake{}
		},
		ArtifactsDir: func(schedulerID, runID string) string {
			return filepath.Join(t.TempDir(), schedulerID, runID)
		},
		WriteArtifact: func(dir, name, content string) error {
			if strings.TrimSpace(dir) == "" || strings.TrimSpace(name) == "" {
				t.Fatalf("write artifact received empty path: %q/%q", dir, name)
			}
			return nil
		},
		EnterRun: func(domain.Scheduler) bool { return true },
		LeaveRun: func(schedulerID string) {
			leaves = append(leaves, schedulerID)
		},
		AddSchedulerEvent: func(_ context.Context, event schedulers.SchedulerEventInput) error {
			eventType := event.EventType
			events = append(events, eventType)
			return nil
		},
		UpdateTriggerEventDelivery: func(_ context.Context, run domain.SchedulerRunSummary) {
			deliveries = append(deliveries, run)
		},
		Notify: func(reason string) {
			notifications = append(notifications, reason)
		},
		Refresh: func(context.Context) error {
			refreshes++
			return nil
		},
	})

	run, err := executor.Run(ctx, schedulers.RunTriggerRequest{Scheduler: scheduler, Trigger: &trigger, PayloadJSON: `{"eventId":"evt-1"}`, Source: "manual"})
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if run.Status != domain.SchedulerRunStatusSucceeded || run.ResultJSON != `{"ok":true}` || run.TriggerID != trigger.ID {
		t.Fatalf("run = %#v", run)
	}
	if len(store.created) != 1 || len(store.updated) != 1 || store.lastError[scheduler.Summary.ID] != "" {
		t.Fatalf("store state = %#v/%#v/%#v", store.created, store.updated, store.lastError)
	}
	if !containsString(events, "scheduler.run.started") || !containsString(events, "scheduler.run.completed") || !containsString(events, "scheduler.deprecated_alias.warning") {
		t.Fatalf("events = %#v", events)
	}
	if len(deliveries) != 2 || len(notifications) != 2 || refreshes != 1 || len(leaves) != 1 {
		t.Fatalf("deliveries/notifications/refreshes/leaves = %d/%d/%d/%d", len(deliveries), len(notifications), refreshes, len(leaves))
	}

	busyStore := &runStoreFake{}
	busyExecutor := schedulers.NewRunExecutor(schedulers.RunExecutorDependencies{
		Store:  busyStore,
		Engine: engine,
		HostFactory: func(domain.Scheduler, schedulers.RuntimeExecutionContext, schedulers.TriggerEventMetadata) schedulers.RunHost {
			return &runHostFake{}
		},
		ArtifactsDir:  func(schedulerID, runID string) string { return filepath.Join(t.TempDir(), schedulerID, runID) },
		WriteArtifact: func(string, string, string) error { return nil },
		EnterRun:      func(domain.Scheduler) bool { return false },
		AddSchedulerEvent: func(_ context.Context, event schedulers.SchedulerEventInput) error {
			eventType := event.EventType
			events = append(events, eventType)
			return nil
		},
		UpdateTriggerEventDelivery: func(context.Context, domain.SchedulerRunSummary) {},
		Notify:                     func(string) {},
	})
	skipped, err := busyExecutor.Run(ctx, schedulers.RunTriggerRequest{Scheduler: scheduler, PayloadJSON: `{}`, Source: "manual"})
	if err != nil {
		t.Fatalf("busy Run returned error: %v", err)
	}
	if skipped.Status != domain.SchedulerRunStatusSkipped || skipped.Error == "" || busyStore.lastError[scheduler.Summary.ID] == "" {
		t.Fatalf("skipped run/store = %#v/%#v", skipped, busyStore.lastError)
	}
	if _, err := busyExecutor.Run(ctx, schedulers.RunTriggerRequest{Scheduler: scheduler, PayloadJSON: `{}`, Source: "manual", Options: schedulers.RunOptions{RetryWhenBusy: true}}); !errors.Is(err, schedulers.ErrRunBusyForRetry) {
		t.Fatalf("busy retry err = %v", err)
	}
}

func TestEventDispatcherWorkflows(t *testing.T) {
	ctx := context.Background()
	store := &eventDeliveryStoreFake{}
	scheduler := domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1", Enabled: true}, Triggers: []domain.SchedulerTrigger{{
		ID:      "trigger-1",
		Kind:    domain.SchedulerTriggerKindEvent,
		Topic:   "topic.one",
		Enabled: true,
	}}}

	noSubscriberAcked := false
	dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx: ctx,
		Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
			return nil
		},
	})
	dispatcher.Dispatch(domain.SchedulerTopicEvent{Topic: "missing", CreatedAt: time.Now().UTC(), NoSubscriberAck: func(context.Context) error {
		noSubscriberAcked = true
		return nil
	}})
	if !noSubscriberAcked {
		t.Fatalf("no subscriber ack was not called")
	}

	retryReason := ""
	dispatcher = schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx: ctx,
		Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
			return []schedulers.EventTarget{{Scheduler: scheduler, Trigger: scheduler.Triggers[0]}}
		},
		IsBusy: func([]schedulers.EventTarget) bool { return true },
	})
	dispatcher.Dispatch(domain.SchedulerTopicEvent{Topic: "topic.one", Source: domain.TopicEventSourceWebhook, CreatedAt: time.Now().UTC(), Retry: func(_ context.Context, _, reason string) error {
		retryReason = reason
		return nil
	}})
	if retryReason != "scheduler is already running" {
		t.Fatalf("retry reason = %q", retryReason)
	}

	runCalled := make(chan string, 1)
	ackCalled := false
	released := false
	dispatcher = schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx: ctx,
		Store:   store,
		Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
			return []schedulers.EventTarget{{Scheduler: scheduler, Trigger: scheduler.Triggers[0]}}
		},
		ReserveSlots: func(domain.SchedulerTopicEvent, int) ([]*events.Reservation, bool) {
			return events.NoopReservations(1), true
		},
		RunTimeout: func(time.Duration) time.Duration { return time.Second },
		Prepare: func(_ context.Context, req schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
			if !req.Options.AlreadyEntered || req.Source != "topic.one" {
				t.Fatalf("prepare source/options = %q/%#v", req.Source, req.Options)
			}
			return schedulers.PreparedRun{
				Scheduler:   req.Scheduler,
				Trigger:     req.Trigger,
				PayloadJSON: req.PayloadJSON,
				Run:         domain.SchedulerRunSummary{SchedulerID: req.Scheduler.Summary.ID, TriggerID: req.Trigger.ID},
			}, nil
		},
		Execute: func(_ context.Context, prepared schedulers.PreparedRun) (domain.SchedulerRunSummary, error) {
			runCalled <- "topic.one:" + prepared.PayloadJSON
			return domain.SchedulerRunSummary{}, nil
		},
		EnterRun: func(domain.Scheduler) bool { return true },
		LeaveRun: func(string) {},
	})
	dispatcher.Dispatch(domain.SchedulerTopicEvent{
		EventID:   "evt-1",
		Topic:     "topic.one",
		CreatedAt: time.Date(2026, 6, 2, 1, 2, 3, 0, time.UTC),
		Payload:   map[string]any{"value": "x"},
		Ack: func(context.Context) error {
			ackCalled = true
			return nil
		},
		Release: func() {
			released = true
		},
	})
	select {
	case got := <-runCalled:
		if !strings.Contains(got, "topic.one:") || !strings.Contains(got, `"value":"x"`) {
			t.Fatalf("run payload = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for dispatched run")
	}
	if !ackCalled || released {
		t.Fatalf("ack/released = %v/%v", ackCalled, released)
	}
	if len(store.deliveries) != 1 || store.deliveries[0].Status != domain.EventDeliveryStatusMatched {
		t.Fatalf("deliveries = %#v", store.deliveries)
	}
}

func TestEventDispatcherWebhookAndWrapperWorkflows(t *testing.T) {
	ctx := context.Background()
	scheduler := domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1", Enabled: true}, Triggers: []domain.SchedulerTrigger{{
		ID:      "trigger-1",
		Kind:    domain.SchedulerTriggerKindEvent,
		Topic:   "topic.webhook",
		Enabled: true,
	}}}
	target := schedulers.EventTarget{Scheduler: scheduler, Trigger: scheduler.Triggers[0]}

	acked := false
	released := false
	dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{})
	dispatcher.AckNoSubscriber(domain.SchedulerTopicEvent{Topic: "missing", Ack: func(context.Context) error {
		acked = true
		return nil
	}})
	dispatcher.Retry(domain.SchedulerTopicEvent{Topic: "retry", Release: func() {
		released = true
	}}, "")
	if !acked || !released {
		t.Fatalf("wrapper ack/release = %v/%v", acked, released)
	}

	retryReason := ""
	dispatcher = schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx: ctx,
		Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
			return []schedulers.EventTarget{target}
		},
		ReserveSlots: func(domain.SchedulerTopicEvent, int) ([]*events.Reservation, bool) {
			return nil, false
		},
	})
	dispatcher.Dispatch(domain.SchedulerTopicEvent{Topic: "topic.webhook", Source: domain.TopicEventSourceWebhook, CreatedAt: time.Now().UTC(), Retry: func(_ context.Context, _, reason string) error {
		retryReason = reason
		return nil
	}})
	if retryReason != "webhook queue is full" {
		t.Fatalf("queue full retry reason = %q", retryReason)
	}

	executed := make(chan string, 1)
	webhookAcked := false
	dispatcher = schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx: ctx,
		Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
			return []schedulers.EventTarget{target}
		},
		ReserveSlots: func(domain.SchedulerTopicEvent, int) ([]*events.Reservation, bool) {
			return events.NoopReservations(1), true
		},
		RunTimeout: func(time.Duration) time.Duration { return time.Second },
		Prepare: func(_ context.Context, req schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
			scheduler, trigger, payloadJSON, source, options := req.Scheduler, req.Trigger, req.PayloadJSON, req.Source, req.Options
			if !options.AlreadyEntered || source != "topic.webhook" || !strings.Contains(payloadJSON, `"topic":"topic.webhook"`) {
				t.Fatalf("Prepare source/options/payload = %q/%#v/%q", source, options, payloadJSON)
			}
			return schedulers.PreparedRun{
				Scheduler:   scheduler,
				Trigger:     trigger,
				Run:         domain.SchedulerRunSummary{SchedulerID: scheduler.Summary.ID, TriggerID: trigger.ID},
				PayloadJSON: payloadJSON,
			}, nil
		},
		Execute: func(_ context.Context, prepared schedulers.PreparedRun) (domain.SchedulerRunSummary, error) {
			executed <- prepared.Scheduler.Summary.ID + "/" + prepared.Run.TriggerID
			return domain.SchedulerRunSummary{}, nil
		},
	})
	dispatcher.Dispatch(domain.SchedulerTopicEvent{Topic: "topic.webhook", Source: domain.TopicEventSourceWebhook, CreatedAt: time.Now().UTC(), Ack: func(context.Context) error {
		webhookAcked = true
		return nil
	}})
	select {
	case got := <-executed:
		if got != "scheduler-1/trigger-1" {
			t.Fatalf("executed target = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for webhook execute")
	}
	if !webhookAcked {
		t.Fatalf("webhook ack was not called")
	}

	entered := 0
	left := make([]string, 0)
	retryReason = ""
	dispatcher = schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx: ctx,
		Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
			second := scheduler
			second.Summary.ID = "scheduler-2"
			return []schedulers.EventTarget{target, {Scheduler: second, Trigger: second.Triggers[0]}}
		},
		ReserveSlots: func(domain.SchedulerTopicEvent, int) ([]*events.Reservation, bool) {
			return events.NoopReservations(2), true
		},
		EnterRun: func(domain.Scheduler) bool {
			entered++
			return entered == 1
		},
		LeaveRun: func(schedulerID string) {
			left = append(left, schedulerID)
		},
	})
	dispatcher.Dispatch(domain.SchedulerTopicEvent{Topic: "topic.webhook", Source: domain.TopicEventSourceWebhook, CreatedAt: time.Now().UTC(), Retry: func(_ context.Context, _, reason string) error {
		retryReason = reason
		return nil
	}})
	if retryReason != "scheduler is already running" || len(left) != 1 || left[0] != "scheduler-1" {
		t.Fatalf("enter retry/left = %q/%#v", retryReason, left)
	}

	rolledBack := make(chan string, 1)
	retryReason = ""
	dispatcher = schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx: ctx,
		Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
			second := scheduler
			second.Summary.ID = "scheduler-2"
			return []schedulers.EventTarget{target, {Scheduler: second, Trigger: second.Triggers[0]}}
		},
		ReserveSlots: func(domain.SchedulerTopicEvent, int) ([]*events.Reservation, bool) {
			return events.NoopReservations(2), true
		},
		Prepare: func(_ context.Context, req schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
			scheduler, trigger, payloadJSON := req.Scheduler, req.Trigger, req.PayloadJSON
			if scheduler.Summary.ID == "scheduler-2" {
				return schedulers.PreparedRun{}, errors.New("prepare failed")
			}
			return schedulers.PreparedRun{
				Scheduler:   scheduler,
				Trigger:     trigger,
				Run:         domain.SchedulerRunSummary{SchedulerID: scheduler.Summary.ID, TriggerID: trigger.ID},
				PayloadJSON: payloadJSON,
			}, nil
		},
		Rollback: func(_ context.Context, prepared schedulers.PreparedRun) {
			rolledBack <- prepared.Scheduler.Summary.ID
		},
	})
	dispatcher.Dispatch(domain.SchedulerTopicEvent{Topic: "topic.webhook", Source: domain.TopicEventSourceWebhook, CreatedAt: time.Now().UTC(), Retry: func(_ context.Context, _, reason string) error {
		retryReason = reason
		return nil
	}})
	select {
	case got := <-rolledBack:
		if got != "scheduler-1" {
			t.Fatalf("rollback call = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for rollback")
	}
	if retryReason != "prepare failed" {
		t.Fatalf("prepare retry reason = %q", retryReason)
	}
}

// TestWebhookDispatchAbortsPreparedRunsWhenAckFails is the regression test for
// the #895 blocker: when the delivery ack does not confirm settlement while the
// webhook dispatcher is preparing runs, the already prepared runs must be
// aborted instead of executed. A lost claim means a stop request canceled the
// event; any other ack error (for example a transient database write failure)
// leaves the stored outcome unknown, so it must fence off execution too.
func TestWebhookDispatchAbortsPreparedRunsWhenAckFails(t *testing.T) {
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
			first := domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1", Enabled: true}}
			second := domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-2", Enabled: true}}
			aborted := make([]string, 0, 2)
			executed := 0
			released := false
			dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
				RootCtx: ctx,
				Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
					return []schedulers.EventTarget{{Scheduler: first}, {Scheduler: second}}
				},
				ReserveSlots: func(domain.SchedulerTopicEvent, int) ([]*events.Reservation, bool) {
					return events.NoopReservations(2), true
				},
				RunTimeout: func(time.Duration) time.Duration { return time.Second },
				Prepare: func(_ context.Context, req schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
					return schedulers.PreparedRun{
						Scheduler: req.Scheduler,
						Run: domain.SchedulerRunSummary{
							ID:          "run-" + req.Scheduler.Summary.ID,
							SchedulerID: req.Scheduler.Summary.ID,
							Status:      domain.SchedulerRunStatusRunning,
						},
					}, nil
				},
				Execute: func(context.Context, schedulers.PreparedRun) (domain.SchedulerRunSummary, error) {
					executed++
					return domain.SchedulerRunSummary{}, nil
				},
				Abort: func(_ context.Context, prepared schedulers.PreparedRun, _ string) {
					aborted = append(aborted, prepared.Run.SchedulerID)
				},
			})
			dispatcher.Dispatch(domain.SchedulerTopicEvent{
				EventID:   "evt-canceled",
				Topic:     "topic.webhook",
				Source:    domain.TopicEventSourceWebhook,
				CreatedAt: time.Now().UTC(),
				Ack: func(context.Context) error {
					return tc.ackErr
				},
				Release: func() {
					released = true
				},
			})
			if executed != 0 {
				t.Fatalf("prepared runs executed after an unconfirmed ack: %d", executed)
			}
			if len(aborted) != 2 || aborted[0] != "scheduler-1" || aborted[1] != "scheduler-2" {
				t.Fatalf("aborted runs = %#v, want both prepared runs", aborted)
			}
			if !released {
				t.Fatal("event in-flight flag was not released after an unconfirmed ack")
			}
		})
	}
}

func TestSchedulerCollectDueAndDispatch(t *testing.T) {
	now := time.Date(2026, 6, 2, 9, 0, 0, 0, time.UTC)
	store := &schedulerStoreFake{}
	schedulerDefinition := domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1", Enabled: true}, Triggers: []domain.SchedulerTrigger{{
		ID:         "interval-1",
		Kind:       domain.SchedulerTriggerKindInterval,
		Enabled:    true,
		IntervalMs: 1000,
		NextFireAt: now.Add(-time.Second),
	}}}
	cached := map[string]domain.Scheduler{schedulerDefinition.Summary.ID: schedulerDefinition}
	var replaced map[string]domain.Scheduler
	runCalled := make(chan string, 1)
	scheduleLoop := schedulers.NewScheduler(schedulers.SchedulerDependencies{
		RootCtx: context.Background(),
		Store:   store,
		Snapshot: func() map[string]domain.Scheduler {
			return cached
		},
		ReplaceCached: func(updated map[string]domain.Scheduler) {
			replaced = updated
			for id, item := range updated {
				cached[id] = item
			}
		},
		RunTimeout: func(time.Duration) time.Duration { return time.Second },
		Run: func(_ context.Context, req schedulers.RunTriggerRequest, _ ...func(context.Context) error) (domain.SchedulerRunSummary, error) {
			runCalled <- req.Scheduler.Summary.ID + "/" + req.Trigger.ID + "/" + req.Source
			return domain.SchedulerRunSummary{}, nil
		},
	})

	jobs := scheduleLoop.CollectDue(now)
	if len(jobs) != 1 || jobs[0].Trigger.ID != "interval-1" || jobs[0].Source != "interval:1000" {
		t.Fatalf("jobs = %#v", jobs)
	}
	if len(replaced) != 1 || len(store.fired) != 1 {
		t.Fatalf("replaced/fired = %#v/%#v", replaced, store.fired)
	}
	next, ok := scheduleLoop.NextFireAt()
	if !ok || !next.After(now) {
		t.Fatalf("next fire = %s/%v", next, ok)
	}

	scheduleLoop.Dispatch(jobs)
	select {
	case got := <-runCalled:
		if got != "scheduler-1/interval-1/interval:1000" {
			t.Fatalf("run call = %q", got)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for scheduled run")
	}
}

// TestRunExecutorAbortsPreparedRunWhenAckFails covers RunExecutor.Run: a run
// prepared before the ack fails must be discarded, never executed, because an
// unconfirmed settlement cannot rule out that the event was canceled.
func TestRunExecutorAbortsPreparedRunWhenAckFails(t *testing.T) {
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
			scheduler := domain.Scheduler{
				Summary: domain.SchedulerSummary{ID: "scheduler-1", Runtime: domain.SchedulerRuntimeScheduler},
				Script:  "script",
			}
			store := &runStoreFake{}
			engine := &countingEngine{}
			var leaves []string
			executor := schedulers.NewRunExecutor(schedulers.RunExecutorDependencies{
				Store:  store,
				Engine: engine,
				HostFactory: func(domain.Scheduler, schedulers.RuntimeExecutionContext, schedulers.TriggerEventMetadata) schedulers.RunHost {
					return &runHostFake{}
				},
				ArtifactsDir: func(schedulerID, runID string) string {
					return filepath.Join(t.TempDir(), schedulerID, runID)
				},
				WriteArtifact: func(string, string, string) error { return nil },
				EnterRun:      func(domain.Scheduler) bool { return true },
				LeaveRun:      func(schedulerID string) { leaves = append(leaves, schedulerID) },
				AddSchedulerEvent: func(context.Context, schedulers.SchedulerEventInput) error {
					return nil
				},
				UpdateTriggerEventDelivery: func(context.Context, domain.SchedulerRunSummary) {},
				Notify:                     func(string) {},
			})
			_, err := executor.Run(ctx, schedulers.RunTriggerRequest{
				Scheduler:   scheduler,
				PayloadJSON: `{}`,
				Source:      "topic",
			}, func(context.Context) error {
				return tc.ackErr
			})
			if !errors.Is(err, tc.ackErr) {
				t.Fatalf("Run error = %v, want %v", err, tc.ackErr)
			}
			if engine.executed != 0 {
				t.Fatalf("engine executed a run after an unconfirmed ack: %d", engine.executed)
			}
			if len(store.created) != 1 || len(store.updated) != 1 {
				t.Fatalf("created/updated runs = %d/%d, want 1 prepared and 1 aborted", len(store.created), len(store.updated))
			}
			if store.updated[0].Status != domain.SchedulerRunStatusFailed || store.updated[0].Error != tc.ackErr.Error() {
				t.Fatalf("aborted run = %+v, want a failed run carrying the ack error", store.updated[0])
			}
			if len(leaves) != 1 || leaves[0] != scheduler.Summary.ID {
				t.Fatalf("leaves = %#v, want the prepared scheduler to be released", leaves)
			}
		})
	}
}

type countingEngine struct {
	schedulerEngineFake
	executed int
}

func (e *countingEngine) Execute(context.Context, schedulers.SchedulerExecutionRequest, schedulers.SchedulerHost) (schedulers.SchedulerExecutionResult, error) {
	e.executed++
	return schedulers.SchedulerExecutionResult{}, nil
}

type runStoreFake struct {
	created   []domain.SchedulerRunSummary
	updated   []domain.SchedulerRunSummary
	lastError map[string]string
}

func (s *runStoreFake) GetSchedulerRun(_ context.Context, schedulerID, runID string) (domain.SchedulerRunSummary, error) {
	for _, runs := range [][]domain.SchedulerRunSummary{s.updated, s.created} {
		for i := len(runs) - 1; i >= 0; i-- {
			if runs[i].SchedulerID == schedulerID && runs[i].ID == runID {
				return runs[i], nil
			}
		}
	}
	return domain.SchedulerRunSummary{}, domain.ErrNotFound
}

func (s *runStoreFake) CreateSchedulerRun(_ context.Context, run domain.SchedulerRunSummary) error {
	s.created = append(s.created, run)
	return nil
}

func (s *runStoreFake) UpdateSchedulerRun(_ context.Context, run domain.SchedulerRunSummary) error {
	s.updated = append(s.updated, run)
	return nil
}

func (s *runStoreFake) UpdateSchedulerLastError(_ context.Context, schedulerID, lastError string) error {
	if s.lastError == nil {
		s.lastError = map[string]string{}
	}
	s.lastError[schedulerID] = lastError
	return nil
}

func (s *runStoreFake) RollbackSchedulerRun(_ context.Context, run domain.SchedulerRunSummary) (bool, error) {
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

type schedulerEngineFake struct {
	result schedulers.SchedulerExecutionResult
	err    error
}

func (e *schedulerEngineFake) Validate(context.Context, string, string) (schedulers.SchedulerValidationResult, error) {
	return schedulers.SchedulerValidationResult{}, nil
}

func (e *schedulerEngineFake) Execute(context.Context, schedulers.SchedulerExecutionRequest, schedulers.SchedulerHost) (schedulers.SchedulerExecutionResult, error) {
	return e.result, e.err
}

type runHostFake struct {
	cleanup int
}

func (h *runHostFake) Log(context.Context, string, any) error { return nil }
func (h *runHostFake) PublishEvent(context.Context, string, string) (domain.TopicEventRecord, error) {
	return domain.TopicEventRecord{}, nil
}
func (h *runHostFake) Agent(context.Context, string, domain.SchedulerAgentRequest) (domain.SchedulerAgentResult, error) {
	return domain.SchedulerAgentResult{}, nil
}
func (h *runHostFake) Command(context.Context, domain.SchedulerCommandRequest) (domain.SchedulerCommandResult, error) {
	return domain.SchedulerCommandResult{}, nil
}
func (h *runHostFake) LLM(context.Context, string, domain.SchedulerLLMRequest) (domain.SchedulerLLMResult, error) {
	return domain.SchedulerLLMResult{}, nil
}
func (h *runHostFake) StateGet(context.Context, string) (string, bool, error) { return "", false, nil }
func (h *runHostFake) StateSet(context.Context, string, string) error         { return nil }
func (h *runHostFake) StateDelete(context.Context, string) error              { return nil }
func (h *runHostFake) CallSandboxRPC(context.Context, string, string) (string, error) {
	return "", nil
}
func (h *runHostFake) CleanupCommandSessions(context.Context) { h.cleanup++ }

type eventDeliveryStoreFake struct {
	deliveries []domain.EventDelivery
}

func (s *eventDeliveryStoreFake) UpsertEventDelivery(_ context.Context, delivery domain.EventDelivery) error {
	s.deliveries = append(s.deliveries, delivery)
	return nil
}

func (s *eventDeliveryStoreFake) GetEventDelivery(_ context.Context, eventID, schedulerID, triggerID string) (domain.EventDelivery, bool, error) {
	for _, delivery := range s.deliveries {
		if delivery.EventID == eventID && delivery.SchedulerID == schedulerID && delivery.TriggerID == triggerID {
			return delivery, true, nil
		}
	}
	return domain.EventDelivery{}, false, nil
}

type schedulerStoreFake struct {
	fired []domain.SchedulerTrigger
}

func (s *schedulerStoreFake) MarkSchedulerTriggerFired(_ context.Context, mark schedulers.SchedulerFireMark) (bool, error) {
	s.fired = append(s.fired, domain.SchedulerTrigger{ID: mark.SchedulerID + "/" + mark.TriggerID, LastFiredAt: mark.LastFiredAt, NextFireAt: mark.NextFireAt})
	return true, nil
}

func (s *schedulerStoreFake) GetScheduler(context.Context, string) (domain.Scheduler, error) {
	return domain.Scheduler{}, domain.ErrNotFound
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func TestRunExecutorDoesNotRecordSkipDuringHistoryRemoval(t *testing.T) {
	ctx := context.Background()
	scheduler := domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1", Enabled: true}}
	store := &runStoreFake{}
	artifactsRoot := t.TempDir()
	var events []string
	executor := schedulers.NewRunExecutor(schedulers.RunExecutorDependencies{
		Store:           store,
		ArtifactsDir:    func(schedulerID, runID string) string { return filepath.Join(artifactsRoot, schedulerID, runID) },
		WriteArtifact:   func(string, string, string) error { t.Error("artifact written during history removal"); return nil },
		EnterRun:        func(domain.Scheduler) bool { return false },
		BeginSkipRecord: func(string) (func(), bool) { return nil, false },
		AddSchedulerEvent: func(_ context.Context, event schedulers.SchedulerEventInput) error {
			events = append(events, event.EventType)
			return nil
		},
		UpdateTriggerEventDelivery: func(context.Context, domain.SchedulerRunSummary) {},
		Notify:                     func(string) {},
	})
	_, err := executor.Run(ctx, schedulers.RunTriggerRequest{Scheduler: scheduler, PayloadJSON: `{}`, Source: "cron"})
	if !errors.Is(err, domain.ErrFailedPrecondition) {
		t.Fatalf("err = %v", err)
	}
	if len(store.created) != 0 || store.lastError[scheduler.Summary.ID] != "" || len(events) != 0 {
		t.Fatalf("history removal invented history: created=%d lastError=%q events=%v", len(store.created), store.lastError[scheduler.Summary.ID], events)
	}
	if entries, _ := os.ReadDir(artifactsRoot); len(entries) != 0 {
		t.Fatalf("artifacts dir created: %v", entries)
	}
	if _, err := executor.Run(ctx, schedulers.RunTriggerRequest{Scheduler: scheduler, PayloadJSON: `{}`, Source: "webhook", Options: schedulers.RunOptions{RetryWhenBusy: true}}); !errors.Is(err, schedulers.ErrRunBusyForRetry) {
		t.Fatalf("webhook delivery should retry later: %v", err)
	}
}

func TestRunExecutorHoldsSkipRecordUntilLastWrite(t *testing.T) {
	ctx := context.Background()
	scheduler := domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1", Enabled: true}}
	store := &runStoreFake{}
	artifactsRoot := t.TempDir()
	held, released := false, 0
	var writes []string
	requireHeld := func(what string) {
		if !held {
			t.Errorf("%s written after the skip record was released", what)
		}
	}
	executor := schedulers.NewRunExecutor(schedulers.RunExecutorDependencies{
		Store:        store,
		ArtifactsDir: func(schedulerID, runID string) string { return filepath.Join(artifactsRoot, schedulerID, runID) },
		WriteArtifact: func(_, name, _ string) error {
			requireHeld(name)
			writes = append(writes, name)
			return nil
		},
		EnterRun: func(domain.Scheduler) bool { return false },
		BeginSkipRecord: func(string) (func(), bool) {
			held = true
			return func() { held = false; released++ }, true
		},
		AddSchedulerEvent: func(_ context.Context, event schedulers.SchedulerEventInput) error {
			requireHeld(event.EventType)
			return nil
		},
		UpdateTriggerEventDelivery: func(context.Context, domain.SchedulerRunSummary) { requireHeld("delivery") },
		Notify:                     func(string) {},
	})
	run, err := executor.Run(ctx, schedulers.RunTriggerRequest{Scheduler: scheduler, PayloadJSON: `{}`, Source: "cron"})
	if err != nil || run.Status != domain.SchedulerRunStatusSkipped {
		t.Fatalf("run=%+v err=%v", run, err)
	}
	if released != 1 || len(writes) != 2 || writes[1] != "error.txt" {
		t.Fatalf("released=%d writes=%v", released, writes)
	}
}
