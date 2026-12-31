package config

import (
	"fmt"
	"strings"

	"github.com/chaitin/agent-compose/pkg/deployment"
)

// ResolveRuntimeDriver normalizes driver names and aliases, defaulting to Docker.
func ResolveRuntimeDriver(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return RuntimeDriverDocker
	case RuntimeDriverBoxlite:
		return RuntimeDriverBoxlite
	case RuntimeDriverDocker, "docker-engine":
		return RuntimeDriverDocker
	case "msb", RuntimeDriverMicrosandbox:
		return RuntimeDriverMicrosandbox
	case RuntimeDriverK8s, "kubernetes", "pod":
		return RuntimeDriverK8s
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

// ValidateRuntimeDriver rejects names that do not resolve to a supported driver.
func ValidateRuntimeDriver(value string) error {
	switch ResolveRuntimeDriver(value) {
	case RuntimeDriverBoxlite, RuntimeDriverDocker, RuntimeDriverMicrosandbox, RuntimeDriverK8s:
		return nil
	default:
		return fmt.Errorf("unsupported agent-compose runtime driver %q", strings.TrimSpace(value))
	}
}

// SelectableRuntimeDriver resolves a runtime driver a user may choose for an
// agent or run. Kubernetes is a deployment mode, not a selectable driver, and
// firecracker is not implemented, so both are rejected with actionable errors.
func SelectableRuntimeDriver(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", fmt.Errorf("runtime driver is required")
	}
	resolved := ResolveRuntimeDriver(trimmed)
	switch resolved {
	case RuntimeDriverDocker, RuntimeDriverBoxlite, RuntimeDriverMicrosandbox:
		return resolved, nil
	case RuntimeDriverK8s:
		return "", fmt.Errorf("k8s is a deployment mode, not an agent runtime driver; set %s=k8s on the daemon and remove the driver configuration", deployment.ModeEnv)
	default:
		return "", fmt.Errorf("unsupported agent-compose runtime driver %q", trimmed)
	}
}

// ValidateSelectableRuntimeDriver rejects names that cannot be selected for an
// agent or run.
func ValidateSelectableRuntimeDriver(value string) error {
	_, err := SelectableRuntimeDriver(value)
	return err
}
