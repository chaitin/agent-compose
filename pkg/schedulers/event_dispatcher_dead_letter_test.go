package schedulers_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/events/webhooks"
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
		Retry: func(context.Context, string) error { outcome <- "retry"; return nil },
		RetryCapacity: func(_ context.Context, reason string) error {
			outcome <- "capacity:" + reason
			return nil
		},
		Release: func() { outcome <- "release" },
	}
	dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx: ctx,
		Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
			return []schedulers.EventTarget{target}
		},
		ReserveSlots: func(domain.SchedulerTopicEvent, int) ([]*webhooks.Reservation, bool) {
			return webhooks.NoopReservations(1), true
		},
		RunTimeout: func(time.Duration) time.Duration { return time.Second },
		Run: func(context.Context, schedulers.RunTriggerRequest, ...func(context.Context) error) (domain.SchedulerRunSummary, error) {
			return domain.SchedulerRunSummary{}, schedulers.ErrRunBusyForRetry
		},
	})
	dispatcher.Dispatch(event)

	select {
	case got := <-outcome:
		if got != "capacity:scheduler is already running" {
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
		name       string
		source     string
		payload    map[string]any
		runErr     error
		prepareErr error
		want       string
		wantReason string
	}{
		{
			name: "unencodable payload", source: domain.TopicEventSourceScheduler,
			payload: map[string]any{"bad": make(chan int)},
			want:    "dead-letter", wantReason: "encode topic event payload",
		},
		{
			name: "trigger no longer exists", source: domain.TopicEventSourceScheduler,
			runErr: missingTrigger, want: "dead-letter", wantReason: "scheduler trigger not found",
		},
		{
			name: "scheduler no longer exists", source: domain.TopicEventSourceScheduler,
			runErr: missingScheduler, want: "dead-letter", wantReason: "scheduler not found",
		},
		{
			name: "webhook prepare finds no trigger", source: domain.TopicEventSourceWebhook,
			prepareErr: missingTrigger, want: "dead-letter", wantReason: "scheduler trigger not found",
		},
		{
			name: "busy scheduler retries", source: domain.TopicEventSourceScheduler,
			runErr: schedulers.ErrRunBusyForRetry,
			want:   "retry", wantReason: "scheduler is already running",
		},
		{
			name: "transient failure retries", source: domain.TopicEventSourceScheduler,
			runErr: errors.New("engine exploded"), want: "retry", wantReason: "engine exploded",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			outcome := make(chan string, 1)
			event := domain.SchedulerTopicEvent{
				Topic: "topic.one", Source: test.source, Payload: test.payload, CreatedAt: time.Now().UTC(),
				Retry: func(_ context.Context, reason string) error {
					outcome <- "retry:" + reason
					return nil
				},
				DeadLetter: func(_ context.Context, reason string) error {
					outcome <- "dead-letter:" + reason
					return nil
				},
				Release: func() { outcome <- "release" },
			}
			dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
				RootCtx: ctx,
				Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
					return []schedulers.EventTarget{target}
				},
				ReserveSlots: func(domain.SchedulerTopicEvent, int) ([]*webhooks.Reservation, bool) {
					return webhooks.NoopReservations(1), true
				},
				RunTimeout: func(time.Duration) time.Duration { return time.Second },
				Run: func(context.Context, schedulers.RunTriggerRequest, ...func(context.Context) error) (domain.SchedulerRunSummary, error) {
					return domain.SchedulerRunSummary{}, test.runErr
				},
				Prepare: func(context.Context, schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
					return schedulers.PreparedRun{}, test.prepareErr
				},
			})
			dispatcher.Dispatch(event)

			select {
			case got := <-outcome:
				if !strings.HasPrefix(got, test.want+":") || !strings.Contains(got, test.wantReason) {
					t.Fatalf("outcome = %q, want %q containing %q", got, test.want, test.wantReason)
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
		{name: "busy scheduler", isBusy: true, want: "capacity:scheduler is already running"},
		{name: "webhook queue full", reserveSlotFails: true, want: "capacity:webhook queue is full"},
	} {
		t.Run(test.name, func(t *testing.T) {
			outcome := make(chan string, 4)
			dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
				RootCtx: ctx,
				Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
					return []schedulers.EventTarget{target}
				},
				IsBusy: func([]schedulers.EventTarget) bool { return test.isBusy },
				ReserveSlots: func(domain.SchedulerTopicEvent, int) ([]*webhooks.Reservation, bool) {
					if test.reserveSlotFails {
						return nil, false
					}
					return webhooks.NoopReservations(1), true
				},
				Prepare: func(context.Context, schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
					outcome <- "prepare"
					return schedulers.PreparedRun{}, errors.New("prepared past a capacity gate")
				},
				Run: func(context.Context, schedulers.RunTriggerRequest, ...func(context.Context) error) (domain.SchedulerRunSummary, error) {
					outcome <- "run"
					return domain.SchedulerRunSummary{}, errors.New("ran past a capacity gate")
				},
			})
			dispatcher.Dispatch(domain.SchedulerTopicEvent{
				Topic: "topic.one", Source: domain.TopicEventSourceWebhook,
				Payload: map[string]any{}, CreatedAt: time.Now().UTC(),
				Retry: func(context.Context, string) error { outcome <- "retry"; return nil },
				RetryCapacity: func(_ context.Context, reason string) error {
					outcome <- "capacity:" + reason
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
