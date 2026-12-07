package webhooks

import domain "github.com/chaitin/agent-compose/pkg/model"

// Cancel statuses reported by the stop endpoint. They tell a caller what to do
// after the request: canceled needs no repeat, cancel_pending needs another
// request once the delivering claim expires, and dispatch_finalized means the
// event was already handed to the scheduler bus or ended, so no dispatch is
// left to withdraw.
const (
	stopCancelStatusCanceled  = "canceled"
	stopCancelStatusPending   = "cancel_pending"
	stopCancelStatusFinalized = "dispatch_finalized"
)

// stopEventCancelStatus summarizes the dispatch cancellation this request
// produced across the stopped event tree. dispatchStatus is the root event's
// dispatch status after the request.
func stopEventCancelStatus(cancellation domain.EventDispatchCancellation, dispatchStatus string) string {
	if cancellation.InFlight > 0 || cancellation.Stale > 0 {
		return stopCancelStatusPending
	}
	if cancellation.Canceled > 0 || dispatchStatus == domain.TopicEventDispatchCanceled {
		return stopCancelStatusCanceled
	}
	switch dispatchStatus {
	case domain.TopicEventDispatchPending, domain.TopicEventDispatchRetrying, domain.TopicEventDispatchPublishing:
		// Nothing was withdrawn and the event is not final either: a
		// concurrent dispatch pass took it between the read and the cancel.
		return stopCancelStatusPending
	default:
		return stopCancelStatusFinalized
	}
}
