package adapters

import (
	"context"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/workspaces"
)

type constructorWorkspaceEnsurer struct{}

var _ workspaces.WorkspaceEnsurer = (*constructorWorkspaceEnsurer)(nil)

func (*constructorWorkspaceEnsurer) Ensure(context.Context, *domain.Sandbox) error {
	return nil
}

func TestLifecycleConstructorDependencies(t *testing.T) {
	t.Parallel()

	ensurer := &constructorWorkspaceEnsurer{}
	lifecycle := &sandboxes.Lifecycle{WorkspaceEnsurer: ensurer}
	bridge := NewSandboxRPCBridge(SandboxRPCBridgeDeps{
		Lifecycle: lifecycle,
	})
	runner := NewSchedulerSandboxRunner(SchedulerSandboxRunnerDeps{
		Lifecycle: lifecycle,
	})

	if bridge.lifecycle != lifecycle {
		t.Fatalf("SandboxRPCBridge lifecycle = %p, want %p", bridge.lifecycle, lifecycle)
	}
	if bridge.lifecycle.WorkspaceEnsurer != ensurer {
		t.Fatalf("Lifecycle workspace ensurer = %p, want %p", bridge.lifecycle.WorkspaceEnsurer, ensurer)
	}
	if runner.lifecycle != lifecycle {
		t.Fatalf("SchedulerSandboxRunner lifecycle = %p, want %p", runner.lifecycle, lifecycle)
	}
}
