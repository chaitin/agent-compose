package events

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// legacySourceLoader is the retired spelling of the scheduler source; stored
// events written before the rename still carry it.
const legacySourceLoader = "loader"

var topicEventNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
var correlationIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:@/-]{1,128}$`)
var httpHeaderNamePattern = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// ValidateCorrelationID trims surrounding whitespace and validates a
// correlation identifier. An empty value returns "", nil so callers can apply
// their default fallback.
func ValidateCorrelationID(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	if len(value) > 128 {
		return "", fmt.Errorf("correlation id is too long")
	}
	if !correlationIDPattern.MatchString(value) {
		return "", fmt.Errorf("correlation id contains invalid characters")
	}
	return value, nil
}

func ValidateTopicName(topic string) error {
	topic = strings.TrimSpace(topic)
	if topic == "" {
		return fmt.Errorf("topic is required")
	}
	if len(topic) > 128 {
		return fmt.Errorf("topic is too long")
	}
	if !topicEventNamePattern.MatchString(topic) {
		return fmt.Errorf("topic contains invalid characters")
	}
	return nil
}

func NormalizeHTTPHeaderName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	if !httpHeaderNamePattern.MatchString(name) {
		return "", fmt.Errorf("header name contains invalid characters")
	}
	return name, nil
}

func NormalizeSource(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case domain.TopicEventSourceWebhook:
		return domain.TopicEventSourceWebhook
	case domain.TopicEventSourceScheduler, legacySourceLoader:
		return domain.TopicEventSourceScheduler
	case domain.TopicEventSourceSystem:
		return domain.TopicEventSourceSystem
	default:
		return ""
	}
}

// SourceFilterValues returns every persisted source value that is
// equivalent to source. Loader was renamed to scheduler, but upgraded databases
// intentionally retain loader-era event rows, so scheduler filters must match
// both stored values.
func SourceFilterValues(source string) []string {
	normalized := NormalizeSource(source)
	switch normalized {
	case "":
		return nil
	case domain.TopicEventSourceScheduler:
		return []string{domain.TopicEventSourceScheduler, legacySourceLoader}
	default:
		return []string{normalized}
	}
}

func NormalizeDispatchStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", domain.TopicEventDispatchPending:
		return domain.TopicEventDispatchPending
	case domain.TopicEventDispatchPublishing:
		return domain.TopicEventDispatchPublishing
	case domain.TopicEventDispatchPublishedToBus:
		return domain.TopicEventDispatchPublishedToBus
	case domain.TopicEventDispatchNoSubscriber:
		return domain.TopicEventDispatchNoSubscriber
	case domain.TopicEventDispatchRetrying:
		return domain.TopicEventDispatchRetrying
	case domain.TopicEventDispatchDeadLetter:
		return domain.TopicEventDispatchDeadLetter
	case domain.TopicEventDispatchCanceled:
		return domain.TopicEventDispatchCanceled
	default:
		return ""
	}
}

// NormalizeDispatchReason maps a dispatch reason to a known closed reason code,
// returning empty for empty or unrecognized inputs so arbitrary error text is
// never stored or surfaced as a display reason.
func NormalizeDispatchReason(reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case domain.EventDispatchReasonNoSubscriber:
		return domain.EventDispatchReasonNoSubscriber
	case domain.EventDispatchReasonInvalidPayload:
		return domain.EventDispatchReasonInvalidPayload
	case domain.EventDispatchReasonTargetUnavailable:
		return domain.EventDispatchReasonTargetUnavailable
	case domain.EventDispatchReasonAttemptsExhausted:
		return domain.EventDispatchReasonAttemptsExhausted
	case domain.EventDispatchReasonMaxHopDepthExceeded:
		return domain.EventDispatchReasonMaxHopDepthExceeded
	case domain.EventDispatchReasonCanceledByCaller:
		return domain.EventDispatchReasonCanceledByCaller
	case domain.EventDispatchReasonSchedulerBusy:
		return domain.EventDispatchReasonSchedulerBusy
	case domain.EventDispatchReasonQueueFull:
		return domain.EventDispatchReasonQueueFull
	case domain.EventDispatchReasonDeliveryError:
		return domain.EventDispatchReasonDeliveryError
	default:
		return ""
	}
}

// EffectiveDispatchReason returns the display-safe closed dispatch reason for
// an event, falling back for pre-v29 rows whose stored dispatch_reason is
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

func NormalizeDeliveryStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case domain.EventDeliveryStatusMatched:
		return domain.EventDeliveryStatusMatched
	case domain.EventDeliveryStatusRunStarted:
		return domain.EventDeliveryStatusRunStarted
	case domain.EventDeliveryStatusRunSucceeded:
		return domain.EventDeliveryStatusRunSucceeded
	case domain.EventDeliveryStatusRunFailed:
		return domain.EventDeliveryStatusRunFailed
	case domain.EventDeliveryStatusSkipped:
		return domain.EventDeliveryStatusSkipped
	default:
		return ""
	}
}

func PayloadSHA256(payloadJSON string) string {
	sum := sha256.Sum256([]byte(payloadJSON))
	return "sha256:" + hex.EncodeToString(sum[:])
}
