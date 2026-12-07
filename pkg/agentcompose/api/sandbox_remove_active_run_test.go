package api

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/identity"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

// Removing a sandbox that still has an active project run is a precondition
// failure, not an internal error: the caller can stop the run and retry, and
// the failed call provably changed nothing (issue #898).
func TestRemoveSandboxMapsActiveRunConflictToFailedPrecondition(t *testing.T) {
	sandboxID := identity.NewID(identity.ResourceSandbox, "remove", "active-run")
	coordinator := &sandboxPruneCoordinatorFake{removeErr: errors.Join(sandboxes.ErrSandboxInUse, errors.New("run-1"))}
	handler := NewSandboxHandler(SandboxHandlerDeps{}).WithRemovalCoordinator(coordinator)

	_, err := handler.RemoveSandbox(context.Background(), connect.NewRequest(&agentcomposev2.RemoveSandboxRequest{SandboxId: sandboxID}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("RemoveSandbox active-run code = %v, err = %v", connect.CodeOf(err), err)
	}
	if !apierror.IsNotApplied(err) {
		t.Fatalf("RemoveSandbox active-run error must be NOT_APPLIED: %v", err)
	}
	if !errors.Is(err, sandboxes.ErrSandboxInUse) {
		t.Fatalf("RemoveSandbox error lost the domain cause: %v", err)
	}
}

// A forced removal reports the interrupted runs in the response.
func TestRemoveSandboxReportsInterruptedRuns(t *testing.T) {
	sandboxID := identity.NewID(identity.ResourceSandbox, "remove", "interrupted")
	coordinator := &sandboxPruneCoordinatorFake{removeResult: sandboxes.RemovalResult{
		SandboxID: sandboxID, Stopped: true, Removed: true, InterruptedRunIDs: []string{"run-1", "run-2"},
	}}
	handler := NewSandboxHandler(SandboxHandlerDeps{}).WithRemovalCoordinator(coordinator)

	response, err := handler.RemoveSandbox(context.Background(), connect.NewRequest(&agentcomposev2.RemoveSandboxRequest{SandboxId: sandboxID, Force: true}))
	if err != nil {
		t.Fatalf("RemoveSandbox: %v", err)
	}
	if got := response.Msg.GetInterruptedRunIds(); len(got) != 2 || got[0] != "run-1" || got[1] != "run-2" {
		t.Fatalf("interrupted run ids = %v", got)
	}
	if !response.Msg.GetRemoved() || !response.Msg.GetStopped() {
		t.Fatalf("RemoveSandbox response = %#v", response.Msg)
	}
	if !coordinator.removeForce {
		t.Fatalf("RemoveSandbox force was not forwarded")
	}
}
