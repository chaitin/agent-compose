package api

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

// CorrelationEventStore reads bounded, metadata-only persistent topic events
// sharing a correlation_id for EventService.ListCorrelationEvents.
type CorrelationEventStore interface {
	ListCorrelationEvents(ctx context.Context, correlationID string, limit int) ([]domain.ExecutionEvent, bool, error)
}

// WithCorrelationEventStore wires the store backing ListCorrelationEvents.
// ListCorrelationEvents is served whenever a store is configured, regardless of
// whether EVENT_STREAM_ENABLED enables WatchEvents.
func (h *EventStreamHandler) WithCorrelationEventStore(store CorrelationEventStore) *EventStreamHandler {
	if h != nil {
		h.correlationEvents = store
	}
	return h
}

func (h *EventStreamHandler) ListCorrelationEvents(
	ctx context.Context,
	req *connect.Request[agentcomposev2.ListCorrelationEventsRequest],
) (*connect.Response[agentcomposev2.ListCorrelationEventsResponse], error) {
	if h == nil || h.correlationEvents == nil {
		return nil, ErrorForCode(connect.CodeInternal, ResourceGeneric, fmt.Errorf("correlation event store is required"))
	}
	correlationID := strings.TrimSpace(req.Msg.GetCorrelationId())
	if correlationID == "" {
		return nil, ErrorForCode(connect.CodeInvalidArgument, ResourceGeneric, fmt.Errorf("correlation_id is required"))
	}
	limit := req.Msg.GetLimit()
	if limit == 0 {
		limit = domain.MaxEventScopeEvents
	}
	if limit > domain.MaxEventScopeEvents {
		return nil, ErrorForCode(connect.CodeInvalidArgument, ResourceGeneric, fmt.Errorf("limit must be 0 or at most %d", domain.MaxEventScopeEvents))
	}
	items, truncated, err := h.correlationEvents.ListCorrelationEvents(ctx, correlationID, int(limit))
	if err != nil {
		return nil, ConnectErrorForDomain(err)
	}
	out := make([]*agentcomposev2.ExecutionEvent, 0, len(items))
	for _, item := range items {
		out = append(out, executionEventToProto(item))
	}
	return connect.NewResponse(&agentcomposev2.ListCorrelationEventsResponse{
		Events:    out,
		Truncated: truncated,
	}), nil
}

func executionEventToProto(item domain.ExecutionEvent) *agentcomposev2.ExecutionEvent {
	reason := events.EffectiveDispatchReason(item.DispatchStatus, item.DispatchReason)
	return &agentcomposev2.ExecutionEvent{
		EventId:            item.EventID,
		CorrelationId:      item.CorrelationID,
		ParentEventId:      item.ParentEventID,
		PublisherType:      item.PublisherType,
		PublisherProjectId: item.PublisherProjectID,
		PublisherRunId:     item.PublisherRunID,
		Topic:              item.Topic,
		OccurredAt:         FormatProjectTime(item.OccurredAt),
		DispatchStatus:     executionEventDispatchStatusToProto(item.DispatchStatus),
		DispatchReason:     executionEventDispatchReasonToProto(reason),
	}
}

func executionEventDispatchStatusToProto(status string) agentcomposev2.ExecutionEventDispatchStatus {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case domain.TopicEventDispatchPending:
		return agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_PENDING
	case domain.TopicEventDispatchPublishing:
		return agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_PUBLISHING_TO_BUS
	case domain.TopicEventDispatchRetrying:
		return agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_RETRYING
	case domain.TopicEventDispatchPublishedToBus:
		return agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_PUBLISHED_TO_BUS
	case domain.TopicEventDispatchNoSubscriber:
		return agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_NO_SUBSCRIBER
	case domain.TopicEventDispatchDeadLetter:
		return agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_DEAD_LETTER
	case domain.TopicEventDispatchCanceled:
		return agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_CANCELED
	default:
		return agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_UNSPECIFIED
	}
}

func executionEventDispatchReasonToProto(reason string) agentcomposev2.ExecutionEventDispatchReason {
	switch events.NormalizeDispatchReason(reason) {
	case domain.EventDispatchReasonNoSubscriber:
		return agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_NO_SUBSCRIBER
	case domain.EventDispatchReasonInvalidPayload:
		return agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_INVALID_PAYLOAD
	case domain.EventDispatchReasonTargetUnavailable:
		return agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_TARGET_UNAVAILABLE
	case domain.EventDispatchReasonAttemptsExhausted:
		return agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_ATTEMPTS_EXHAUSTED
	case domain.EventDispatchReasonMaxHopDepthExceeded:
		return agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_MAX_HOP_DEPTH_EXCEEDED
	case domain.EventDispatchReasonCanceledByCaller:
		return agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_CANCELED_BY_CALLER
	case domain.EventDispatchReasonSchedulerBusy:
		return agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_SCHEDULER_BUSY
	case domain.EventDispatchReasonQueueFull:
		return agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_QUEUE_FULL
	case domain.EventDispatchReasonDeliveryError:
		return agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_DELIVERY_ERROR
	default:
		return agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_UNSPECIFIED
	}
}
