package events

import (
	"strings"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestValidateCorrelationID(t *testing.T) {
	maxValid := strings.Repeat("a", 128)
	tooLong := strings.Repeat("a", 129)

	cases := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "empty", input: "", want: ""},
		{name: "whitespace only", input: "   \t ", want: ""},
		{name: "trimmed valid", input: "  task-123_a.b:c@d/e  ", want: "task-123_a.b:c@d/e"},
		{name: "max length 128", input: maxValid, want: maxValid},
		{name: "over max length", input: tooLong, wantErr: true},
		{name: "internal space", input: "task 123", wantErr: true},
		{name: "comma rejected", input: "a,b", wantErr: true},
		{name: "quote rejected", input: `task"1`, wantErr: true},
		{name: "newline rejected", input: "task\n1", wantErr: true},
		{name: "non-ascii rejected", input: "任务-1", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateCorrelationID(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ValidateCorrelationID(%q) = %q, nil; want error", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateCorrelationID(%q) error = %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("ValidateCorrelationID(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestDefaultEventMaxHopDepth(t *testing.T) {
	if DefaultEventMaxHopDepth != 32 {
		t.Fatalf("DefaultEventMaxHopDepth = %d, want 32", DefaultEventMaxHopDepth)
	}
}

func TestEffectiveDispatchReason(t *testing.T) {
	cases := []struct {
		name   string
		status string
		stored string
		want   string
	}{
		{name: "stored closed reason wins", status: domain.TopicEventDispatchDeadLetter, stored: domain.EventDispatchReasonMaxHopDepthExceeded, want: domain.EventDispatchReasonMaxHopDepthExceeded},
		{name: "stored normalized case", status: domain.TopicEventDispatchRetrying, stored: "  SCHEDULER_BUSY ", want: domain.EventDispatchReasonSchedulerBusy},
		{name: "legacy no_subscriber fallback", status: domain.TopicEventDispatchNoSubscriber, stored: "", want: domain.EventDispatchReasonNoSubscriber},
		{name: "legacy canceled fallback", status: domain.TopicEventDispatchCanceled, stored: "", want: domain.EventDispatchReasonCanceledByCaller},
		{name: "legacy dead_letter stays unspecified", status: domain.TopicEventDispatchDeadLetter, stored: "", want: ""},
		{name: "raw error text never leaks", status: domain.TopicEventDispatchDeadLetter, stored: "sql: connection refused /etc/secret", want: ""},
		{name: "raw error text falls back only for canceled", status: domain.TopicEventDispatchCanceled, stored: "user supplied stop text", want: domain.EventDispatchReasonCanceledByCaller},
		{name: "published has no reason", status: domain.TopicEventDispatchPublishedToBus, stored: "", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EffectiveDispatchReason(tc.status, tc.stored); got != tc.want {
				t.Fatalf("EffectiveDispatchReason(%q, %q) = %q, want %q", tc.status, tc.stored, got, tc.want)
			}
		})
	}
}

func TestNormalizeTopicEventRecordTraceFields(t *testing.T) {
	record, err := NormalizeTopicEventRecord(domain.TopicEventRecord{
		Topic:                "workflow.step",
		Source:               domain.TopicEventSourceScheduler,
		DispatchStatus:       domain.TopicEventDispatchDeadLetter,
		DispatchReason:       " MAX_HOP_DEPTH_EXCEEDED ",
		RuntimeParentEventID: "  evt_parent  ",
		HopDepth:             -5,
	}, true)
	if err != nil {
		t.Fatalf("NormalizeTopicEventRecord: %v", err)
	}
	if record.RuntimeParentEventID != "evt_parent" || record.DispatchReason != domain.EventDispatchReasonMaxHopDepthExceeded || record.HopDepth != 0 {
		t.Fatalf("normalized record = %+v", record)
	}
}
