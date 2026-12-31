// Package deployment owns the daemon's top-level deployment mode.
//
// Deployment mode answers where the daemon itself is deployed and therefore
// which runtime and configuration policy the deployment allows. It is distinct
// from the runtime driver that creates a sandbox: Docker deployment supports
// choosing a local runtime driver (docker, boxlite, or microsandbox), while a
// Kubernetes deployment fixes the sandbox runtime to Kubernetes and does not
// accept driver configuration from projects or runs.
package deployment

import (
	"fmt"
	"strings"
)

// ModeEnv is the daemon environment variable that selects DeploymentMode.
const ModeEnv = "DEPLOYMENT_MODE"

// Mode is the daemon-level deployment mode.
type Mode string

const (
	// ModeDocker is the default deployment: the daemon runs through Docker
	// Compose or as a native host process and sandboxes use a selectable local
	// runtime driver.
	ModeDocker Mode = "docker"
	// ModeK8s is a Kubernetes deployment: every sandbox runs as a Kubernetes
	// Pod and no agent or run may choose another runtime driver.
	ModeK8s Mode = "k8s"
)

// ResolveMode validates and canonicalizes DEPLOYMENT_MODE. Empty selects the
// default Docker deployment.
func ResolveMode(raw string) (Mode, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	switch Mode(trimmed) {
	case "", ModeDocker:
		return ModeDocker, nil
	case ModeK8s:
		return ModeK8s, nil
	default:
		return "", fmt.Errorf("unsupported deployment mode %q: expected %s or %s", strings.TrimSpace(raw), ModeDocker, ModeK8s)
	}
}

// Effective returns the canonical mode. The zero value means the default Docker
// deployment, which keeps manually constructed test configurations usable.
func (m Mode) Effective() Mode {
	if m == "" {
		return ModeDocker
	}
	return m
}

// IsKubernetes reports whether this is the Kubernetes deployment mode.
func (m Mode) IsKubernetes() bool {
	return m.Effective() == ModeK8s
}

// String returns the canonical mode name.
func (m Mode) String() string {
	return string(m.Effective())
}
