package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// DefaultEventMaxHopDepth is the default maximum vertical event-trigger hop
// depth before the dispatcher rejects further chaining as dead_letter.
const DefaultEventMaxHopDepth = 32

// ReleaseEventClaimRequest describes how to release a previously claimed
// topic event: the outcome status and an optional error message. A retryable
// outcome leaves the next attempt to the store, which derives the delay from
// the persisted attempt count.
type ReleaseEventClaimRequest struct {
	EventID        string
	ClaimID        string
	Status         string
	DispatchReason string
	LastError      string
	// Capacity marks a release the dispatcher could not attempt because the bus
	// or the scheduler had no capacity. Such a release schedules another
	// delivery without spending the attempt budget.
	Capacity bool
}

type Store interface {
	ListDispatchableEvents(context.Context, time.Time, int) ([]domain.TopicEventRecord, error)
	// ClaimEvent claims a dispatchable event. An event whose attempt budget is
	// spent is refused and moved to dead_letter instead of being offered again.
	ClaimEvent(context.Context, string, string, time.Time, time.Time) (bool, error)
	// ReleaseEventClaim records the claim outcome. A retrying release dead-letters
	// the event once the attempt budget is spent.
	ReleaseEventClaim(context.Context, ReleaseEventClaimRequest) error
	MarkEventPublished(context.Context, string, string, time.Time) error
	MarkEventNoSubscriber(context.Context, string, string, time.Time) error
}

type Bus interface {
	Publish(domain.SchedulerTopicEvent) bool
}

type Dispatcher struct {
	rootCtx     context.Context
	configDB    Store
	bus         Bus
	interval    time.Duration
	maxHopDepth int
	once        sync.Once
	mu          sync.Mutex
	inFlight    map[string]struct{}
}

func NewDispatcher(rootCtx context.Context, configDB Store, bus Bus) *Dispatcher {
	if rootCtx == nil {
		rootCtx = context.Background()
	}
	return &Dispatcher{
		rootCtx:     rootCtx,
		configDB:    configDB,
		bus:         bus,
		interval:    500 * time.Millisecond,
		maxHopDepth: DefaultEventMaxHopDepth,
		inFlight:    map[string]struct{}{},
	}
}

func (d *Dispatcher) Start() {
	if d == nil {
		return
	}
	d.once.Do(func() {
		go d.loop()
	})
}

func (d *Dispatcher) loop() {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-d.rootCtx.Done():
			return
		case <-timer.C:
			d.DispatchOnce(d.rootCtx, 100)
			timer.Reset(d.interval)
		}
	}
}

func (d *Dispatcher) DispatchOnce(ctx context.Context, limit int) {
	if d == nil || d.configDB == nil || d.bus == nil {
		return
	}
	items, err := d.configDB.ListDispatchableEvents(ctx, time.Now().UTC(), limit)
	if err != nil {
		slog.Warn("failed to list pending topic events", "error", err)
		return
	}
	for _, item := range items {
		if d.isInFlight(item.ID) {
			continue
		}
		// Each claim gets its own clock: a batch can take long enough that a
		// shared now would write claim_until in the past for the last items,
		// making a live dispatcher manufacture expired claims.
		claimNow := time.Now().UTC()
		claimID := "claim_" + uuid.NewString()
		claimed, err := d.configDB.ClaimEvent(ctx, item.ID, claimID, claimNow, claimNow.Add(30*time.Second))
		if err != nil {
			slog.Warn("failed to claim event", "event_id", item.ID, "error", err)
			continue
		}
		if !claimed {
			continue
		}
		if !d.publishOne(ctx, item, claimID) {
			return
		}
	}
}

func (d *Dispatcher) publishOne(ctx context.Context, item domain.TopicEventRecord, claimID string) bool {
	if d.maxHopDepth > 0 && item.HopDepth > d.maxHopDepth {
		slog.Warn("dead-lettering topic event exceeding max hop depth", "event_id", item.ID, "topic", item.Topic, "hop_depth", item.HopDepth, "max_hop_depth", d.maxHopDepth)
		return d.releaseBeforePublish(ctx, ReleaseEventClaimRequest{
			EventID:        item.ID,
			ClaimID:        claimID,
			Status:         domain.TopicEventDispatchDeadLetter,
			DispatchReason: domain.EventDispatchReasonMaxHopDepthExceeded,
			LastError:      fmt.Sprintf("event hop depth %d exceeds maximum %d", item.HopDepth, d.maxHopDepth),
		})
	}
	payload := map[string]any{}
	if err := json.Unmarshal([]byte(item.PayloadJSON), &payload); err != nil {
		slog.Warn("failed to decode topic event payload", "event_id", item.ID, "topic", item.Topic, "error", err)
		return d.releaseBeforePublish(ctx, ReleaseEventClaimRequest{
			EventID:        item.ID,
			ClaimID:        claimID,
			Status:         domain.TopicEventDispatchDeadLetter,
			DispatchReason: domain.EventDispatchReasonInvalidPayload,
			LastError:      err.Error(),
		})
	}
	d.setInFlight(item.ID)
	if ok := d.bus.Publish(domain.SchedulerTopicEvent{
		EventID:       item.ID,
		Sequence:      item.Sequence,
		Topic:         item.Topic,
		Source:        item.Source,
		Provider:      item.Provider,
		CorrelationID: item.CorrelationID,
		// Carry the persisted publisher Project and provenance so delivery scope
		// and execution tracing hold across restarts and retries.
		PublisherProjectID: item.PublisherProjectID,
		PublisherRunID:     item.PublisherRunID,
		PublisherType:      item.PublisherType,
		HopDepth:           item.HopDepth,
		Payload:            payload,
		CreatedAt:          item.CreatedAt,
		Ack: func(ctx context.Context) error {
			defer d.clearInFlight(item.ID)
			return d.configDB.MarkEventPublished(ctx, item.ID, claimID, time.Now().UTC())
		},
		NoSubscriberAck: func(ctx context.Context) error {
			defer d.clearInFlight(item.ID)
			return d.configDB.MarkEventNoSubscriber(ctx, item.ID, claimID, time.Now().UTC())
		},
		Retry: func(ctx context.Context, dispatchReason, lastError string) error {
			defer d.clearInFlight(item.ID)
			return d.configDB.ReleaseEventClaim(ctx, ReleaseEventClaimRequest{
				EventID:        item.ID,
				ClaimID:        claimID,
				Status:         domain.TopicEventDispatchRetrying,
				DispatchReason: dispatchReason,
				LastError:      lastError,
			})
		},
		RetryCapacity: func(ctx context.Context, dispatchReason, lastError string) error {
			defer d.clearInFlight(item.ID)
			return d.configDB.ReleaseEventClaim(ctx, ReleaseEventClaimRequest{
				EventID:        item.ID,
				ClaimID:        claimID,
				Status:         domain.TopicEventDispatchRetrying,
				DispatchReason: dispatchReason,
				LastError:      lastError,
				Capacity:       true,
			})
		},
		DeadLetter: func(ctx context.Context, dispatchReason, lastError string) error {
			defer d.clearInFlight(item.ID)
			return d.configDB.ReleaseEventClaim(ctx, ReleaseEventClaimRequest{
				EventID:        item.ID,
				ClaimID:        claimID,
				Status:         domain.TopicEventDispatchDeadLetter,
				DispatchReason: dispatchReason,
				LastError:      lastError,
			})
		},
		Release: func() {
			d.clearInFlight(item.ID)
		},
	}); !ok {
		d.clearInFlight(item.ID)
		return d.releaseBeforePublish(ctx, ReleaseEventClaimRequest{
			EventID:        item.ID,
			ClaimID:        claimID,
			Status:         domain.TopicEventDispatchRetrying,
			DispatchReason: domain.EventDispatchReasonQueueFull,
			LastError:      "scheduler bus is full",
			Capacity:       true,
		})
	}
	return true
}

// releaseBeforePublish reports whether this pass should claim another event.
// A failed write leaves the outcome unknown. Leave the claim for expiry and
// stop the batch rather than accumulating additional unsettled claims.
func (d *Dispatcher) releaseBeforePublish(ctx context.Context, req ReleaseEventClaimRequest) bool {
	err := d.configDB.ReleaseEventClaim(ctx, req)
	if err != nil && !errors.Is(err, ErrEventClaimLost) {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "failed to release unpublished event claim", "event_id", req.EventID, "dispatch_reason", req.DispatchReason, "error", err)
		}
		return false
	}
	return !req.Capacity && ctx.Err() == nil
}

func (d *Dispatcher) isInFlight(eventID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.inFlight[eventID]
	return ok
}

func (d *Dispatcher) setInFlight(eventID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.inFlight[eventID] = struct{}{}
}

func (d *Dispatcher) clearInFlight(eventID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.inFlight, eventID)
}

func (d *Dispatcher) SetInterval(interval time.Duration) {
	if d == nil || interval <= 0 {
		return
	}
	d.interval = interval
}

// SetMaxHopDepth overrides the maximum vertical event-trigger hop depth before
// further chaining is dead-lettered. Non-positive values keep the current limit
// (DefaultEventMaxHopDepth by default).
func (d *Dispatcher) SetMaxHopDepth(maxHopDepth int) {
	if d == nil || maxHopDepth <= 0 {
		return
	}
	d.maxHopDepth = maxHopDepth
}
