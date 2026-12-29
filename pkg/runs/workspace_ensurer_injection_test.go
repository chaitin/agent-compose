package runs

import (
	"context"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/workspaces"
)

type controllerWorkspaceEnsurer struct{}

var _ workspaces.WorkspaceEnsurer = (*controllerWorkspaceEnsurer)(nil)

func (*controllerWorkspaceEnsurer) Ensure(context.Context, *domain.Sandbox) error {
	return nil
}

func TestControllerDependenciesInjectLifecycle(t *testing.T) {
	t.Parallel()

	ensurer := &controllerWorkspaceEnsurer{}
	lifecycle := &sandboxes.Lifecycle{WorkspaceEnsurer: ensurer}
	controller := NewController(ControllerDependencies{Lifecycle: lifecycle})
	if controller.lifecycle != lifecycle {
		t.Fatalf("Controller lifecycle = %p, want %p", controller.lifecycle, lifecycle)
	}
	if controller.lifecycle.WorkspaceEnsurer != ensurer {
		t.Fatalf("Lifecycle workspace ensurer = %p, want %p", controller.lifecycle.WorkspaceEnsurer, ensurer)
	}
}
