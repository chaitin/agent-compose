package config

import (
	"fmt"
	"strings"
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
