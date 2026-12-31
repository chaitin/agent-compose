package config

import (
	"fmt"
	"strings"

	"github.com/chaitin/agent-compose/pkg/deployment"
)

func (c *Config) deploymentMode() deployment.Mode {
	if c == nil {
		return deployment.ModeDocker
	}
	return c.DeploymentMode.Effective()
}

// IsKubernetesDeployment reports whether the daemon runs in Kubernetes
// deployment mode. A nil configuration or the zero mode value is the default
// Docker deployment.
func (c *Config) IsKubernetesDeployment() bool {
	return c.deploymentMode().IsKubernetes()
}

// SelectRuntimeDriver resolves the runtime driver for a new sandbox or run.
// requested is an explicit driver declaration; empty inherits the daemon
// default. In Kubernetes deployment mode the runtime is fixed to Kubernetes and
// any explicit driver is rejected. In Docker deployment mode an explicit
// driver must be a selectable local driver (docker, boxlite, or microsandbox).
func (c *Config) SelectRuntimeDriver(requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	if c.IsKubernetesDeployment() {
		if requested != "" {
			return "", fmt.Errorf("runtime driver configuration %q is not supported in k8s deployment mode; remove the driver configuration (the sandbox runtime is fixed to Kubernetes)", requested)
		}
		return RuntimeDriverK8s, nil
	}
	if requested == "" {
		return c.defaultRuntimeDriver()
	}
	return SelectableRuntimeDriver(requested)
}

func (c *Config) defaultRuntimeDriver() (string, error) {
	if c == nil || strings.TrimSpace(c.RuntimeDriver) == "" {
		return RuntimeDriverDocker, nil
	}
	resolved := ResolveRuntimeDriver(c.RuntimeDriver)
	if resolved == RuntimeDriverK8s {
		return "", fmt.Errorf("runtime driver k8s is not allowed in docker deployment mode; k8s is a deployment mode, not an agent driver")
	}
	if err := ValidateSelectableRuntimeDriver(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

// RuntimeDriverAllowed reports whether an already resolved runtime driver may
// be used by this deployment for a new selection. It is a deployment boundary
// guard: Kubernetes mode only allows the Kubernetes runtime, and Docker mode
// never allows the Kubernetes runtime.
func (c *Config) RuntimeDriverAllowed(driver string) error {
	resolved := ResolveRuntimeDriver(driver)
	if c.IsKubernetesDeployment() {
		if resolved == RuntimeDriverK8s {
			return nil
		}
		return fmt.Errorf("runtime driver %q is not allowed in k8s deployment mode; only the Kubernetes runtime is available", strings.TrimSpace(driver))
	}
	if resolved == RuntimeDriverK8s {
		return fmt.Errorf("runtime driver %q is not allowed in docker deployment mode; k8s is a deployment mode, not an agent driver", strings.TrimSpace(driver))
	}
	return ValidateSelectableRuntimeDriver(resolved)
}
