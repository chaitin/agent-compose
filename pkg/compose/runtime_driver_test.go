package compose

import (
	"strings"
	"testing"
)

func TestValidateRuntimeDriverMicroVMResources(t *testing.T) {
	normalized := mustNormalizeCompose(t, `
name: runtime-driver-resources
agents:
  worker:
    provider: codex
    policy:
      resources:
        cpus: 1.5
        memory: 2Gi
`, nil)
	agent := normalized.Agents[0]
	if agent.Driver != nil {
		t.Fatalf("driver = %#v, want nil for an omitted driver", agent.Driver)
	}
	for _, driver := range []string{DriverDocker, DriverK8s} {
		if err := agent.ValidateRuntimeDriver(driver); err != nil {
			t.Fatalf("%s effective driver rejected fractional cpus: %v", driver, err)
		}
	}
	for _, driver := range []string{DriverBoxlite, DriverMicrosandbox} {
		err := agent.ValidateRuntimeDriver(driver)
		if err == nil || err.Path != "agents.worker.policy.resources.cpus" || !strings.Contains(err.Message, "whole vCPUs") {
			t.Fatalf("%s: ValidateRuntimeDriver error = %v, want a whole-vCPU rejection naming the field", driver, err)
		}
	}
}

// A declaration written with the deprecated sandbox spelling keeps that field
// path for its own normalization errors. The normalized spec carries only the
// policy block, so the public effective-driver check reports the policy path.
func TestValidateRuntimeDriverKeepsPolicyPath(t *testing.T) {
	_, err := Normalize(mustParseCompose(t, `
name: runtime-driver-legacy-path
agents:
  worker:
    provider: codex
    driver:
      boxlite: {}
    sandbox:
      resources:
        cpus: 1.5
`), NormalizeOptions{})
	if err == nil || !strings.Contains(err.Error(), "agents.worker.sandbox.resources.cpus") {
		t.Fatalf("Normalize error = %v, want the declared sandbox field path", err)
	}

	normalized := mustNormalizeCompose(t, `
name: runtime-driver-legacy-path
agents:
  worker:
    provider: codex
    sandbox:
      resources:
        cpus: 1.5
`, nil)
	if err := normalized.Agents[0].ValidateRuntimeDriver(DriverBoxlite); err == nil || err.Path != "agents.worker.policy.resources.cpus" {
		t.Fatalf("ValidateRuntimeDriver error = %v, want the normalized policy path", err)
	}
}

// Kubernetes restrictions are deployment policy. Compose keeps a declaration
// with bind mounts and a retained runtime intact, and effective-driver
// validation for k8s reports nothing for the deployment to override.
func TestValidateRuntimeDriverK8sDefersDeploymentPolicy(t *testing.T) {
	normalized := mustNormalizeCompose(t, `
name: runtime-driver-k8s-policy
agents:
  worker:
    provider: codex
    volumes:
      - type: bind
        source: ./fixtures
        target: /fixtures
    policy:
      stopped_runtime_policy: retain
      resources:
        cpus: 1.5
`, nil)
	agent := normalized.Agents[0]
	for _, driver := range []string{DriverK8s, " K8S ", DriverDocker} {
		if err := agent.ValidateRuntimeDriver(driver); err != nil {
			t.Fatalf("%q effective driver validation = %v, want nil", driver, err)
		}
	}
}

func TestNormalizeExplicitDriverConstraints(t *testing.T) {
	t.Run("bind mounts are not restricted to docker", func(t *testing.T) {
		normalized := mustNormalizeCompose(t, `
name: explicit-driver-bind
agents:
  worker:
    provider: codex
    driver:
      boxlite: {}
    volumes:
      - type: bind
        source: ./fixtures
        target: /fixtures
`, nil)
		if got := normalized.Agents[0].Driver; got == nil || got.Name != DriverBoxlite {
			t.Fatalf("driver = %#v, want boxlite", got)
		}
	})
	t.Run("workspace mount requires docker", func(t *testing.T) {
		_, err := Normalize(mustParseCompose(t, `
name: explicit-driver-mount
agents:
  worker:
    provider: codex
    driver:
      microsandbox: {}
    workspace:
      provider: file
      path: .
      mode: mount
`), NormalizeOptions{})
		if err == nil || !strings.Contains(err.Error(), "agents.worker.workspace.mode") || !strings.Contains(err.Error(), "only supported by the docker driver") {
			t.Fatalf("Normalize error = %v, want the workspace mount rejection", err)
		}
	})
}
