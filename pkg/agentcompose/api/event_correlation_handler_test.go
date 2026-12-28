package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/pkg/eventstream"
	domain "github.com/chaitin/agent-compose/pkg/model"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

type stubCorrelationEventStore struct {
	gotCorrelationID string
	gotLimit         int
	items            []domain.ExecutionEvent
	truncated        bool
	err              error
}

func (s *stubCorrelationEventStore) ListCorrelationEvents(_ context.Context, correlationID string, limit int) ([]domain.ExecutionEvent, bool, error) {
	s.gotCorrelationID = correlationID
	s.gotLimit = limit
	if s.err != nil {
		return nil, false, s.err
	}
	return s.items, s.truncated, nil
}

func TestSchedulerRunToProtoExecutionTraceFields(t *testing.T) {
	scheduler := domain.ProjectSchedulerRecord{
		ProjectID:   "proj-1",
		AgentName:   "worker",
		SchedulerID: "sched-1",
	}
	tests := []struct {
		name             string
		run              domain.SchedulerRunSummary
		wantCorrelation  string
		wantEventID      string
		wantTopic        string
		wantPublisherRun string
		wantPublisherTyp string
	}{
		{
			name: "persistent event trigger projects trigger_topic from trigger_source",
			run: domain.SchedulerRunSummary{
				ID:                    "srun-1",
				SchedulerID:           "sched-1",
				TriggerID:             "trig-1",
				TriggerKind:           domain.SchedulerTriggerKindEvent,
				TriggerSource:         "runtime.task.done",
				CorrelationID:         "corr-1",
				TriggerEventID:        "evt-1",
				TriggerPublisherRunID: "srun-parent",
				TriggerPublisherType:  domain.TopicEventSourceScheduler,
				Status:                domain.SchedulerRunStatusSucceeded,
			},
			wantCorrelation:  "corr-1",
			wantEventID:      "evt-1",
			wantTopic:        "runtime.task.done",
			wantPublisherRun: "srun-parent",
			wantPublisherTyp: domain.TopicEventSourceScheduler,
		},
		{
			name: "in-memory agent-compose system event with empty trigger_event_id keeps trigger_topic empty",
			run: domain.SchedulerRunSummary{
				ID:            "srun-2",
				SchedulerID:   "sched-1",
				TriggerID:     "trig-sys",
				TriggerKind:   domain.SchedulerTriggerKindEvent,
				TriggerSource: "agent-compose.agent.completed",
				CorrelationID: "corr-sys",
				Status:        domain.SchedulerRunStatusSucceeded,
			},
			wantCorrelation: "corr-sys",
			wantTopic:       "",
		},
		{
			name: "manual trigger keeps trigger_topic and trigger_event_id empty",
			run: domain.SchedulerRunSummary{
				ID:            "srun-3",
				SchedulerID:   "sched-1",
				TriggerID:     "trig-cron",
				TriggerKind:   domain.SchedulerTriggerKindCron,
				TriggerSource: "manual",
				CorrelationID: "corr-manual",
				Status:        domain.SchedulerRunStatusRunning,
			},
			wantCorrelation: "corr-manual",
			wantTopic:       "",
		},
		{
			name: "historical pre-v29 run leaves all trace fields empty",
			run: domain.SchedulerRunSummary{
				ID:          "srun-legacy",
				SchedulerID: "sched-1",
				Status:      domain.SchedulerRunStatusSucceeded,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := schedulerRunToProto(tt.run, scheduler)
			if got.GetCorrelationId() != tt.wantCorrelation {
				t.Errorf("CorrelationId = %q, want %q", got.GetCorrelationId(), tt.wantCorrelation)
			}
			if got.GetTriggerEventId() != tt.wantEventID {
				t.Errorf("TriggerEventId = %q, want %q", got.GetTriggerEventId(), tt.wantEventID)
			}
			if got.GetTriggerTopic() != tt.wantTopic {
				t.Errorf("TriggerTopic = %q, want %q", got.GetTriggerTopic(), tt.wantTopic)
			}
			if got.GetTriggerPublisherRunId() != tt.wantPublisherRun {
				t.Errorf("TriggerPublisherRunId = %q, want %q", got.GetTriggerPublisherRunId(), tt.wantPublisherRun)
			}
			if got.GetTriggerPublisherType() != tt.wantPublisherTyp {
				t.Errorf("TriggerPublisherType = %q, want %q", got.GetTriggerPublisherType(), tt.wantPublisherTyp)
			}
		})
	}
}

func TestProjectRunSummaryAndDetailToProtoCorrelationID(t *testing.T) {
	record := domain.ProjectRunRecord{
		RunID:          "run-1",
		ProjectID:      "proj-1",
		SchedulerRunID: "srun-1",
		CorrelationID:  "corr-run-1",
		Status:         domain.ProjectRunStatusSucceeded,
	}
	summary := ProjectRunSummaryToProto(record)
	if summary.GetCorrelationId() != "corr-run-1" || summary.GetSchedulerRunId() != "srun-1" {
		t.Fatalf("summary = %+v", summary)
	}
	detail := ProjectRunDetailToProto(record)
	if detail.GetSummary().GetCorrelationId() != "corr-run-1" {
		t.Fatalf("detail.Summary.CorrelationId = %q, want corr-run-1", detail.GetSummary().GetCorrelationId())
	}
	if legacy := ProjectRunSummaryToProto(domain.ProjectRunRecord{RunID: "run-legacy"}); legacy.GetCorrelationId() != "" {
		t.Fatalf("legacy CorrelationId = %q, want empty", legacy.GetCorrelationId())
	}
}

func TestListCorrelationEventsWorksWhenEventStreamDisabled(t *testing.T) {
	occurredAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	store := &stubCorrelationEventStore{
		items: []domain.ExecutionEvent{
			{
				EventID:            "evt-1",
				CorrelationID:      "corr-1",
				ParentEventID:      "evt-0",
				PublisherType:      domain.TopicEventSourceScheduler,
				PublisherProjectID: "proj-1",
				PublisherRunID:     "srun-1",
				Topic:              "runtime.job.done",
				OccurredAt:         occurredAt,
				DispatchStatus:     domain.TopicEventDispatchDeadLetter,
				DispatchReason:     domain.EventDispatchReasonMaxHopDepthExceeded,
			},
			{
				EventID:        "evt-2",
				CorrelationID:  "corr-1",
				PublisherType:  domain.TopicEventSourceWebhook,
				Topic:          "webhook.github.push",
				OccurredAt:     occurredAt.Add(time.Second),
				DispatchStatus: domain.TopicEventDispatchNoSubscriber,
				// Empty stored reason tests pre-v29 fallback at the API boundary.
				DispatchReason: "",
			},
		},
		truncated: true,
	}

	// Disabled broker (EVENT_STREAM_ENABLED=false) must still serve ListCorrelationEvents.
	disabledBroker := eventstream.NewBroker(eventstream.Config{Enabled: false})
	client, closeServer := newEventStreamTestClient(t, NewEventStreamHandler(disabledBroker).WithCorrelationEventStore(store))
	defer closeServer()

	resp, err := client.ListCorrelationEvents(context.Background(), connect.NewRequest(&agentcomposev2.ListCorrelationEventsRequest{
		CorrelationId: "  corr-1  ",
	}))
	if err != nil {
		t.Fatalf("ListCorrelationEvents: %v", err)
	}
	if store.gotCorrelationID != "corr-1" || store.gotLimit != domain.MaxEventScopeEvents {
		t.Fatalf("store called with (%q, %d), want (%q, %d)", store.gotCorrelationID, store.gotLimit, "corr-1", domain.MaxEventScopeEvents)
	}
	if !resp.Msg.GetTruncated() || len(resp.Msg.GetEvents()) != 2 {
		t.Fatalf("response = %+v", resp.Msg)
	}
	first := resp.Msg.GetEvents()[0]
	if first.GetEventId() != "evt-1" || first.GetCorrelationId() != "corr-1" || first.GetParentEventId() != "evt-0" ||
		first.GetPublisherType() != "scheduler" || first.GetPublisherProjectId() != "proj-1" || first.GetPublisherRunId() != "srun-1" ||
		first.GetTopic() != "runtime.job.done" || !first.GetOccurredAt().AsTime().Equal(occurredAt) ||
		first.GetDispatchStatus() != agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_DEAD_LETTER ||
		first.GetDispatchReason() != agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_MAX_HOP_DEPTH_EXCEEDED {
		t.Fatalf("first event = %+v", first)
	}
	second := resp.Msg.GetEvents()[1]
	if second.GetDispatchStatus() != agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_NO_SUBSCRIBER ||
		second.GetDispatchReason() != agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_NO_SUBSCRIBER {
		t.Fatalf("second event = %+v", second)
	}
}

func TestListCorrelationEventsValidationAndErrors(t *testing.T) {
	store := &stubCorrelationEventStore{}
	// Nil broker also allowed for ListCorrelationEvents.
	client, closeServer := newEventStreamTestClient(t, NewEventStreamHandler(nil).WithCorrelationEventStore(store))
	defer closeServer()

	tests := []struct {
		name     string
		req      *agentcomposev2.ListCorrelationEventsRequest
		storeErr error
		wantCode connect.Code
		wantLim  int
	}{
		{
			name:     "empty correlation_id rejected",
			req:      &agentcomposev2.ListCorrelationEventsRequest{CorrelationId: "   "},
			wantCode: connect.CodeInvalidArgument,
		},
		{
			name:     "limit above 1000 rejected",
			req:      &agentcomposev2.ListCorrelationEventsRequest{CorrelationId: "corr-1", Limit: 1001},
			wantCode: connect.CodeInvalidArgument,
		},
		{
			name:    "limit 1000 accepted",
			req:     &agentcomposev2.ListCorrelationEventsRequest{CorrelationId: "corr-1", Limit: 1000},
			wantLim: 1000,
		},
		{
			name:    "explicit positive limit passed through",
			req:     &agentcomposev2.ListCorrelationEventsRequest{CorrelationId: "corr-1", Limit: 25},
			wantLim: 25,
		},
		{
			name:     "store error mapped",
			req:      &agentcomposev2.ListCorrelationEventsRequest{CorrelationId: "corr-err"},
			storeErr: errors.New("db unavailable"),
			wantCode: connect.CodeInternal,
			wantLim:  1000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store.err = tt.storeErr
			store.gotLimit = 0
			resp, err := client.ListCorrelationEvents(context.Background(), connect.NewRequest(tt.req))
			if tt.wantCode != 0 {
				if err == nil {
					t.Fatalf("expected error code %s, got nil", tt.wantCode)
				}
				if got := connect.CodeOf(err); got != tt.wantCode {
					t.Fatalf("code = %s, want %s (err=%v)", got, tt.wantCode, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if store.gotLimit != tt.wantLim {
				t.Fatalf("store limit = %d, want %d", store.gotLimit, tt.wantLim)
			}
			if len(resp.Msg.GetEvents()) != 0 || resp.Msg.GetTruncated() {
				t.Fatalf("response = %+v, want empty non-truncated", resp.Msg)
			}
		})
	}

	// Unconfigured store fails with CodeInternal.
	unwiredClient, closeUnwired := newEventStreamTestClient(t, NewEventStreamHandler(nil))
	defer closeUnwired()
	if _, err := unwiredClient.ListCorrelationEvents(context.Background(), connect.NewRequest(&agentcomposev2.ListCorrelationEventsRequest{CorrelationId: "corr-1"})); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("unwired store code = %s, want Internal (err=%v)", connect.CodeOf(err), err)
	}
}

func TestExecutionEventDispatchEnumsCoverAllKnownValues(t *testing.T) {
	statuses := map[string]agentcomposev2.ExecutionEventDispatchStatus{
		domain.TopicEventDispatchPending:        agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_PENDING,
		domain.TopicEventDispatchPublishing:     agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_PUBLISHING_TO_BUS,
		domain.TopicEventDispatchRetrying:       agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_RETRYING,
		domain.TopicEventDispatchPublishedToBus: agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_PUBLISHED_TO_BUS,
		domain.TopicEventDispatchNoSubscriber:   agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_NO_SUBSCRIBER,
		domain.TopicEventDispatchDeadLetter:     agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_DEAD_LETTER,
		domain.TopicEventDispatchCanceled:       agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_CANCELED,
		"":                                      agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_UNSPECIFIED,
		"   ":                                   agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_UNSPECIFIED,
		"unknown":                               agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_UNSPECIFIED,
	}
	for raw, want := range statuses {
		if got := executionEventDispatchStatusToProto(raw); got != want {
			t.Errorf("status(%q) = %v, want %v", raw, got, want)
		}
	}

	reasons := map[string]agentcomposev2.ExecutionEventDispatchReason{
		domain.EventDispatchReasonNoSubscriber:        agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_NO_SUBSCRIBER,
		domain.EventDispatchReasonInvalidPayload:      agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_INVALID_PAYLOAD,
		domain.EventDispatchReasonTargetUnavailable:   agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_TARGET_UNAVAILABLE,
		domain.EventDispatchReasonAttemptsExhausted:   agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_ATTEMPTS_EXHAUSTED,
		domain.EventDispatchReasonMaxHopDepthExceeded: agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_MAX_HOP_DEPTH_EXCEEDED,
		domain.EventDispatchReasonCanceledByCaller:    agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_CANCELED_BY_CALLER,
		domain.EventDispatchReasonSchedulerBusy:       agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_SCHEDULER_BUSY,
		domain.EventDispatchReasonQueueFull:           agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_QUEUE_FULL,
		domain.EventDispatchReasonDeliveryError:       agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_DELIVERY_ERROR,
		"":                                            agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_UNSPECIFIED,
		"raw internal error text":                     agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_UNSPECIFIED,
	}
	for raw, want := range reasons {
		if got := executionEventDispatchReasonToProto(raw); got != want {
			t.Errorf("reason(%q) = %v, want %v", raw, got, want)
		}
	}
}
