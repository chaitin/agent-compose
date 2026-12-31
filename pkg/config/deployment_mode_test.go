package config

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/samber/do/v2"

	"github.com/chaitin/agent-compose/pkg/deployment"
)

func newTestConfigForDeployment(t *testing.T, env ...string) *Config {
	t.Helper()
	t.Setenv("DATA_ROOT", t.TempDir())
	// Deployment selectors are process environment inputs; clear them so a
	// developer shell that exports DEPLOYMENT_MODE or RUNTIME_DRIVER cannot
	// change what these cases assert. Cases that exercise a selector pass it
	// explicitly as key/value pairs.
	t.Setenv("DEPLOYMENT_MODE", "")
	t.Setenv("RUNTIME_DRIVER", "")
	for index := 0; index+1 < len(env); index += 2 {
		t.Setenv(env[index], env[index+1])
	}
	di := do.New()
	do.ProvideValue(di, slog.Default())
	cfg, err := NewConfig(di)
	if err != nil {
		t.Fatalf("NewConfig returned error: %v", err)
	}
	return cfg
}

func TestDeploymentModeDefaultsToDocker(t *testing.T) {
	cfg := newTestConfigForDeployment(t)
	if cfg.DeploymentMode != deployment.ModeDocker {
		t.Fatalf("DeploymentMode = %q, want %q", cfg.DeploymentMode, deployment.ModeDocker)
	}
	if cfg.IsKubernetesDeployment() {
		t.Fatal("IsKubernetesDeployment() = true for the default configuration")
	}
	if cfg.RuntimeDriver != RuntimeDriverDocker {
		t.Fatalf("RuntimeDriver = %q, want %q", cfg.RuntimeDriver, RuntimeDriverDocker)
	}
}

func TestDockerDeploymentRuntimeDriverResolution(t *testing.T) {
	cfg := newTestConfigForDeployment(t, "RUNTIME_DRIVER", "boxlite")
	if cfg.RuntimeDriver != RuntimeDriverBoxlite {
		t.Fatalf("RuntimeDriver = %q, want %q", cfg.RuntimeDriver, RuntimeDriverBoxlite)
	}
	driver, err := cfg.SelectRuntimeDriver("")
	if err != nil || driver != RuntimeDriverBoxlite {
		t.Fatalf("SelectRuntimeDriver(empty) = %q, %v; want %q", driver, err, RuntimeDriverBoxlite)
	}
	driver, err = cfg.SelectRuntimeDriver("microsandbox")
	if err != nil || driver != RuntimeDriverMicrosandbox {
		t.Fatalf("SelectRuntimeDriver(microsandbox) = %q, %v", driver, err)
	}
	if _, err := cfg.SelectRuntimeDriver("k8s"); err == nil {
		t.Fatal("SelectRuntimeDriver(k8s) succeeded in docker deployment mode")
	}
	if err := cfg.RuntimeDriverAllowed("k8s"); err == nil {
		t.Fatal("RuntimeDriverAllowed(k8s) succeeded in docker deployment mode")
	}
	if err := cfg.RuntimeDriverAllowed("boxlite"); err != nil {
		t.Fatalf("RuntimeDriverAllowed(boxlite) returned error: %v", err)
	}
	if err := cfg.RuntimeDriverAllowed("firecracker"); err == nil {
		t.Fatal("RuntimeDriverAllowed(firecracker) succeeded")
	}
}

func TestKubernetesDeploymentFixesRuntimeAndRejectsRUNTIME_DRIVER(t *testing.T) {
	cfg := newTestConfigForDeployment(t, "DEPLOYMENT_MODE", "k8s")
	if cfg.DeploymentMode != deployment.ModeK8s || !cfg.IsKubernetesDeployment() {
		t.Fatalf("DeploymentMode = %q, want k8s", cfg.DeploymentMode)
	}
	if cfg.RuntimeDriver != RuntimeDriverK8s {
		t.Fatalf("RuntimeDriver = %q, want %q", cfg.RuntimeDriver, RuntimeDriverK8s)
	}
	driver, err := cfg.SelectRuntimeDriver("")
	if err != nil || driver != RuntimeDriverK8s {
		t.Fatalf("SelectRuntimeDriver(empty) = %q, %v; want %q", driver, err, RuntimeDriverK8s)
	}
	if _, err := cfg.SelectRuntimeDriver("docker"); err == nil {
		t.Fatal("SelectRuntimeDriver(docker) succeeded in k8s deployment mode")
	}
	if _, err := cfg.SelectRuntimeDriver("k8s"); err == nil {
		t.Fatal("SelectRuntimeDriver(k8s) succeeded; k8s deployment must not accept agent driver configuration")
	}
	if err := cfg.RuntimeDriverAllowed(RuntimeDriverK8s); err != nil {
		t.Fatalf("RuntimeDriverAllowed(k8s) returned error: %v", err)
	}
	if err := cfg.RuntimeDriverAllowed(RuntimeDriverDocker); err == nil {
		t.Fatal("RuntimeDriverAllowed(docker) succeeded in k8s deployment mode")
	}
	limits := cfg.AgentInputLimits()
	if limits.MaxUploadFileBytes != 0 || limits.MaxUploadTurnBytes != 0 {
		t.Fatalf("upload limits = %d/%d, want zero in k8s deployment mode", limits.MaxUploadFileBytes, limits.MaxUploadTurnBytes)
	}
}

func TestKubernetesDeploymentRejectsRUNTIME_DRIVER(t *testing.T) {
	for _, value := range []string{"k8s", "docker", "boxlite"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("DEPLOYMENT_MODE", "k8s")
			t.Setenv("RUNTIME_DRIVER", value)
			t.Setenv("DATA_ROOT", t.TempDir())
			di := do.New()
			do.ProvideValue(di, slog.Default())
			_, err := NewConfig(di)
			if err == nil {
				t.Fatalf("NewConfig succeeded with DEPLOYMENT_MODE=k8s RUNTIME_DRIVER=%s", value)
			}
			if !strings.Contains(err.Error(), "RUNTIME_DRIVER") {
				t.Fatalf("error = %q, want RUNTIME_DRIVER guidance", err)
			}
		})
	}
}

func TestDockerDeploymentRejectsKubernetesRuntimeDriver(t *testing.T) {
	t.Setenv("DEPLOYMENT_MODE", "")
	t.Setenv("RUNTIME_DRIVER", "k8s")
	t.Setenv("DATA_ROOT", t.TempDir())
	di := do.New()
	do.ProvideValue(di, slog.Default())
	_, err := NewConfig(di)
	if err == nil {
		t.Fatal("NewConfig succeeded with RUNTIME_DRIVER=k8s")
	}
	if !strings.Contains(err.Error(), "DEPLOYMENT_MODE=k8s") {
		t.Fatalf("error = %q, want migration guidance to DEPLOYMENT_MODE=k8s", err)
	}
}

func TestDeploymentModeRejectsUnknownValue(t *testing.T) {
	t.Setenv("DEPLOYMENT_MODE", "nomad")
	t.Setenv("RUNTIME_DRIVER", "")
	t.Setenv("DATA_ROOT", t.TempDir())
	di := do.New()
	do.ProvideValue(di, slog.Default())
	if _, err := NewConfig(di); err == nil {
		t.Fatal("NewConfig succeeded with an unknown deployment mode")
	}
}

func TestDockerDeploymentRejectsFirecrackerRuntimeDriver(t *testing.T) {
	t.Setenv("DEPLOYMENT_MODE", "")
	t.Setenv("RUNTIME_DRIVER", "firecracker")
	t.Setenv("DATA_ROOT", t.TempDir())
	di := do.New()
	do.ProvideValue(di, slog.Default())
	if _, err := NewConfig(di); err == nil {
		t.Fatal("NewConfig succeeded with RUNTIME_DRIVER=firecracker")
	}
}

func TestRuntimeBaseURLUsesDeploymentMode(t *testing.T) {
	cfg := &Config{
		DeploymentMode:    deployment.ModeK8s,
		RuntimeBaseURL:    "http://docker-base",
		K8sRuntimeBaseURL: "http://k8s-base/",
	}
	if got := cfg.RuntimeBaseURLForDriver("docker"); got != "http://k8s-base" {
		t.Fatalf("k8s deployment base URL = %q, want k8s deployment URL", got)
	}
	cfg = &Config{
		DeploymentMode: deployment.ModeDocker,
		RuntimeBaseURL: "http://docker-base",
	}
	if got := cfg.RuntimeBaseURLForDriver("docker"); got != "http://docker-base" {
		t.Fatalf("docker deployment base URL = %q, want docker deployment URL", got)
	}
}

func TestZeroConfigIsDockerDeployment(t *testing.T) {
	var cfg *Config
	if cfg.IsKubernetesDeployment() {
		t.Fatal("nil config reported Kubernetes deployment")
	}
	driver, err := cfg.SelectRuntimeDriver("")
	if err != nil || driver != RuntimeDriverDocker {
		t.Fatalf("nil config SelectRuntimeDriver(empty) = %q, %v", driver, err)
	}
}
