package schedulers

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/chaitin/agent-compose/pkg/events/webhooks"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

type EventDeliveryStore interface {
	UpsertEventDelivery(ctx context.Context, delivery domain.EventDelivery) error
	// GetEventDelivery returns the delivery projection of one (event,
	// scheduler, trigger), reporting false when it was never recorded.
	GetEventDelivery(ctx context.Context, eventID, schedulerID, triggerID string) (domain.EventDelivery, bool, error)
}

type EventDispatcherDependencies struct {
	RootCtx      context.Context
	Store        EventDeliveryStore
	Targets      func(event domain.SchedulerTopicEvent) []EventTarget
	IsBusy       func(targets []EventTarget) bool
	ReserveSlots func(event domain.SchedulerTopicEvent, count int) ([]*webhooks.Reservation, bool)
	Run          func(ctx context.Context, req RunTriggerRequest, triggerEventAck ...func(context.Context) error) (domain.SchedulerRunSummary, error)
	Prepare      func(ctx context.Context, req RunTriggerRequest) (PreparedRun, error)
	Execute      func(ctx context.Context, prepared PreparedRun) (domain.SchedulerRunSummary, error)
	Abort        func(ctx context.Context, prepared PreparedRun, reason string)
	RunTimeout   func(time.Duration) time.Duration
	EnterRun     func(scheduler domain.Scheduler) bool
	LeaveRun     func(schedulerID string)
}

type EventDispatcher struct {
	deps EventDispatcherDependencies
}

func NewEventDispatcher(deps EventDispatcherDependencies) *EventDispatcher {
	if deps.RootCtx == nil {
		deps.RootCtx = context.Background()
	}
	return &EventDispatcher{deps: deps}
}

// TopicEventCallbackPayloadJSON is the payload a scheduler callback receives
// for a bus-delivered topic event: the event payload wrapped in a
// {topic, createdAt, payload} envelope.
//
// The envelope also carries the topic event id at its top level when the event
// has one. The delivery projection reads this document, so the id must not
// depend on the producer having embedded one in the payload body.
func TopicEventCallbackPayloadJSON(event domain.SchedulerTopicEvent) (string, error) {
	document := map[string]any{
		"topic":     event.Topic,
		"createdAt": event.CreatedAt.Format(time.RFC3339Nano),
		"payload":   event.Payload,
	}
	if eventID := strings.TrimSpace(event.EventID); eventID != "" {
		document["eventId"] = eventID
	}
	return domain.MarshalJSONCompact(document)
}

func (d *EventDispatcher) Dispatch(event domain.SchedulerTopicEvent) {
	payloadJSON, err := TopicEventCallbackPayloadJSON(event)
	if err != nil {
		slog.Warn("failed to encode scheduler topic event payload", "topic", event.Topic, "error", err)
		return
	}
	targets := d.collectTargets(event)
	targets = DedupeWebhookEventTargets(event, targets)
	if len(targets) == 0 {
		d.ackNoSubscriber(event)
		return
	}
	targets = d.pendingTargets(event, targets)
	if len(targets) == 0 {
		// Every matched trigger already has a run for this event, so a
		// redelivery only owes the ack; preparing the run again would execute
		// the same event a second time.
		d.ack(event)
		return
	}
	if d.shouldRetryForBusy(event, targets) {
		d.retry(event, "scheduler is already running")
		return
	}
	reservations, ok := d.reserveQueueSlots(event, len(targets))
	if !ok {
		d.retry(event, "webhook queue is full")
		return
	}
	if event.Source == domain.TopicEventSourceWebhook {
		d.dispatchWebhookTargets(event, targets, payloadJSON, reservations)
		return
	}
	d.dispatchTargets(event, targets, payloadJSON, reservations)
}

func (d *EventDispatcher) AckNoSubscriber(event domain.SchedulerTopicEvent) {
	d.ackNoSubscriber(event)
}

func (d *EventDispatcher) Retry(event domain.SchedulerTopicEvent, reason string) {
	d.retry(event, reason)
}

func (d *EventDispatcher) ackNoSubscriber(event domain.SchedulerTopicEvent) {
	ack := event.NoSubscriberAck
	if ack == nil {
		ack = event.Ack
	}
	if ack != nil {
		if err := ack(d.rootCtx()); err != nil {
			slog.Warn("failed to mark unmatched scheduler topic event published", "event_id", event.EventID, "topic", event.Topic, "error", err)
		}
	}
}

func (d *EventDispatcher) dispatchTargets(event domain.SchedulerTopicEvent, targets []EventTarget, payloadJSON string, reservations []*webhooks.Reservation) {
	for _, target := range targets {
		d.recordMatched(event, target)
		reservation := reservations[0]
		reservations = reservations[1:]
		runCtx, cancel := context.WithTimeout(d.rootCtx(), d.runTimeoutFor(target.Scheduler, 0))
		go func(target EventTarget, payloadJSON string, topic string, ack func(context.Context) error, release func(), reservation *webhooks.Reservation) {
			defer cancel()
			defer reservation.Release()
			if _, err := d.deps.Run(runCtx, RunTriggerRequest{
				Scheduler: target.Scheduler, Trigger: &target.Trigger, EventID: event.EventID, PayloadJSON: payloadJSON, Source: topic,
				Options: RunOptions{RetryWhenBusy: event.Source == domain.TopicEventSourceWebhook},
			}, ack); err != nil {
				if errors.Is(err, ErrRunBusyForRetry) {
					d.retry(event, "scheduler is already running")
					return
				}
				slog.Warn("scheduler event run failed", "scheduler_id", target.Scheduler.Summary.ID, "trigger_id", target.Trigger.ID, "topic", topic, "error", err)
				if release != nil {
					release()
				}
			}
		}(target, payloadJSON, event.Topic, event.Ack, event.Release, reservation)
	}
}

func (d *EventDispatcher) dispatchWebhookTargets(event domain.SchedulerTopicEvent, targets []EventTarget, payloadJSON string, reservations []*webhooks.Reservation) {
	acquiredSchedulerIDs := make([]string, 0, len(targets))
	for _, target := range targets {
		if !d.enterRun(target.Scheduler) {
			for _, schedulerID := range acquiredSchedulerIDs {
				d.leaveRun(schedulerID)
			}
			for _, reservation := range reservations {
				reservation.Release()
			}
			d.retry(event, "scheduler is already running")
			return
		}
		acquiredSchedulerIDs = append(acquiredSchedulerIDs, target.Scheduler.Summary.ID)
	}
	prepared := make([]PreparedRun, 0, len(targets))
	for index, target := range targets {
		preparedRun, err := d.deps.Prepare(d.rootCtx(), RunTriggerRequest{
			Scheduler: target.Scheduler, Trigger: &target.Trigger, EventID: event.EventID, PayloadJSON: payloadJSON, Source: event.Topic, Options: RunOptions{AlreadyEntered: true},
		})
		if err != nil {
			for _, item := range prepared {
				d.deps.Abort(context.WithoutCancel(d.rootCtx()), item, err.Error())
			}
			for _, schedulerID := range acquiredSchedulerIDs[index+1:] {
				d.leaveRun(schedulerID)
			}
			for _, reservation := range reservations {
				reservation.Release()
			}
			reason := err.Error()
			if errors.Is(err, ErrRunBusyForRetry) {
				reason = "scheduler is already running"
			}
			d.retry(event, reason)
			return
		}
		prepared = append(prepared, preparedRun)
	}
	if event.Ack != nil {
		if err := event.Ack(d.rootCtx()); err != nil {
			slog.Warn("failed to mark scheduler topic event published", "event_id", event.EventID, "topic", event.Topic, "error", err)
		}
	}
	for index, item := range prepared {
		var reservation *webhooks.Reservation
		if index < len(reservations) {
			reservation = reservations[index]
		}
		runCtx, cancel := context.WithTimeout(d.rootCtx(), d.runTimeoutFor(item.Scheduler, 0))
		go func(item PreparedRun, reservation *webhooks.Reservation) {
			defer cancel()
			defer reservation.Release()
			if _, err := d.deps.Execute(runCtx, item); err != nil {
				slog.Warn("scheduler event run failed", "scheduler_id", item.Scheduler.Summary.ID, "trigger_id", item.Run.TriggerID, "topic", event.Topic, "error", err)
			}
		}(item, reservation)
	}
}

func (d *EventDispatcher) recordMatched(event domain.SchedulerTopicEvent, target EventTarget) {
	if event.EventID == "" || d.deps.Store == nil {
		return
	}
	if err := d.deps.Store.UpsertEventDelivery(d.rootCtx(), domain.EventDelivery{
		EventID:     event.EventID,
		SchedulerID: target.Scheduler.Summary.ID,
		TriggerID:   target.Trigger.ID,
		Status:      domain.EventDeliveryStatusMatched,
	}); err != nil {
		slog.Warn("failed to record event delivery match", "event_id", event.EventID, "scheduler_id", target.Scheduler.Summary.ID, "trigger_id", target.Trigger.ID, "error", err)
	}
}

// pendingTargets drops triggers that already have a run for this event. The
// delivery row is the durable record of that run: an ack that failed after the
// run started leaves it behind, and the run itself may also be found by its
// stable id when the delivery projection has not caught up yet.
func (d *EventDispatcher) pendingTargets(event domain.SchedulerTopicEvent, targets []EventTarget) []EventTarget {
	if event.EventID == "" || d.deps.Store == nil {
		return targets
	}
	pending := make([]EventTarget, 0, len(targets))
	for _, target := range targets {
		delivery, found, err := d.deps.Store.GetEventDelivery(d.rootCtx(), event.EventID, target.Scheduler.Summary.ID, target.Trigger.ID)
		if err != nil {
			slog.Warn("failed to read event delivery", "event_id", event.EventID, "scheduler_id", target.Scheduler.Summary.ID, "trigger_id", target.Trigger.ID, "error", err)
			pending = append(pending, target)
			continue
		}
		if found && strings.TrimSpace(delivery.RunID) != "" {
			continue
		}
		pending = append(pending, target)
	}
	return pending
}

func (d *EventDispatcher) ack(event domain.SchedulerTopicEvent) {
	if event.Ack == nil {
		return
	}
	if err := event.Ack(d.rootCtx()); err != nil {
		slog.Warn("failed to mark scheduler topic event published", "event_id", event.EventID, "topic", event.Topic, "error", err)
	}
}

func (d *EventDispatcher) retry(event domain.SchedulerTopicEvent, reason string) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "scheduler topic event retry requested"
	}
	if event.Retry != nil {
		if err := event.Retry(d.rootCtx(), reason, time.Now().UTC().Add(time.Second)); err != nil {
			slog.Warn("failed to retry scheduler topic event", "event_id", event.EventID, "topic", event.Topic, "reason", reason, "error", err)
		}
		return
	}
	if event.Release != nil {
		event.Release()
	}
}

func (d *EventDispatcher) collectTargets(event domain.SchedulerTopicEvent) []EventTarget {
	if d.deps.Targets == nil {
		return nil
	}
	return d.deps.Targets(event)
}

func (d *EventDispatcher) shouldRetryForBusy(event domain.SchedulerTopicEvent, targets []EventTarget) bool {
	if event.Source != domain.TopicEventSourceWebhook || len(targets) == 0 || d.deps.IsBusy == nil {
		return false
	}
	return d.deps.IsBusy(targets)
}

func (d *EventDispatcher) reserveQueueSlots(event domain.SchedulerTopicEvent, count int) ([]*webhooks.Reservation, bool) {
	if count <= 0 {
		return nil, true
	}
	if d.deps.ReserveSlots == nil {
		return webhooks.NoopReservations(count), true
	}
	return d.deps.ReserveSlots(event, count)
}

func (d *EventDispatcher) rootCtx() context.Context {
	if d.deps.RootCtx == nil {
		return context.Background()
	}
	return d.deps.RootCtx
}

func (d *EventDispatcher) runTimeoutFor(scheduler domain.Scheduler, override time.Duration) time.Duration {
	return effectiveSchedulerRunTimeout(scheduler, override, d.deps.RunTimeout)
}

func (d *EventDispatcher) enterRun(scheduler domain.Scheduler) bool {
	if d.deps.EnterRun == nil {
		return true
	}
	return d.deps.EnterRun(scheduler)
}

func (d *EventDispatcher) leaveRun(schedulerID string) {
	if d.deps.LeaveRun != nil {
		d.deps.LeaveRun(schedulerID)
	}
}
