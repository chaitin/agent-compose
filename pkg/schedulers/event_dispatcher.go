package schedulers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/chaitin/agent-compose/pkg/events"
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
	ReserveSlots func(event domain.SchedulerTopicEvent, count int) ([]*events.Reservation, bool)
	Prepare      func(ctx context.Context, req RunTriggerRequest) (PreparedRun, error)
	Execute      func(ctx context.Context, prepared PreparedRun) (domain.SchedulerRunSummary, error)
	Abort        func(ctx context.Context, prepared PreparedRun, reason string)
	Rollback     func(ctx context.Context, prepared PreparedRun)
	RunTimeout   func(time.Duration) time.Duration
	MaxHopDepth  int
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
	if deps.MaxHopDepth <= 0 {
		deps.MaxHopDepth = events.DefaultEventMaxHopDepth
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
	if d.deps.MaxHopDepth > 0 && event.HopDepth > d.deps.MaxHopDepth {
		slog.Warn("dead-lettering scheduler topic event exceeding max hop depth", "event_id", event.EventID, "topic", event.Topic, "hop_depth", event.HopDepth, "max_hop_depth", d.deps.MaxHopDepth)
		d.deadLetter(event, domain.EventDispatchReasonMaxHopDepthExceeded, fmt.Sprintf("event hop depth %d exceeds maximum %d", event.HopDepth, d.deps.MaxHopDepth))
		return
	}
	payloadJSON, err := TopicEventCallbackPayloadJSON(event)
	if err != nil {
		slog.Warn("failed to encode scheduler topic event payload", "topic", event.Topic, "error", err)
		// No attempt can deliver a payload that does not encode, so spend no
		// attempt budget on it.
		d.deadLetter(event, domain.EventDispatchReasonInvalidPayload, fmt.Sprintf("encode topic event payload: %v", err))
		return
	}
	targets := d.collectTargets(event)
	targets = DedupeEventTargets(event, targets)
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
	if d.shouldRetryForBusy(targets) {
		d.retryCapacity(event, domain.EventDispatchReasonSchedulerBusy, "scheduler is already running")
		return
	}
	reservations, ok := d.reserveQueueSlots(event, len(targets))
	if !ok {
		d.retryCapacity(event, domain.EventDispatchReasonQueueFull, "webhook queue is full")
		return
	}
	d.dispatchTargets(event, targets, payloadJSON, reservations)
}

func (d *EventDispatcher) AckNoSubscriber(event domain.SchedulerTopicEvent) {
	d.ackNoSubscriber(event)
}

func (d *EventDispatcher) Retry(event domain.SchedulerTopicEvent, reason string) {
	d.retry(event, domain.EventDispatchReasonDeliveryError, reason)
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

// dispatchTargets admits every target before preparing any run, then settles
// the event once and executes the prepared runs. Admission is all-or-nothing:
// when one target cannot enter, no sibling may stay prepared, because the
// settlement that would release a prepared run also releases the claim the
// other targets depend on. A prepared run that loses that claim is aborted and
// keeps a stable run id, which a redelivery treats as already delivered.
func (d *EventDispatcher) dispatchTargets(event domain.SchedulerTopicEvent, targets []EventTarget, payloadJSON string, reservations []*events.Reservation) {
	for _, target := range targets {
		d.recordMatched(event, target)
	}
	acquiredSchedulerIDs := make([]string, 0, len(targets))
	for _, target := range targets {
		if !d.enterRun(target.Scheduler) {
			for _, schedulerID := range acquiredSchedulerIDs {
				d.leaveRun(schedulerID)
			}
			for _, reservation := range reservations {
				reservation.Release()
			}
			d.retryCapacity(event, domain.EventDispatchReasonSchedulerBusy, "scheduler is already running")
			return
		}
		acquiredSchedulerIDs = append(acquiredSchedulerIDs, target.Scheduler.Summary.ID)
	}
	var triggerEvent TriggerEventMetadata
	if eventID := strings.TrimSpace(event.EventID); eventID != "" {
		triggerEvent = TriggerEventMetadata{
			EventID:        eventID,
			Sequence:       event.Sequence,
			CorrelationID:  strings.TrimSpace(event.CorrelationID),
			PublisherRunID: strings.TrimSpace(event.PublisherRunID),
			PublisherType:  strings.TrimSpace(event.PublisherType),
			HopDepth:       event.HopDepth,
		}
	}
	prepared := make([]PreparedRun, 0, len(targets))
	for index, target := range targets {
		preparedRun, err := d.deps.Prepare(d.rootCtx(), RunTriggerRequest{
			Scheduler: target.Scheduler, Trigger: &target.Trigger, TriggerEvent: triggerEvent, PayloadJSON: payloadJSON, Source: event.Topic,
			Options: RunOptions{AlreadyEntered: true, deferStartNotification: true},
		})
		if err != nil {
			d.rollbackPrepared(prepared)
			for _, schedulerID := range acquiredSchedulerIDs[index+1:] {
				d.leaveRun(schedulerID)
			}
			for _, reservation := range reservations {
				reservation.Release()
			}
			reason := err.Error()
			if errors.Is(err, ErrRunBusyForRetry) {
				d.retryCapacity(event, domain.EventDispatchReasonSchedulerBusy, "scheduler is already running")
				return
			}
			if dispatchReason, permanent := permanentEventDeliveryFailure(err); permanent {
				d.deadLetter(event, dispatchReason, reason)
				return
			}
			d.retry(event, domain.EventDispatchReasonDeliveryError, reason)
			return
		}
		prepared = append(prepared, preparedRun)
	}
	if event.Ack != nil {
		if err := event.Ack(d.rootCtx()); err != nil {
			// Only a confirmed settlement may be followed by execution. Any
			// ack error leaves the stored outcome unknown: a stop request may
			// have canceled the event (possibly after the write failed), or
			// another dispatcher pass may own it now. Abort the prepared runs
			// and leave the event row alone. If the settlement did not land,
			// the row keeps this claim and becomes dispatchable again once the
			// claim expires; retrying here could republish a canceled event.
			if !errors.Is(err, events.ErrEventClaimLost) {
				slog.Warn("failed to mark scheduler topic event published", "event_id", event.EventID, "topic", event.Topic, "error", err)
			}
			d.abortPrepared(event, prepared, reservations, err)
			return
		}
	}
	for index, item := range prepared {
		var reservation *events.Reservation
		if index < len(reservations) {
			reservation = reservations[index]
		}
		runCtx, cancel := context.WithTimeout(d.rootCtx(), d.runTimeoutFor(item.Scheduler, 0))
		go func(item PreparedRun, reservation *events.Reservation) {
			defer cancel()
			defer reservation.Release()
			if _, err := d.deps.Execute(runCtx, item); err != nil {
				slog.Warn("scheduler event run failed", "scheduler_id", item.Scheduler.Summary.ID, "trigger_id", item.Run.TriggerID, "topic", event.Topic, "error", err)
			}
		}(item, reservation)
	}
}

// rollbackPrepared discards runs prepared earlier in a batch that cannot
// settle: their event was never acknowledged, so they never executed and must
// not keep stable ids that fence the retry. Abort is the fallback for callers
// that do not support rollback; it records the run instead of removing it.
func (d *EventDispatcher) rollbackPrepared(prepared []PreparedRun) {
	if len(prepared) == 0 {
		return
	}
	rollbackCtx := context.WithoutCancel(d.rootCtx())
	for _, item := range prepared {
		if d.deps.Rollback != nil {
			d.deps.Rollback(rollbackCtx, item)
			continue
		}
		if d.deps.Abort != nil {
			d.deps.Abort(rollbackCtx, item, "event batch rolled back before settlement")
		}
	}
}

// abortPrepared discards prepared runs whose event could not be confirmed
// settled: the runs were persisted by Prepare, but the event is canceled, owned
// by another worker, or its settlement failed, so none of them may execute.
func (d *EventDispatcher) abortPrepared(event domain.SchedulerTopicEvent, prepared []PreparedRun, reservations []*events.Reservation, cause error) {
	abortCtx := context.WithoutCancel(d.rootCtx())
	for _, item := range prepared {
		d.deps.Abort(abortCtx, item, cause.Error())
	}
	for _, reservation := range reservations {
		reservation.Release()
	}
	if event.Release != nil {
		event.Release()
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

func (d *EventDispatcher) retry(event domain.SchedulerTopicEvent, dispatchReason, reason string) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "scheduler topic event retry requested"
	}
	if event.Retry != nil {
		if err := event.Retry(d.rootCtx(), dispatchReason, reason); err != nil {
			slog.Warn("failed to retry scheduler topic event", "event_id", event.EventID, "topic", event.Topic, "dispatch_reason", dispatchReason, "reason", reason, "error", err)
		}
		return
	}
	if event.Release != nil {
		event.Release()
	}
}

// retryCapacity releases an event the dispatcher could not attempt because the
// scheduler had no capacity. It prefers the capacity callback so the release
// does not spend the delivery attempt budget, and falls back to a normal retry
// for in-process events that carry no persisted claim.
func (d *EventDispatcher) retryCapacity(event domain.SchedulerTopicEvent, dispatchReason, reason string) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "scheduler topic event retry requested"
	}
	if event.RetryCapacity != nil {
		if err := event.RetryCapacity(d.rootCtx(), dispatchReason, reason); err != nil {
			slog.Warn("failed to retry scheduler topic event without spending its attempt budget", "event_id", event.EventID, "topic", event.Topic, "dispatch_reason", dispatchReason, "reason", reason, "error", err)
		}
		return
	}
	d.retry(event, dispatchReason, reason)
}

// deadLetter ends delivery without another attempt. It is used for failures
// that cannot be fixed by retrying, so they do not consume the attempt budget.
func (d *EventDispatcher) deadLetter(event domain.SchedulerTopicEvent, dispatchReason, reason string) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "scheduler topic event delivery failed permanently"
	}
	if event.DeadLetter != nil {
		if err := event.DeadLetter(d.rootCtx(), dispatchReason, reason); err != nil {
			slog.Warn("failed to dead-letter scheduler topic event", "event_id", event.EventID, "topic", event.Topic, "dispatch_reason", dispatchReason, "reason", reason, "error", err)
		}
		return
	}
	// An in-process event has no persisted claim to dead-letter.
	if event.Release != nil {
		event.Release()
	}
}

// permanentEventDeliveryFailure reports whether another delivery attempt
// cannot succeed because the matched scheduler or trigger no longer exists, or
// because the payload document is not valid JSON, along with its closed
// dispatch reason code.
func permanentEventDeliveryFailure(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		return domain.EventDispatchReasonInvalidPayload, true
	}
	var classified domain.ClassifiedError
	if !errors.As(err, &classified) || !errors.Is(err, domain.ErrNotFound) {
		return "", false
	}
	if classified.Resource == "scheduler" || classified.Resource == "scheduler trigger" {
		return domain.EventDispatchReasonTargetUnavailable, true
	}
	return "", false
}

func (d *EventDispatcher) collectTargets(event domain.SchedulerTopicEvent) []EventTarget {
	if d.deps.Targets == nil {
		return nil
	}
	return d.deps.Targets(event)
}

func (d *EventDispatcher) shouldRetryForBusy(targets []EventTarget) bool {
	if len(targets) == 0 || d.deps.IsBusy == nil {
		return false
	}
	return d.deps.IsBusy(targets)
}

func (d *EventDispatcher) reserveQueueSlots(event domain.SchedulerTopicEvent, count int) ([]*events.Reservation, bool) {
	if count <= 0 {
		return nil, true
	}
	if d.deps.ReserveSlots == nil {
		return events.NoopReservations(count), true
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
