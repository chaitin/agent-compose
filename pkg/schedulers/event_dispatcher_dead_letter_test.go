package schedulers_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

// TestEventDispatcherBusyReleasesWithoutSpendingAttemptBudget pins that a busy
// scheduler releases the event through the capacity callback: the event was
// never attempted, so charging the delivery budget for it could dead-letter an
// event the daemon never even offered to the scheduler.
func TestEventDispatcherBusyReleasesWithoutSpendingAttemptBudget(t *testing.T) {
	ctx := context.Background()
	scheduler := domain.Scheduler{
		Summary: domain.SchedulerSummary{ID: "scheduler-1", Enabled: true},
		Triggers: []domain.SchedulerTrigger{{
			ID: "trigger-1", Kind: domain.SchedulerTriggerKindEvent, Topic: "topic.one", Enabled: true,
		}},
	}
	target := schedulers.EventTarget{Scheduler: scheduler, Trigger: scheduler.Triggers[0]}
	outcome := make(chan string, 1)
	event := domain.SchedulerTopicEvent{
		Topic: "topic.one", Source: domain.TopicEventSourceScheduler,
		Payload: map[string]any{}, CreatedAt: time.Now().UTC(),
		Retry: func(context.Context, string, string) error { outcome <- "retry"; return nil },
		RetryCapacity: func(_ context.Context, dispatchReason, reason string) error {
			outcome <- "capacity:" + dispatchReason + ":" + reason
			return nil
		},
		Release: func() { outcome <- "release" },
	}
	dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx: ctx,
		Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
			return []schedulers.EventTarget{target}
		},
		ReserveSlots: func(domain.SchedulerTopicEvent, int) ([]*events.Reservation, bool) {
			return events.NoopReservations(1), true
		},
		RunTimeout: func(time.Duration) time.Duration { return time.Second },
		EnterRun:   func(domain.Scheduler) bool { return false },
	})
	dispatcher.Dispatch(event)

	select {
	case got := <-outcome:
		if got != "capacity:"+domain.EventDispatchReasonSchedulerBusy+":scheduler is already running" {
			t.Fatalf("outcome = %q, want a capacity release", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no delivery outcome")
	}
}

// TestEventDispatcherDeadLettersPermanentFailures pins which delivery failures
// end the event instead of retrying: an unencodable payload and a matched
// scheduler or trigger that no longer exists cannot be fixed by another
// attempt. Busy and transient failures must still retry through the store so
// the claim keeps the failure reason.
func TestEventDispatcherDeadLettersPermanentFailures(t *testing.T) {
	ctx := context.Background()
	scheduler := domain.Scheduler{
		Summary: domain.SchedulerSummary{ID: "scheduler-1", Enabled: true},
		Triggers: []domain.SchedulerTrigger{{
			ID: "trigger-1", Kind: domain.SchedulerTriggerKindEvent, Topic: "topic.one", Enabled: true,
		}},
	}
	target := schedulers.EventTarget{Scheduler: scheduler, Trigger: scheduler.Triggers[0]}
	missingTrigger := domain.ResourceError(domain.ErrNotFound, "scheduler trigger", "scheduler-1/trigger-1", "scheduler trigger not found", nil)
	missingScheduler := domain.ResourceError(domain.ErrNotFound, "scheduler", "scheduler-1", "scheduler not found", nil)

	for _, test := range []struct {
		name               string
		source             string
		payload            map[string]any
		prepareErr         error
		busy               bool
		want               string
		wantDispatchReason string
		wantReason         string
	}{
		{
			name: "unencodable payload", source: domain.TopicEventSourceScheduler,
			payload: map[string]any{"bad": make(chan int)},
			want:    "dead-letter", wantDispatchReason: domain.EventDispatchReasonInvalidPayload, wantReason: "encode topic event payload",
		},
		{
			name: "trigger no longer exists", source: domain.TopicEventSourceScheduler,
			prepareErr: missingTrigger, want: "dead-letter", wantDispatchReason: domain.EventDispatchReasonTargetUnavailable, wantReason: "scheduler trigger not found",
		},
		{
			name: "scheduler no longer exists", source: domain.TopicEventSourceScheduler,
			prepareErr: missingScheduler, want: "dead-letter", wantDispatchReason: domain.EventDispatchReasonTargetUnavailable, wantReason: "scheduler not found",
		},
		{
			name: "webhook prepare finds no trigger", source: domain.TopicEventSourceWebhook,
			prepareErr: missingTrigger, want: "dead-letter", wantDispatchReason: domain.EventDispatchReasonTargetUnavailable, wantReason: "scheduler trigger not found",
		},
		{
			name: "busy scheduler retries", source: domain.TopicEventSourceScheduler,
			busy: true, want: "retry", wantDispatchReason: domain.EventDispatchReasonSchedulerBusy, wantReason: "scheduler is already running",
		},
		{
			name: "transient failure retries", source: domain.TopicEventSourceScheduler,
			prepareErr: errors.New("engine exploded"), want: "retry", wantDispatchReason: domain.EventDispatchReasonDeliveryError, wantReason: "engine exploded",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			outcome := make(chan string, 1)
			event := domain.SchedulerTopicEvent{
				Topic: "topic.one", Source: test.source, Payload: test.payload, CreatedAt: time.Now().UTC(),
				Retry: func(_ context.Context, dispatchReason, reason string) error {
					outcome <- "retry:" + dispatchReason + ":" + reason
					return nil
				},
				DeadLetter: func(_ context.Context, dispatchReason, reason string) error {
					outcome <- "dead-letter:" + dispatchReason + ":" + reason
					return nil
				},
				Release: func() { outcome <- "release" },
			}
			dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
				RootCtx: ctx,
				Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
					return []schedulers.EventTarget{target}
				},
				ReserveSlots: func(domain.SchedulerTopicEvent, int) ([]*events.Reservation, bool) {
					return events.NoopReservations(1), true
				},
				RunTimeout: func(time.Duration) time.Duration { return time.Second },
				EnterRun:   func(domain.Scheduler) bool { return !test.busy },
				Prepare: func(context.Context, schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
					return schedulers.PreparedRun{}, test.prepareErr
				},
				Execute: func(context.Context, schedulers.PreparedRun) (domain.SchedulerRunSummary, error) {
					return domain.SchedulerRunSummary{}, nil
				},
			})
			dispatcher.Dispatch(event)

			select {
			case got := <-outcome:
				wantPrefix := test.want + ":" + test.wantDispatchReason + ":"
				if !strings.HasPrefix(got, wantPrefix) || !strings.Contains(got, test.wantReason) {
					t.Fatalf("outcome = %q, want prefix %q containing %q", got, wantPrefix, test.wantReason)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("no delivery outcome; want %q", test.want)
			}
		})
	}
}

// TestEventDispatcherDispatchCapacityReleasesWithoutSpendingAttemptBudget pins
// the two capacity gates checked before any delivery is attempted: a matched
// scheduler that is still running and a full webhook queue. Charging the
// attempt budget for either would dead-letter an event the daemon never offered
// to a run, so a long run or a saturated queue could drop an accepted webhook.
func TestEventDispatcherDispatchCapacityReleasesWithoutSpendingAttemptBudget(t *testing.T) {
	ctx := context.Background()
	scheduler := domain.Scheduler{
		Summary: domain.SchedulerSummary{ID: "scheduler-1", Enabled: true},
		Triggers: []domain.SchedulerTrigger{{
			ID: "trigger-1", Kind: domain.SchedulerTriggerKindEvent, Topic: "topic.one", Enabled: true,
		}},
	}
	target := schedulers.EventTarget{Scheduler: scheduler, Trigger: scheduler.Triggers[0]}

	for _, test := range []struct {
		name             string
		isBusy           bool
		reserveSlotFails bool
		want             string
	}{
		{name: "busy scheduler", isBusy: true, want: "capacity:" + domain.EventDispatchReasonSchedulerBusy + ":scheduler is already running"},
		{name: "webhook queue full", reserveSlotFails: true, want: "capacity:" + domain.EventDispatchReasonQueueFull + ":webhook queue is full"},
	} {
		t.Run(test.name, func(t *testing.T) {
			outcome := make(chan string, 4)
			dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
				RootCtx: ctx,
				Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
					return []schedulers.EventTarget{target}
				},
				IsBusy: func([]schedulers.EventTarget) bool { return test.isBusy },
				ReserveSlots: func(domain.SchedulerTopicEvent, int) ([]*events.Reservation, bool) {
					if test.reserveSlotFails {
						return nil, false
					}
					return events.NoopReservations(1), true
				},
				Prepare: func(context.Context, schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
					outcome <- "prepare"
					return schedulers.PreparedRun{}, errors.New("prepared past a capacity gate")
				},
				Execute: func(context.Context, schedulers.PreparedRun) (domain.SchedulerRunSummary, error) {
					outcome <- "execute"
					return domain.SchedulerRunSummary{}, errors.New("executed past a capacity gate")
				},
			})
			dispatcher.Dispatch(domain.SchedulerTopicEvent{
				Topic: "topic.one", Source: domain.TopicEventSourceWebhook,
				Payload: map[string]any{}, CreatedAt: time.Now().UTC(),
				Retry: func(context.Context, string, string) error { outcome <- "retry"; return nil },
				RetryCapacity: func(_ context.Context, dispatchReason, reason string) error {
					outcome <- "capacity:" + dispatchReason + ":" + reason
					return nil
				},
				Release: func() { outcome <- "release" },
			})

			select {
			case got := <-outcome:
				if got != test.want {
					t.Fatalf("outcome = %q, want %q", got, test.want)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("no delivery outcome; want %q", test.want)
			}
		})
	}
}
