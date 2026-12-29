package sandboxes

import (
	"errors"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestVMStatusTransitionMatrix(t *testing.T) {
	allStatuses := SupportedVMStatuses()
	allEvents := []vmStatusEvent{
		eventStart,
		eventResume,
		eventFail,
		eventStop,
		eventRuntimeLost,
		eventDelete,
	}

	type key struct {
		from  string
		event vmStatusEvent
	}
	wantAllowed := map[key]string{
		// eventStart (1 edge)
		{domain.VMStatusPending, eventStart}: domain.VMStatusRunning,

		// eventResume (4 edges)
		{domain.VMStatusPending, eventResume}: domain.VMStatusRunning,
		{domain.VMStatusStopped, eventResume}: domain.VMStatusRunning,
		{domain.VMStatusFailed, eventResume}:  domain.VMStatusRunning,
		{domain.VMStatusRunning, eventResume}: domain.VMStatusRunning,

		// eventFail (4 edges)
		{domain.VMStatusPending, eventFail}: domain.VMStatusFailed,
		{domain.VMStatusStopped, eventFail}: domain.VMStatusFailed,
		{domain.VMStatusFailed, eventFail}:  domain.VMStatusFailed,
		{domain.VMStatusRunning, eventFail}: domain.VMStatusFailed,

		// eventStop (4 edges)
		{domain.VMStatusRunning, eventStop}: domain.VMStatusStopped,
		{domain.VMStatusPending, eventStop}: domain.VMStatusStopped,
		{domain.VMStatusFailed, eventStop}:  domain.VMStatusStopped,
		{domain.VMStatusStopped, eventStop}: domain.VMStatusStopped,

		// eventRuntimeLost (1 edge)
		{domain.VMStatusRunning, eventRuntimeLost}: domain.VMStatusStopped,

		// eventDelete (5 edges)
		{domain.VMStatusPending, eventDelete}:  domain.VMStatusDeleting,
		{domain.VMStatusRunning, eventDelete}:  domain.VMStatusDeleting,
		{domain.VMStatusStopped, eventDelete}:  domain.VMStatusDeleting,
		{domain.VMStatusFailed, eventDelete}:   domain.VMStatusDeleting,
		{domain.VMStatusDeleting, eventDelete}: domain.VMStatusDeleting,
	}

	if len(wantAllowed) != 19 {
		t.Fatalf("expected 19 allowed edges in matrix, got %d", len(wantAllowed))
	}

	for _, from := range allStatuses {
		for _, event := range allEvents {
			t.Run(from+"_"+string(event), func(t *testing.T) {
				wantTo, ok := wantAllowed[key{from, event}]
				gotTo, err := nextVMStatus(from, event)
				sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sbx-1", VMStatus: from}}
				transErr := transitionVMStatus(sandbox, event)

				if ok {
					if err != nil || gotTo != wantTo {
						t.Fatalf("nextVMStatus(%q, %q) = (%q, %v), want (%q, nil)", from, event, gotTo, err, wantTo)
					}
					if transErr != nil || sandbox.Summary.VMStatus != wantTo {
						t.Fatalf("transitionVMStatus(%q, %q) = %v (status=%q), want (nil, %q)", from, event, transErr, sandbox.Summary.VMStatus, wantTo)
					}
					return
				}

				wantErr := domain.ErrFailedPrecondition
				if from == domain.VMStatusDeleting {
					wantErr = domain.ErrConflict
				}
				if !errors.Is(err, wantErr) {
					t.Fatalf("nextVMStatus(%q, %q) error = %v, want %v", from, event, err, wantErr)
				}
				if !errors.Is(transErr, wantErr) {
					t.Fatalf("transitionVMStatus(%q, %q) error = %v, want %v", from, event, transErr, wantErr)
				}
				if sandbox.Summary.VMStatus != from {
					t.Fatalf("failed transitionVMStatus mutated VMStatus to %q, want %q", sandbox.Summary.VMStatus, from)
				}
			})
		}
	}
}

func TestVMStatusTransitionInvalidInputs(t *testing.T) {
	if _, err := nextVMStatus("", eventStart); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("empty from error = %v, want ErrInvalidArgument", err)
	}
	if _, err := nextVMStatus("BOGUS", eventStart); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("unknown from error = %v, want ErrInvalidArgument", err)
	}
	if _, err := nextVMStatus(domain.VMStatusPending, vmStatusEvent("unknown")); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("unknown event error = %v, want ErrInvalidArgument", err)
	}
	if err := transitionVMStatus(nil, eventStart); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("nil sandbox transitionVMStatus error = %v, want ErrInvalidArgument", err)
	}
}

func TestRollbackDeletingVMStatus(t *testing.T) {
	for _, target := range []string{domain.VMStatusPending, domain.VMStatusRunning, domain.VMStatusStopped, domain.VMStatusFailed} {
		sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sbx-1", VMStatus: domain.VMStatusDeleting}}
		if err := rollbackDeletingVMStatus(sandbox, target); err != nil {
			t.Fatalf("rollbackDeletingVMStatus(DELETING -> %q) error = %v", target, err)
		}
		if sandbox.Summary.VMStatus != target {
			t.Fatalf("VMStatus after rollback = %q, want %q", sandbox.Summary.VMStatus, target)
		}
	}

	if err := rollbackDeletingVMStatus(nil, domain.VMStatusStopped); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("nil sandbox rollback error = %v, want ErrInvalidArgument", err)
	}
	for _, nonDeleting := range []string{domain.VMStatusPending, domain.VMStatusRunning, domain.VMStatusStopped, domain.VMStatusFailed} {
		sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sbx-1", VMStatus: nonDeleting}}
		if err := rollbackDeletingVMStatus(sandbox, domain.VMStatusStopped); !errors.Is(err, domain.ErrFailedPrecondition) {
			t.Fatalf("rollbackDeletingVMStatus(%q -> STOPPED) error = %v, want ErrFailedPrecondition", nonDeleting, err)
		}
		if sandbox.Summary.VMStatus != nonDeleting {
			t.Fatalf("failed rollback mutated status from %q to %q", nonDeleting, sandbox.Summary.VMStatus)
		}
	}
	for _, invalidTarget := range []string{domain.VMStatusDeleting, "", "UNKNOWN"} {
		sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sbx-1", VMStatus: domain.VMStatusDeleting}}
		if err := rollbackDeletingVMStatus(sandbox, invalidTarget); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Fatalf("rollbackDeletingVMStatus(DELETING -> %q) error = %v, want ErrInvalidArgument", invalidTarget, err)
		}
		if sandbox.Summary.VMStatus != domain.VMStatusDeleting {
			t.Fatalf("failed rollback mutated status to %q", sandbox.Summary.VMStatus)
		}
	}
}

func TestVMStatusTransitionTableInvariants(t *testing.T) {
	edges := vmStatusTransitions()
	if len(edges) != 19 {
		t.Fatalf("len(vmStatusTransitions()) = %d, want 19", len(edges))
	}

	validStatuses := make(map[string]struct{})
	for _, status := range SupportedVMStatuses() {
		validStatuses[status] = struct{}{}
	}
	type pair struct {
		from  string
		event vmStatusEvent
	}
	seen := make(map[pair]struct{}, len(edges))
	for _, edge := range edges {
		if _, ok := validStatuses[edge.From]; !ok {
			t.Fatalf("edge %+v has unsupported From status", edge)
		}
		if _, ok := validStatuses[edge.To]; !ok {
			t.Fatalf("edge %+v has unsupported To status", edge)
		}
		key := pair{edge.From, edge.Event}
		if _, dup := seen[key]; dup {
			t.Fatalf("duplicate transition edge for %+v", key)
		}
		seen[key] = struct{}{}
		if edge.To == domain.VMStatusPending {
			t.Fatalf("transition edge %+v must never target PENDING", edge)
		}
		if edge.From == domain.VMStatusDeleting && (edge.Event != eventDelete || edge.To != domain.VMStatusDeleting) {
			t.Fatalf("DELETING must be a trapdoor except idempotent eventDelete; got %+v", edge)
		}
	}

	edges[0].To = "MUTATED"
	if vmStatusTransitions()[0].To == "MUTATED" {
		t.Fatal("vmStatusTransitions exposed shared mutable state")
	}
}
