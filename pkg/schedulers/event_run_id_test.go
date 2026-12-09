package schedulers

import (
	"testing"

	"github.com/chaitin/agent-compose/pkg/identity"
)

func TestEventRunIDIsStableAndScoped(t *testing.T) {
	base := eventRunID("evt-1", "scheduler-1", "trigger-1")
	if base == "" || !identity.IsID(base) {
		t.Fatalf("event run id = %q, want a run id", base)
	}
	if again := eventRunID("evt-1", "scheduler-1", "trigger-1"); again != base {
		t.Fatalf("event run id is not stable: %q != %q", again, base)
	}

	for _, tc := range []struct {
		name        string
		eventID     string
		schedulerID string
		triggerID   string
	}{
		{name: "event", eventID: "evt-2", schedulerID: "scheduler-1", triggerID: "trigger-1"},
		{name: "scheduler", eventID: "evt-1", schedulerID: "scheduler-2", triggerID: "trigger-1"},
		{name: "trigger", eventID: "evt-1", schedulerID: "scheduler-1", triggerID: "trigger-2"},
	} {
		if got := eventRunID(tc.eventID, tc.schedulerID, tc.triggerID); got == base {
			t.Fatalf("%s change kept the run id %q", tc.name, got)
		}
	}

	// Length-prefixed parts must not let two different keys collide by
	// shifting characters across the boundary.
	if eventRunID("ab", "c", "d") == eventRunID("a", "bc", "d") {
		t.Fatal("event run id does not separate its key parts")
	}
}

func TestEventRunIDRequiresTheWholeKey(t *testing.T) {
	for _, tc := range []struct {
		name        string
		eventID     string
		schedulerID string
		triggerID   string
	}{
		{name: "event", eventID: " ", schedulerID: "scheduler-1", triggerID: "trigger-1"},
		{name: "scheduler", eventID: "evt-1", schedulerID: "", triggerID: "trigger-1"},
		{name: "trigger", eventID: "evt-1", schedulerID: "scheduler-1", triggerID: " "},
	} {
		if got := eventRunID(tc.eventID, tc.schedulerID, tc.triggerID); got != "" {
			t.Fatalf("%s missing: event run id = %q, want empty", tc.name, got)
		}
	}
}
