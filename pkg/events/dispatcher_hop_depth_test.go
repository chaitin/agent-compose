package events

import (
	"context"
	"errors"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestDispatcherEnforcesMaxHopDepthBeforeDecodingOrPublishing(t *testing.T) {
	ctx := context.Background()
	store := &deadLetterStoreFake{
		events: []domain.TopicEventRecord{
			{
				ID:                 "evt-allowed",
				Sequence:           10,
				Topic:              "runtime.step",
				Source:             domain.TopicEventSourceScheduler,
				Provider:           "test",
				CorrelationID:      "corr-1",
				PublisherProjectID: "proj-1",
				PublisherRunID:     "run-1",
				PublisherType:      domain.TopicEventSourceScheduler,
				HopDepth:           3,
				PayloadJSON:        `{"ok":true}`,
				CreatedAt:          time.Now().UTC(),
			},
			{
				ID:            "evt-too-deep",
				Sequence:      11,
				Topic:         "runtime.step",
				Source:        domain.TopicEventSourceScheduler,
				CorrelationID: "corr-1",
				HopDepth:      4,
				// Malformed JSON proves the hop-depth guard runs before json.Unmarshal.
				PayloadJSON: `{invalid`,
				CreatedAt:   time.Now().UTC(),
			},
		},
	}
	bus := &deadLetterBusFake{}
	dispatcher := NewDispatcher(ctx, store, bus)
	dispatcher.SetMaxHopDepth(3)
	dispatcher.SetMaxHopDepth(0)
	dispatcher.SetMaxHopDepth(-2)
	(*Dispatcher)(nil).SetMaxHopDepth(5)

	dispatcher.DispatchOnce(ctx, 10)

	if len(bus.events) != 1 {
		t.Fatalf("bus events = %#v, want only evt-allowed", bus.events)
	}
	got := bus.events[0]
	if got.EventID != "evt-allowed" ||
		got.Sequence != 10 ||
		got.CorrelationID != "corr-1" ||
		got.PublisherProjectID != "proj-1" ||
		got.PublisherRunID != "run-1" ||
		got.PublisherType != domain.TopicEventSourceScheduler ||
		got.HopDepth != 3 {
		t.Fatalf("dispatched event provenance = %#v", got)
	}

	if len(store.releases) != 1 {
		t.Fatalf("releases = %#v, want one dead-letter release for evt-too-deep", store.releases)
	}
	rel := store.releases[0]
	if rel.EventID != "evt-too-deep" ||
		rel.Status != domain.TopicEventDispatchDeadLetter ||
		rel.DispatchReason != domain.EventDispatchReasonMaxHopDepthExceeded {
		t.Fatalf("release = %#v, want dead_letter with max_hop_depth_exceeded", rel)
	}
	if dispatcher.isInFlight("evt-too-deep") {
		t.Fatal("over-depth event must not remain in flight")
	}
}

func TestDispatcherBusFullUsesQueueFullDispatchReason(t *testing.T) {
	ctx := context.Background()
	store := &dispatcherCoverageStore{
		events: []domain.TopicEventRecord{
			{ID: "evt-1", Topic: "runtime.one", PayloadJSON: `{}`},
			{ID: "evt-2", Topic: "runtime.two", PayloadJSON: `{}`},
		},
	}
	bus := &dispatcherCoverageBus{publishOK: false}
	NewDispatcher(ctx, store, bus).DispatchOnce(ctx, 10)
	if !store.lastRelease.Capacity || store.lastRelease.DispatchReason != domain.EventDispatchReasonQueueFull {
		t.Fatalf("bus-full release = %#v, want capacity=true and dispatch_reason=queue_full", store.lastRelease)
	}
}

type failedReleaseStore struct{ deadLetterStoreFake }

func (s *failedReleaseStore) ReleaseEventClaim(_ context.Context, req ReleaseEventClaimRequest) error {
	s.releases = append(s.releases, req)
	return errors.New("store unavailable")
}

func TestDispatcherStopsClaimingWhenDeadLetterWriteFails(t *testing.T) {
	store := &failedReleaseStore{}
	store.events = []domain.TopicEventRecord{
		{ID: "deep", HopDepth: DefaultEventMaxHopDepth + 1, PayloadJSON: `{}`},
		{ID: "next", PayloadJSON: `{}`},
	}
	bus := &deadLetterBusFake{}
	NewDispatcher(t.Context(), store, bus).DispatchOnce(t.Context(), 10)
	if len(bus.events) != 0 || len(store.releases) != 1 || store.releases[0].DispatchReason != domain.EventDispatchReasonMaxHopDepthExceeded {
		t.Fatalf("unexpected dispatch after failed release: bus=%v releases=%v", bus.events, store.releases)
	}
}
