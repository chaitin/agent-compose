package runs

import (
	"context"
	"fmt"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

func (c *Controller) cleanupProjectRunSandboxByPolicy(ctx context.Context, sandboxResult SandboxResult, policy agentcomposev2.RunSandboxCleanupPolicy, runID string) error {
	sandbox := sandboxResult.Sandbox
	if CleanupPolicyRemovesSandbox(policy) && sandboxResult.Created {
		if c.removal != nil {
			// The run is finalizing, so it must not block its own sandbox
			// removal even though the run row still reads as active during
			// cleanup. Other active runs still do.
			result, err := c.removal.RemoveForTerminalRun(ctx, sandbox.Summary.ID, runID)
			if err == nil && result.Removed && c.capTokens != nil {
				c.capTokens.RevokeSandbox(sandbox.Summary.ID)
			}
			return err
		}
		unlock := c.lifecycleLocks.Lock(sandbox.Summary.ID)
		defer unlock()
		if err := c.stopProjectRunSandboxLocked(ctx, sandbox); err != nil {
			return err
		}
		if c.store == nil {
			return fmt.Errorf("sandbox store is required")
		}
		if c.driver == nil {
			return fmt.Errorf("sandbox driver is required")
		}
		if err := c.driver.RemoveSandboxVM(ctx, sandbox); err != nil {
			return err
		}
		if err := c.store.RemoveSandbox(ctx, sandbox.Summary.ID); err != nil {
			return err
		}
		if c.dashboard != nil {
			c.dashboard.Notify("sandbox_removed")
		}
		return nil
	}
	return c.stopProjectRunSandbox(ctx, sandbox)
}

func (c *Controller) stopProjectRunSandbox(ctx context.Context, sandbox *domain.Sandbox) error {
	lifecycle, err := c.requireLifecycle()
	if err != nil {
		return err
	}
	_, err = lifecycle.StopIfIdle(ctx, sandbox)
	return err
}

// stopProjectRunSandboxLocked stops a project-run sandbox while the caller
// owns its lifecycle lock for runtime removal.
func (c *Controller) stopProjectRunSandboxLocked(ctx context.Context, sandbox *domain.Sandbox) error {
	lifecycle, err := c.requireLifecycle()
	if err != nil {
		return err
	}
	_, err = lifecycle.StopIfIdleWhileLocked(ctx, sandbox)
	return err
}

func (c *Controller) requireLifecycle() (*sandboxes.Lifecycle, error) {
	if c == nil || c.lifecycle == nil {
		return nil, fmt.Errorf("sandbox lifecycle is required")
	}
	return c.lifecycle, nil
}
