package config

import (
	"github.com/chaitin/agent-compose/pkg/events"
)

const (
	eventDispatchMaxAttemptsName = "EVENT_DISPATCH_MAX_ATTEMPTS"
	eventDispatchMaxHopDepthName = "EVENT_DISPATCH_MAX_HOP_DEPTH"
)

// EventRetryConfig bounds how often a topic event is offered to the scheduler
// bus and how its retries back off. pkg/events owns the policy and its
// defaults; this package only parses the environment override.
type EventRetryConfig = events.EventRetryPolicy

// loadEventRetryConfig reads the daemon-wide delivery attempt budget. The
// backoff schedule itself is not configurable yet; it is owned by the events
// package so it stays one policy next to the attempt counter.
func loadEventRetryConfig() (EventRetryConfig, error) {
	maxAttempts, err := intEnvAtLeast(eventDispatchMaxAttemptsName, events.DefaultEventMaxAttempts, 1)
	if err != nil {
		return EventRetryConfig{}, err
	}
	return EventRetryConfig{MaxAttempts: maxAttempts}, nil
}

// loadEventMaxHopDepth reads the daemon-wide maximum vertical event-trigger
// hop depth before further chaining is dead-lettered as max_hop_depth_exceeded.
func loadEventMaxHopDepth() (int, error) {
	return intEnvAtLeast(eventDispatchMaxHopDepthName, events.DefaultEventMaxHopDepth, 1)
}
