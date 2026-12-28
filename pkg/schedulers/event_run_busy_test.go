package schedulers

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// A busy scheduler must not consume an event-triggered run's stable id. The
// skipped record would carry that id and a delivery pointing at it, so the
// redelivery of the event would look delivered and never execute.
func TestRunExecutorBusyEventRunReturnsBusyForRetry(t *testing.T) {
	ctx := context.Background()
	scheduler, trigger := eventTriggeredScheduler()
	store := newConflictRunStore()
	deliveries := newDeliveryProjectionFake()
	executor := newIdempotentExecutorEntering(t, store, &countingEngine{}, deliveries, "evt-busy",
		func(domain.Scheduler) bool { return false })

	_, err := executor.Prepare(ctx, RunTriggerRequest{
		Scheduler: scheduler, Trigger: &trigger, EventID: "evt-busy",
		PayloadJSON: `{"eventId":"evt-busy","payload":{"eventId":"evt-busy"}}`, Source: "runtime.demo",
	})
	if !errors.Is(err, ErrRunBusyForRetry) {
		t.Fatalf("prepare error = %v, want %v", err, ErrRunBusyForRetry)
	}
	if runs := store.createdRuns(); len(runs) != 0 {
		t.Fatalf("created runs = %#v, want no run for a busy scheduler", runs)
	}
	if upserts := deliveries.upsertCount(); upserts != 0 {
		t.Fatalf("delivery upserts = %d, want no delivery for a busy scheduler", upserts)
	}
}

// The dispatcher must hand a busy event back for retry instead of acking it,
// and the retry must then run it exactly once.
func TestEventDispatcherRedeliversBusyEventAndRunsItOnceIdle(t *testing.T) {
	ctx := context.Background()
	scheduler, trigger := eventTriggeredScheduler()
	store := newConflictRunStore()
	engine := &countingEngine{}
	deliveries := newDeliveryProjectionFake()
	var busy atomic.Bool
	busy.Store(true)
	var acks, retries atomic.Int32
	acked := make(chan struct{}, 2)
	retried := make(chan struct{}, 2)
	event := domain.SchedulerTopicEvent{
		EventID: "evt-busy", Topic: "runtime.demo", CreatedAt: time.Now().UTC(),
		Payload: map[string]any{"eventId": "evt-busy"},
		Ack: func(context.Context) error {
			acks.Add(1)
			acked <- struct{}{}
			return nil
		},
		Retry: func(context.Context, string, string) error {
			retries.Add(1)
			retried <- struct{}{}
			return nil
		},
	}
	executor := newIdempotentExecutorEntering(t, store, engine, deliveries, "evt-busy",
		func(domain.Scheduler) bool { return true })
	dispatcher := NewEventDispatcher(EventDispatcherDependencies{
		RootCtx: ctx,
		Store:   deliveries,
		Targets: func(domain.SchedulerTopicEvent) []EventTarget {
			return []EventTarget{{Scheduler: scheduler, Trigger: trigger}}
		},
		Prepare:  executor.Prepare,
		Execute:  executor.Execute,
		Abort:    executor.Abort,
		EnterRun: func(domain.Scheduler) bool { return !busy.Load() },
		LeaveRun: func(string) {},
	})

	dispatcher.Dispatch(event)
	select {
	case <-retried:
	case <-acked:
		t.Fatal("busy event was acknowledged, so the dispatcher consumed it")
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the busy dispatch")
	}

	busy.Store(false)
	dispatcher.Dispatch(event)
	select {
	case <-acked:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the idle dispatch to acknowledge")
	}
	select {
	case delivery := <-deliveries.finished:
		if delivery.Status != domain.EventDeliveryStatusRunSucceeded {
			t.Fatalf("finished delivery = %+v, want the redelivered run to succeed", delivery)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the redelivered run to finish")
	}

	runs := store.createdRuns()
	if len(runs) != 1 {
		t.Fatalf("created runs = %#v, want one run for the redelivered event", runs)
	}
	if want := eventRunID("evt-busy", scheduler.Summary.ID, trigger.ID); runs[0].ID != want {
		t.Fatalf("run id = %q, want the stable event run id %q", runs[0].ID, want)
	}
	if calls := engine.callCount(); calls != 1 {
		t.Fatalf("engine calls = %d, want one execution", calls)
	}
	if got := acks.Load(); got != 1 {
		t.Fatalf("acks = %d, want the event acknowledged once, after the run", got)
	}
	if got := retries.Load(); got != 1 {
		t.Fatalf("retries = %d, want the busy dispatch retried once", got)
	}
}
