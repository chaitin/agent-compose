package runs

import (
	"context"
	"fmt"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// SandboxRuntimePreflight is an optional capability of the configured sandbox
// driver: it reports whether the runtime a new sandbox would use can be used at
// all.
//
// The controller asks it before it creates the sandbox record, so a run against
// an unusable runtime - a cluster with no readable kubeconfig, for example - is
// rejected while there is still nothing to clean up, instead of leaving a
// failed sandbox for the removal path and the run's completion retry to chase.
//
// The sandbox it receives is never persisted: it carries only what the
// preflight needs to describe what it checked.
type SandboxRuntimePreflight interface {
	PreflightSandboxRuntime(context.Context, *domain.Sandbox, domain.VMState) error
}

// preflightSandboxRuntime applies the capability to one run's would-be sandbox.
// A driver without the capability has nothing to check and is not delayed. The
// preflight only needs the effective driver and image; deployment-wide runtime
// configuration (such as the Kubernetes cluster) comes from the daemon config.
func (c *Controller) preflightSandboxRuntime(ctx context.Context, run domain.ProjectRunRecord, driver, guestImage string) error {
	preflight, ok := c.driver.(SandboxRuntimePreflight)
	if !ok {
		return nil
	}
	vmState := domain.VMState{Driver: driver, Image: guestImage}
	uncreated := &domain.Sandbox{Summary: domain.SandboxSummary{Driver: driver, GuestImage: guestImage}}
	if err := preflight.PreflightSandboxRuntime(ctx, uncreated, vmState); err != nil {
		return fmt.Errorf("sandbox runtime is not usable for run %s: %w", run.RunID, err)
	}
	return nil
}
