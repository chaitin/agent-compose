package config

import (
	"github.com/chaitin/agent-compose/pkg/events"
)

const eventDispatchMaxHopDepthName = "EVENT_DISPATCH_MAX_HOP_DEPTH"

// loadEventMaxHopDepth reads the daemon-wide maximum vertical event-trigger
// hop depth before further chaining is dead-lettered as max_hop_depth_exceeded.
func loadEventMaxHopDepth() (int, error) {
	return intEnvAtLeast(eventDispatchMaxHopDepthName, events.DefaultEventMaxHopDepth, 1)
}
