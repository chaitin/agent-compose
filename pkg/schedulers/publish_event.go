package schedulers

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"

	"github.com/google/uuid"
)

type TriggerEventMetadata struct {
	EventID        string
	Sequence       int64
	CorrelationID  string
	PublisherRunID string
	PublisherType  string
	HopDepth       int
}

type PublishedTopicEvent struct {
	Record   domain.TopicEventRecord
	Envelope map[string]any
}

// PublishTopicEventRequest describes a scheduler.event.publish call.
type PublishTopicEventRequest struct {
	Topic         string
	PayloadJSON   string
	CorrelationID string
	Trigger       TriggerEventMetadata
	SchedulerID   string
	RunID         string
	// ProjectID is the publishing scheduler's Project; delivery scope is
	// decided against it.
	ProjectID string
}

func NewPublishedTopicEvent(req PublishTopicEventRequest) (PublishedTopicEvent, error) {
	topic := strings.TrimSpace(req.Topic)
	payloadJSON := req.PayloadJSON
	trigger := req.Trigger
	schedulerID := req.SchedulerID
	runID := req.RunID
	if err := ValidatePublishTopic(topic); err != nil {
		return PublishedTopicEvent{}, err
	}
	payloadJSON, err := domain.NormalizeJSONDocument(payloadJSON)
	if err != nil {
		return PublishedTopicEvent{}, err
	}
	payload, err := ParseJSONObject(payloadJSON)
	if err != nil {
		return PublishedTopicEvent{}, fmt.Errorf("scheduler.event.publish payload must be an object")
	}
	eventID := "evt_" + uuid.NewString()
	correlationID := strings.TrimSpace(req.CorrelationID)
	if correlationID == "" {
		correlationID = strings.TrimSpace(trigger.CorrelationID)
	}
	if correlationID == "" {
		correlationID = eventID
	}
	runtimeParentEventID := strings.TrimSpace(trigger.EventID)
	parentEventID := runtimeParentEventID
	if parentEventID == "" {
		parentEventID = StringFromMap(payload, "parentEventId")
	}
	hopDepth := 0
	if runtimeParentEventID != "" {
		hopDepth = max(trigger.HopDepth, 0) + 1
	}
	provider := StringFromMap(payload, "provider")
	envelope := map[string]any{
		"eventId":       eventID,
		"sequence":      int64(0),
		"source":        domain.TopicEventSourceScheduler,
		"provider":      provider,
		"topic":         topic,
		"correlationId": correlationID,
		"body":          payload,
	}
	if parentEventID != "" {
		envelope["parentEventId"] = parentEventID
	}
	envelopeJSON, err := domain.MarshalJSONCompact(envelope)
	if err != nil {
		return PublishedTopicEvent{}, err
	}
	return PublishedTopicEvent{
		Record: domain.TopicEventRecord{
			ID:                   eventID,
			Topic:                topic,
			Source:               domain.TopicEventSourceScheduler,
			Provider:             provider,
			CorrelationID:        correlationID,
			PayloadHash:          events.PayloadSHA256(envelopeJSON),
			PayloadJSON:          envelopeJSON,
			DispatchStatus:       domain.TopicEventDispatchPending,
			ParentEventID:        parentEventID,
			RuntimeParentEventID: runtimeParentEventID,
			HopDepth:             hopDepth,
			PublisherType:        domain.TopicEventSourceScheduler,
			PublisherID:          strings.TrimSpace(schedulerID),
			PublisherRunID:       strings.TrimSpace(runID),
			PublisherProjectID:   strings.TrimSpace(req.ProjectID),
		},
		Envelope: envelope,
	}, nil
}

func UpdatePublishedTopicEventSequence(event PublishedTopicEvent, sequence int64) (domain.TopicEventRecord, error) {
	event.Record.Sequence = sequence
	if event.Envelope == nil {
		return event.Record, nil
	}
	event.Envelope["sequence"] = sequence
	envelopeJSON, err := domain.MarshalJSONCompact(event.Envelope)
	if err != nil {
		return domain.TopicEventRecord{}, err
	}
	event.Record.PayloadJSON = envelopeJSON
	event.Record.PayloadHash = events.PayloadSHA256(envelopeJSON)
	return event.Record, nil
}

func normalizeTriggerEventMetadata(meta TriggerEventMetadata) TriggerEventMetadata {
	meta.EventID = strings.TrimSpace(meta.EventID)
	meta.CorrelationID = strings.TrimSpace(meta.CorrelationID)
	meta.PublisherRunID = strings.TrimSpace(meta.PublisherRunID)
	meta.PublisherType = strings.TrimSpace(meta.PublisherType)
	if meta.HopDepth < 0 {
		meta.HopDepth = 0
	}
	return meta
}

func ValidatePublishTopic(topic string) error {
	if err := events.ValidateTopicName(topic); err != nil {
		return err
	}
	if strings.HasPrefix(topic, "runtime.") || strings.HasPrefix(topic, "workflow.") || strings.HasPrefix(topic, "external.") {
		return nil
	}
	return fmt.Errorf("scheduler event topic must use runtime.*, workflow.*, or external.* prefix")
}

func ParseJSONObject(payloadJSON string) (map[string]any, error) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil || payload == nil {
		return nil, err
	}
	return payload, nil
}

func IsJSONObject(payloadJSON string) bool {
	payload, err := ParseJSONObject(payloadJSON)
	return err == nil && payload != nil
}

func StringFromMap(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	value, ok := values[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

func Int64FromMap(values map[string]any, key string) int64 {
	if values == nil {
		return 0
	}
	switch value := values[key].(type) {
	case float64:
		return int64(value)
	case int64:
		return value
	case json.Number:
		parsed, _ := value.Int64()
		return parsed
	default:
		return 0
	}
}
