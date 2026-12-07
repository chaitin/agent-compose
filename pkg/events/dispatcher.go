package events

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// ReleaseEventClaimRequest describes how to release a previously claimed
// topic event: the outcome status, an optional error message, and (for a
// retryable outcome) when the event becomes eligible for redelivery.
type ReleaseEventClaimRequest struct {
	EventID       string
	ClaimID       string
	Status        string
	LastError     string
	NextAttemptAt time.Time
}

type Store interface {
	ListDispatchableEvents(context.Context, time.Time, int) ([]domain.TopicEventRecord, error)
	ClaimEvent(context.Context, string, string, time.Time, time.Time) (bool, error)
	ReleaseEventClaim(context.Context, ReleaseEventClaimRequest) error
	MarkEventPublished(context.Context, string, string, time.Time) error
	MarkEventNoSubscriber(context.Context, string, string, time.Time) error
}

type Bus interface {
	Publish(domain.SchedulerTopicEvent) bool
}

type Dispatcher struct {
	rootCtx  context.Context
	configDB Store
	bus      Bus
	interval time.Duration
	once     sync.Once
	mu       sync.Mutex
	inFlight map[string]struct{}
}

func NewDispatcher(rootCtx context.Context, configDB Store, bus Bus) *Dispatcher {
	if rootCtx == nil {
		rootCtx = context.Background()
	}
	return &Dispatcher{
		rootCtx:  rootCtx,
		configDB: configDB,
		bus:      bus,
		interval: 500 * time.Millisecond,
		inFlight: map[string]struct{}{},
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
	payload := map[string]any{}
	if err := json.Unmarshal([]byte(item.PayloadJSON), &payload); err != nil {
		slog.Warn("failed to decode topic event payload", "event_id", item.ID, "topic", item.Topic, "error", err)
		_ = d.configDB.ReleaseEventClaim(ctx, ReleaseEventClaimRequest{EventID: item.ID, ClaimID: claimID, Status: domain.TopicEventDispatchDeadLetter, LastError: err.Error()})
		return true
	}
	d.setInFlight(item.ID)
	if ok := d.bus.Publish(domain.SchedulerTopicEvent{
		EventID:  item.ID,
		Topic:    item.Topic,
		Source:   item.Source,
		Provider: item.Provider,
		// Carry the persisted publisher Project so delivery scope still holds
		// when the event is dispatched after a restart or a retry.
		PublisherProjectID: item.PublisherProjectID,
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
		Retry: func(ctx context.Context, reason string, nextAttemptAt time.Time) error {
			defer d.clearInFlight(item.ID)
			return d.configDB.ReleaseEventClaim(ctx, ReleaseEventClaimRequest{EventID: item.ID, ClaimID: claimID, Status: domain.TopicEventDispatchRetrying, LastError: reason, NextAttemptAt: nextAttemptAt})
		},
		Release: func() {
			d.clearInFlight(item.ID)
		},
	}); !ok {
		d.clearInFlight(item.ID)
		_ = d.configDB.ReleaseEventClaim(ctx, ReleaseEventClaimRequest{EventID: item.ID, ClaimID: claimID, Status: domain.TopicEventDispatchRetrying, LastError: "scheduler bus is full", NextAttemptAt: time.Now().UTC().Add(time.Second)})
		return false
	}
	return true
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
