package model

import (
	"fmt"
	"strings"
	"time"
)

const (
	TopicEventSourceWebhook   = "webhook"
	TopicEventSourceScheduler = "scheduler"
	TopicEventSourceSystem    = "system"

	// MaxEventScopeEvents caps the event-scope walk used by GetEventTrace and
	// ListRuns event_id filtering: the event, its parent_event_id descendants,
	// and events sharing its correlation id.
	MaxEventScopeEvents = 1000

	TopicEventDispatchPending        = "pending"
	TopicEventDispatchPublishing     = "publishing_to_bus"
	TopicEventDispatchPublishedToBus = "published_to_bus"
	TopicEventDispatchNoSubscriber   = "no_subscriber"
	TopicEventDispatchRetrying       = "retrying"
	TopicEventDispatchDeadLetter     = "dead_letter"
	TopicEventDispatchCanceled       = "canceled"

	// Closed, display-safe dispatch reason codes persisted on event.dispatch_reason.
	EventDispatchReasonNoSubscriber        = "no_subscriber"
	EventDispatchReasonInvalidPayload      = "invalid_payload"
	EventDispatchReasonTargetUnavailable   = "target_unavailable"
	EventDispatchReasonAttemptsExhausted   = "attempts_exhausted"
	EventDispatchReasonMaxHopDepthExceeded = "max_hop_depth_exceeded"
	EventDispatchReasonCanceledByCaller    = "canceled_by_caller"
	EventDispatchReasonSchedulerBusy       = "scheduler_busy"
	EventDispatchReasonQueueFull           = "queue_full"
	EventDispatchReasonDeliveryError       = "delivery_error"

	EventDeliveryStatusMatched      = "matched"
	EventDeliveryStatusRunStarted   = "run_started"
	EventDeliveryStatusRunSucceeded = "run_succeeded"
	EventDeliveryStatusRunFailed    = "run_failed"
	EventDeliveryStatusSkipped      = "skipped"
)

type TopicEventRecord struct {
	ID                   string `json:"event_id"`
	Sequence             int64  `json:"sequence"`
	Topic                string `json:"topic"`
	Source               string `json:"source"`
	Provider             string `json:"provider,omitempty"`
	Intent               string `json:"intent,omitempty"`
	CorrelationID        string `json:"correlation_id"`
	IdempotencyKey       string `json:"idempotency_key,omitempty"`
	DeliveryID           string `json:"delivery_id,omitempty"`
	PayloadHash          string `json:"payload_hash"`
	PayloadJSON          string `json:"payload_json"`
	DispatchStatus       string `json:"dispatch_status"`
	DispatchReason       string `json:"dispatch_reason,omitempty"`
	ParentEventID        string `json:"parent_event_id,omitempty"`
	RuntimeParentEventID string `json:"runtime_parent_event_id,omitempty"`
	HopDepth             int    `json:"hop_depth,omitempty"`
	PublisherType        string `json:"publisher_type,omitempty"`
	PublisherID          string `json:"publisher_id,omitempty"`
	PublisherRunID       string `json:"publisher_run_id,omitempty"`
	// PublisherProjectID is the Engine Project whose scheduler published the
	// event. It is empty for daemon-level publishers such as webhook ingress.
	PublisherProjectID string    `json:"publisher_project_id,omitempty"`
	ReplayOfEventID    string    `json:"replay_of_event_id,omitempty"`
	ClaimID            string    `json:"claim_id,omitempty"`
	ClaimUntil         time.Time `json:"claim_until,omitempty"`
	AttemptCount       int       `json:"attempt_count,omitempty"`
	NextAttemptAt      time.Time `json:"next_attempt_at,omitempty"`
	LastError          string    `json:"last_error,omitempty"`
	DeadLetterAt       time.Time `json:"dead_letter_at,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	DispatchedAt       time.Time `json:"dispatched_at,omitempty"`
}

// TopicEventIdempotencyConflictError reports a duplicate topic and idempotency
// key while carrying the event record that already owns them.
type TopicEventIdempotencyConflictError struct {
	Existing TopicEventRecord
}

func (e *TopicEventIdempotencyConflictError) Error() string {
	if e == nil || strings.TrimSpace(e.Existing.Topic) == "" {
		return "event idempotency conflict"
	}
	return fmt.Sprintf("event idempotency conflict for topic %q", e.Existing.Topic)
}

func (e *TopicEventIdempotencyConflictError) Unwrap() error {
	return ErrConflict
}

type TopicEventFilter struct {
	EventID        string
	Source         string
	Topic          string
	CorrelationID  string
	AfterSequence  int64
	Offset         int
	Limit          int
	SequenceAsc    bool
	DispatchStatus string
}

type EventSummary struct {
	ID                 string
	Sequence           int64
	Topic              string
	Source             string
	Provider           string
	Intent             string
	CorrelationID      string
	DeliveryID         string
	DispatchStatus     string
	DispatchReason     string
	ParentEventID      string
	PublisherType      string
	PublisherID        string
	PublisherRunID     string
	PublisherProjectID string
	CreatedAt          time.Time
	DispatchedAt       time.Time
}

// ExecutionEvent is the bounded, metadata-only event projection returned by
// ListCorrelationEvents. It omits PayloadJSON and LastError by design so raw
// payloads and internal errors never cross the execution-trace boundary.
type ExecutionEvent struct {
	EventID            string
	Sequence           int64
	CorrelationID      string
	ParentEventID      string
	PublisherType      string
	PublisherProjectID string
	PublisherRunID     string
	Topic              string
	OccurredAt         time.Time
	DispatchStatus     string
	DispatchReason     string
}

type EventTopicSummary struct {
	Topic         string
	EventCount    int
	LatestEventAt time.Time
}

type EventSchedulerSummary struct {
	ID        string
	ProjectID string
	AgentName string
	Name      string
}

type EventSchedulerRunSummary struct {
	ID          string
	Status      string
	StartedAt   time.Time
	CompletedAt time.Time
	DurationMs  int64
	Error       string
}

type EventSchedulerEventSummary struct {
	ID              string
	Type            string
	Level           string
	Message         string
	LinkedSandboxID string
	CreatedAt       time.Time
}

type EventRunTrace struct {
	Delivery  EventDelivery
	Scheduler *EventSchedulerSummary
	Run       *EventSchedulerRunSummary
	Events    []EventSchedulerEventSummary
}

type EventTrace struct {
	Event                EventSummary
	Runs                 []EventRunTrace
	SandboxLinks         []EventSandboxTraceItem
	DescendantsTruncated bool
}

type WebhookSource struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Enabled         bool      `json:"enabled"`
	Provider        string    `json:"provider"`
	TopicPrefix     string    `json:"topic_prefix"`
	TokenHash       string    `json:"token_hash,omitempty"`
	TokenHeader     string    `json:"token_header,omitempty"`
	SignatureType   string    `json:"signature_type,omitempty"`
	SignatureSecret string    `json:"signature_secret,omitempty"`
	BodyLimitBytes  int64     `json:"body_limit_bytes,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// EventDispatchCancellation reports how a stop request affected the events that
// had not been handed to the scheduler bus yet. Canceled counts the events that
// will never start a run: waiting events, and events whose delivery claim had
// expired and was withdrawn as stale. InFlight counts events already claimed
// for delivery whose claim still holds, so a worker is delivering them and a
// later request must stop the resulting run; a dispatch pass that reclaims an
// event concurrently also lands here, because its fresh claim is valid. Stale
// counts publishing events whose claim was expired but that the cancel could
// not take because a dispatch loop reclaimed them with a claim that was itself
// already expired; a repeated request finds them in flight or already final.
type EventDispatchCancellation struct {
	Canceled int
	InFlight int
	Stale    int
}

type EventDelivery struct {
	EventID     string    `json:"event_id"`
	SchedulerID string    `json:"scheduler_id"`
	TriggerID   string    `json:"trigger_id"`
	RunID       string    `json:"run_id,omitempty"`
	Status      string    `json:"status"`
	Error       string    `json:"error,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type EventSandboxLink struct {
	EventID          string    `json:"event_id"`
	SandboxID        string    `json:"sandbox_id"`
	Relation         string    `json:"relation"`
	SchedulerID      string    `json:"scheduler_id,omitempty"`
	RunID            string    `json:"run_id,omitempty"`
	TriggerID        string    `json:"trigger_id,omitempty"`
	SchedulerEventID string    `json:"scheduler_event_id,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}

type EventSandboxTraceItem struct {
	SandboxID        string    `json:"sandbox_id"`
	Relation         string    `json:"relation"`
	SchedulerID      string    `json:"scheduler_id,omitempty"`
	RunID            string    `json:"run_id,omitempty"`
	TriggerID        string    `json:"trigger_id,omitempty"`
	SchedulerEventID string    `json:"scheduler_event_id,omitempty"`
	EventID          string    `json:"event_id"`
	CreatedAt        time.Time `json:"created_at"`
}
