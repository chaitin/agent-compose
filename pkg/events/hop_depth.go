package events

import (
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// DefaultEventMaxHopDepth is the default maximum vertical event-trigger hop
// depth before the dispatcher rejects further chaining as dead_letter.
const DefaultEventMaxHopDepth = 32

// EffectiveDispatchReason returns the display-safe closed dispatch reason for
// an event, falling back for pre-v27 rows whose stored dispatch_reason is
// empty without ever inspecting last_error or payload_json.
func EffectiveDispatchReason(status, storedReason string) string {
	if normalized := NormalizeDispatchReason(storedReason); normalized != "" {
		return normalized
	}
	switch NormalizeDispatchStatus(status) {
	case domain.TopicEventDispatchNoSubscriber:
		return domain.EventDispatchReasonNoSubscriber
	case domain.TopicEventDispatchCanceled:
		return domain.EventDispatchReasonCanceledByCaller
	default:
		return ""
	}
}
