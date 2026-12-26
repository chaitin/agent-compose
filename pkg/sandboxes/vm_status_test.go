package sandboxes_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
)

func TestNormalizeSandboxVMStatus(t *testing.T) {
	for _, status := range sandboxes.SupportedVMStatuses() {
		t.Run(strings.ToLower(status), func(t *testing.T) {
			got, err := sandboxes.NormalizeVMStatus("  " + strings.ToLower(status) + "  ")
			if err != nil || got != status {
				t.Fatalf("NormalizeVMStatus() = %q, %v; want %q", got, err, status)
			}
		})
	}

	if got, err := sandboxes.NormalizeVMStatus("  "); err != nil || got != "" {
		t.Fatalf("empty status = %q, %v; want empty", got, err)
	}
	if _, err := sandboxes.NormalizeVMStatus("definitely-invalid"); !errors.Is(err, domain.ErrInvalidArgument) ||
		!strings.Contains(err.Error(), `invalid sandbox status "definitely-invalid"`) ||
		!strings.Contains(err.Error(), "pending, running, stopped, failed, or deleting") {
		t.Fatalf("invalid status error = %v", err)
	}
}

func TestNormalizeSandboxVMStatuses(t *testing.T) {
	input := []string{" running ", "", "STOPPED", "running", " failed "}
	got, err := sandboxes.NormalizeVMStatuses(input)
	if err != nil {
		t.Fatalf("NormalizeVMStatuses() error = %v", err)
	}
	want := []string{domain.VMStatusRunning, domain.VMStatusStopped, domain.VMStatusFailed}
	if !slices.Equal(got, want) {
		t.Fatalf("normalized statuses = %#v, want %#v", got, want)
	}
	if !slices.Equal(input, []string{" running ", "", "STOPPED", "running", " failed "}) {
		t.Fatalf("NormalizeSandboxVMStatuses mutated input: %#v", input)
	}

	if got, err := sandboxes.NormalizeVMStatuses([]string{"running", "definitely-invalid"}); err == nil || got != nil || !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("mixed invalid statuses = %#v, %v; want nil invalid-argument error", got, err)
	}

	statuses := sandboxes.SupportedVMStatuses()
	statuses[0] = "MUTATED"
	if sandboxes.SupportedVMStatuses()[0] != domain.VMStatusPending {
		t.Fatal("SupportedSandboxVMStatuses exposed shared mutable state")
	}
}

func TestVMStatusTransitionMatrix(t *testing.T) {
	allStatuses := sandboxes.SupportedVMStatuses()
	allEvents := []sandboxes.VMStatusEvent{
		sandboxes.EventStart,
		sandboxes.EventResume,
		sandboxes.EventFail,
		sandboxes.EventStop,
		sandboxes.EventRuntimeLost,
		sandboxes.EventDelete,
	}

	type key struct {
		from  string
		event sandboxes.VMStatusEvent
	}
	wantAllowed := map[key]string{
		// EventStart (1 edge)
		{domain.VMStatusPending, sandboxes.EventStart}: domain.VMStatusRunning,

		// EventResume (4 edges)
		{domain.VMStatusPending, sandboxes.EventResume}: domain.VMStatusRunning,
		{domain.VMStatusStopped, sandboxes.EventResume}: domain.VMStatusRunning,
		{domain.VMStatusFailed, sandboxes.EventResume}:  domain.VMStatusRunning,
		{domain.VMStatusRunning, sandboxes.EventResume}: domain.VMStatusRunning,

		// EventFail (4 edges)
		{domain.VMStatusPending, sandboxes.EventFail}: domain.VMStatusFailed,
		{domain.VMStatusStopped, sandboxes.EventFail}: domain.VMStatusFailed,
		{domain.VMStatusFailed, sandboxes.EventFail}:  domain.VMStatusFailed,
		{domain.VMStatusRunning, sandboxes.EventFail}: domain.VMStatusFailed,

		// EventStop (4 edges)
		{domain.VMStatusRunning, sandboxes.EventStop}: domain.VMStatusStopped,
		{domain.VMStatusPending, sandboxes.EventStop}: domain.VMStatusStopped,
		{domain.VMStatusFailed, sandboxes.EventStop}:  domain.VMStatusStopped,
		{domain.VMStatusStopped, sandboxes.EventStop}: domain.VMStatusStopped,

		// EventRuntimeLost (1 edge)
		{domain.VMStatusRunning, sandboxes.EventRuntimeLost}: domain.VMStatusStopped,

		// EventDelete (5 edges)
		{domain.VMStatusPending, sandboxes.EventDelete}:  domain.VMStatusDeleting,
		{domain.VMStatusRunning, sandboxes.EventDelete}:  domain.VMStatusDeleting,
		{domain.VMStatusStopped, sandboxes.EventDelete}:  domain.VMStatusDeleting,
		{domain.VMStatusFailed, sandboxes.EventDelete}:   domain.VMStatusDeleting,
		{domain.VMStatusDeleting, sandboxes.EventDelete}: domain.VMStatusDeleting,
	}

	if len(wantAllowed) != 19 {
		t.Fatalf("expected 19 allowed edges in matrix, got %d", len(wantAllowed))
	}

	for _, from := range allStatuses {
		for _, event := range allEvents {
			t.Run(from+"_"+string(event), func(t *testing.T) {
				wantTo, ok := wantAllowed[key{from, event}]
				gotTo, err := sandboxes.NextVMStatus(from, event)
				sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sbx-1", VMStatus: from}}
				transErr := sandboxes.TransitionVMStatus(sandbox, event)

				if ok {
					if err != nil || gotTo != wantTo {
						t.Fatalf("NextVMStatus(%q, %q) = (%q, %v), want (%q, nil)", from, event, gotTo, err, wantTo)
					}
					if transErr != nil || sandbox.Summary.VMStatus != wantTo {
						t.Fatalf("TransitionVMStatus(%q, %q) = %v (status=%q), want (nil, %q)", from, event, transErr, sandbox.Summary.VMStatus, wantTo)
					}
					return
				}

				wantErr := domain.ErrFailedPrecondition
				if from == domain.VMStatusDeleting {
					wantErr = domain.ErrConflict
				}
				if !errors.Is(err, wantErr) {
					t.Fatalf("NextVMStatus(%q, %q) error = %v, want %v", from, event, err, wantErr)
				}
				if !errors.Is(transErr, wantErr) {
					t.Fatalf("TransitionVMStatus(%q, %q) error = %v, want %v", from, event, transErr, wantErr)
				}
				if sandbox.Summary.VMStatus != from {
					t.Fatalf("failed TransitionVMStatus mutated VMStatus to %q, want %q", sandbox.Summary.VMStatus, from)
				}
			})
		}
	}
}

func TestVMStatusTransitionInvalidInputs(t *testing.T) {
	if _, err := sandboxes.NextVMStatus("", sandboxes.EventStart); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("empty from error = %v, want ErrInvalidArgument", err)
	}
	if _, err := sandboxes.NextVMStatus("BOGUS", sandboxes.EventStart); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("unknown from error = %v, want ErrInvalidArgument", err)
	}
	if _, err := sandboxes.NextVMStatus(domain.VMStatusPending, sandboxes.VMStatusEvent("unknown")); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("unknown event error = %v, want ErrInvalidArgument", err)
	}
	if err := sandboxes.TransitionVMStatus(nil, sandboxes.EventStart); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("nil sandbox TransitionVMStatus error = %v, want ErrInvalidArgument", err)
	}
}

func TestRollbackDeletingVMStatus(t *testing.T) {
	for _, target := range []string{domain.VMStatusPending, domain.VMStatusRunning, domain.VMStatusStopped, domain.VMStatusFailed} {
		sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sbx-1", VMStatus: domain.VMStatusDeleting}}
		if err := sandboxes.RollbackDeletingVMStatus(sandbox, target); err != nil {
			t.Fatalf("RollbackDeletingVMStatus(DELETING -> %q) error = %v", target, err)
		}
		if sandbox.Summary.VMStatus != target {
			t.Fatalf("VMStatus after rollback = %q, want %q", sandbox.Summary.VMStatus, target)
		}
	}

	if err := sandboxes.RollbackDeletingVMStatus(nil, domain.VMStatusStopped); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("nil sandbox rollback error = %v, want ErrInvalidArgument", err)
	}
	for _, nonDeleting := range []string{domain.VMStatusPending, domain.VMStatusRunning, domain.VMStatusStopped, domain.VMStatusFailed} {
		sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sbx-1", VMStatus: nonDeleting}}
		if err := sandboxes.RollbackDeletingVMStatus(sandbox, domain.VMStatusStopped); !errors.Is(err, domain.ErrFailedPrecondition) {
			t.Fatalf("RollbackDeletingVMStatus(%q -> STOPPED) error = %v, want ErrFailedPrecondition", nonDeleting, err)
		}
		if sandbox.Summary.VMStatus != nonDeleting {
			t.Fatalf("failed rollback mutated status from %q to %q", nonDeleting, sandbox.Summary.VMStatus)
		}
	}
	for _, invalidTarget := range []string{domain.VMStatusDeleting, "", "UNKNOWN"} {
		sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sbx-1", VMStatus: domain.VMStatusDeleting}}
		if err := sandboxes.RollbackDeletingVMStatus(sandbox, invalidTarget); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Fatalf("RollbackDeletingVMStatus(DELETING -> %q) error = %v, want ErrInvalidArgument", invalidTarget, err)
		}
		if sandbox.Summary.VMStatus != domain.VMStatusDeleting {
			t.Fatalf("failed rollback mutated status to %q", sandbox.Summary.VMStatus)
		}
	}
}

func TestVMStatusTransitionTableInvariants(t *testing.T) {
	edges := sandboxes.VMStatusTransitions()
	if len(edges) != 19 {
		t.Fatalf("len(VMStatusTransitions()) = %d, want 19", len(edges))
	}

	validStatuses := make(map[string]struct{})
	for _, status := range sandboxes.SupportedVMStatuses() {
		validStatuses[status] = struct{}{}
	}
	type pair struct {
		from  string
		event sandboxes.VMStatusEvent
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
		if edge.From == domain.VMStatusDeleting && (edge.Event != sandboxes.EventDelete || edge.To != domain.VMStatusDeleting) {
			t.Fatalf("DELETING must be a trapdoor except idempotent EventDelete; got %+v", edge)
		}
	}

	edges[0].To = "MUTATED"
	if sandboxes.VMStatusTransitions()[0].To == "MUTATED" {
		t.Fatal("VMStatusTransitions exposed shared mutable state")
	}
}
