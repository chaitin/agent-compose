package webhooks

import (
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestStopEventCancelStatus(t *testing.T) {
	tests := []struct {
		name             string
		cancellation     domain.EventDispatchCancellation
		dispatchStatus   string
		wantCancelStatus string
	}{
		{
			name:             "in flight claim keeps the caller retrying",
			cancellation:     domain.EventDispatchCancellation{InFlight: 2},
			dispatchStatus:   domain.TopicEventDispatchPublishing,
			wantCancelStatus: stopCancelStatusPending,
		},
		{
			name:             "claim reclaimed concurrently keeps the caller retrying",
			cancellation:     domain.EventDispatchCancellation{Stale: 1},
			dispatchStatus:   domain.TopicEventDispatchPublishing,
			wantCancelStatus: stopCancelStatusPending,
		},
		{
			// A descendant still in flight outranks a root that was withdrawn:
			// the caller must repeat the request for the descendant's run.
			name:             "pending descendant outranks a canceled root",
			cancellation:     domain.EventDispatchCancellation{Canceled: 1, InFlight: 1},
			dispatchStatus:   domain.TopicEventDispatchCanceled,
			wantCancelStatus: stopCancelStatusPending,
		},
		{
			name:             "withdrawn events are canceled",
			cancellation:     domain.EventDispatchCancellation{Canceled: 2},
			dispatchStatus:   domain.TopicEventDispatchPublishing,
			wantCancelStatus: stopCancelStatusCanceled,
		},
		{
			name:             "root canceled by an earlier request stays canceled",
			dispatchStatus:   domain.TopicEventDispatchCanceled,
			wantCancelStatus: stopCancelStatusCanceled,
		},
		{
			name:             "event claimed after the read is pending",
			dispatchStatus:   domain.TopicEventDispatchPublishing,
			wantCancelStatus: stopCancelStatusPending,
		},
		{
			name:             "retrying event that escaped the cancel is pending",
			dispatchStatus:   domain.TopicEventDispatchRetrying,
			wantCancelStatus: stopCancelStatusPending,
		},
		{
			name:             "published event has nothing left to withdraw",
			dispatchStatus:   domain.TopicEventDispatchPublishedToBus,
			wantCancelStatus: stopCancelStatusFinalized,
		},
		{
			name:             "no-subscriber event has nothing left to withdraw",
			dispatchStatus:   domain.TopicEventDispatchNoSubscriber,
			wantCancelStatus: stopCancelStatusFinalized,
		},
		{
			name:             "dead-lettered event has nothing left to withdraw",
			dispatchStatus:   domain.TopicEventDispatchDeadLetter,
			wantCancelStatus: stopCancelStatusFinalized,
		},
		{
			// The reload failed or answered a status this build does not know:
			// reporting dispatch_finalized would claim the queue is empty.
			name:             "unknown dispatch status is unknown",
			dispatchStatus:   "",
			wantCancelStatus: stopCancelStatusUnknown,
		},
		{
			name:             "unrecognized dispatch status is unknown",
			dispatchStatus:   "some_future_status",
			wantCancelStatus: stopCancelStatusUnknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stopEventCancelStatus(tt.cancellation, tt.dispatchStatus); got != tt.wantCancelStatus {
				t.Fatalf("stopEventCancelStatus(%+v, %q) = %q, want %q", tt.cancellation, tt.dispatchStatus, got, tt.wantCancelStatus)
			}
		})
	}
}
