package execution

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/deployment"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// The exec command path reaches the guest environment through
// BuildRuntimeCommandExecSpec, while the agent path reaches it through
// RunAgent. Both share BuildSandboxExecEnv, so this asserts the trace context
// survives the exec call site too rather than trusting the shared helper alone.
func TestRuntimeCommandExecSpecRelaysTraceContext(t *testing.T) {
	cfg := &appconfig.Config{AgentTelemetry: appconfig.AgentTelemetryConfig{Endpoint: "http://collector:4318"}}
	sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sandbox-1"}}

	ctx := domain.NewContextWithTraceContext(context.Background(), domain.TraceContext{Traceparent: testTraceparent, Tracestate: testTracestate})
	spec := BuildRuntimeCommandExecSpec(ctx, cfg, sandbox, "/request.json", "/root")
	var payload struct {
		Traceparent string `json:"traceparent"`
		Tracestate  string `json:"tracestate"`
	}
	if err := json.Unmarshal([]byte(spec.Env["AGENT_COMPOSE_TELEMETRY"]), &payload); err != nil {
		t.Fatalf("decode telemetry payload: %v", err)
	}
	if payload.Traceparent != testTraceparent || payload.Tracestate != testTracestate {
		t.Fatalf("exec spec trace context = %+v, want %s / %s", payload, testTraceparent, testTracestate)
	}

	// An exec without a caller trace context keeps the previous payload shape.
	withoutTraceContext := BuildRuntimeCommandExecSpec(context.Background(), cfg, sandbox, "/request.json", "/root")
	const want = `{"endpoint":"http://collector:4318","attributes":{"agent_compose.sandbox.id":"sandbox-1"}}`
	if got := withoutTraceContext.Env["AGENT_COMPOSE_TELEMETRY"]; got != want {
		t.Fatalf("payload without a trace context changed:\n got %s\nwant %s", got, want)
	}
}

func TestCommandRuntimeHelperWorkflows(t *testing.T) {
	now := time.Date(2026, 7, 4, 8, 0, 0, 0, time.UTC)
	session := &domain.Sandbox{
		Summary: domain.SandboxSummary{
			ID: "sandbox-1", Driver: "docker", GuestImage: "guest:latest", RuntimeRef: "runtime-1",
			WorkspacePath: "/workspace", CreatedAt: now, UpdatedAt: now,
		},
		EnvItems:        []domain.SandboxEnvVar{{Name: "USER_VAR", Value: "ok"}, {Name: "LLM_API_KEY", Value: "secret"}},
		RuntimeEnvItems: []domain.SandboxEnvVar{{Name: "MANAGED", Value: "yes"}},
	}

	config := &appconfig.Config{GuestWorkspacePath: "/workspace", GuestStateRoot: "/state", GuestRuntimeRoot: "/runtime", Version: "v-test"}
	commandReq := RuntimeCommandRequestPayload(config, domain.SchedulerCommandRequest{
		Mode: "SHELL", Script: "echo ok", Env: map[string]string{"A": "B"},
	}, "/state/cells/cell-1")
	if commandReq.Mode != "shell" || commandReq.Cwd != "/workspace" || commandReq.MaxOutputBytes != DefaultSchedulerCommandMaxOutputBytes {
		t.Fatalf("runtime command request = %#v", commandReq)
	}
	env := BuildSandboxExecEnv(context.Background(), config, session, "/home/agent")
	if env["USER_VAR"] != "ok" || env["LLM_API_KEY"] != "" || env["MANAGED"] != "yes" || env["SANDBOX_ID"] != "sandbox-1" {
		t.Fatalf("sandbox exec env = %#v", env)
	}
	if env["SESSION_ID"] != "" {
		t.Fatalf("SESSION_ID should not be injected: %#v", env)
	}
	execSpec := BuildSchedulerCommandExecSpec(context.Background(), config, session, "/state/cells/cell-1/request.json", "/home/agent")
	if execSpec.Command != "sh" || len(execSpec.Args) != 2 || !strings.Contains(execSpec.Args[1], "agent-compose-runtime exec") || execSpec.Cwd != "/workspace" {
		t.Fatalf("scheduler command spec = %#v", execSpec)
	}
	artifactDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(artifactDir, "stdout.txt"), []byte("existing"), 0o644); err != nil {
		t.Fatalf("write existing artifact: %v", err)
	}
	if err := MirrorRuntimeCommandArtifacts(artifactDir, domain.RuntimeCommandResult{Stdout: "new", Stderr: "err", Output: "out"}); err != nil {
		t.Fatalf("MirrorRuntimeCommandArtifacts returned error: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(artifactDir, "stdout.txt")); err != nil || string(got) != "existing" {
		t.Fatalf("stdout artifact = %q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(artifactDir, "stderr.txt")); err != nil || string(got) != "err" {
		t.Fatalf("stderr artifact = %q err=%v", got, err)
	}
}

func TestBuildSandboxExecEnvK8sRuntimeBaseURL(t *testing.T) {
	tests := []struct {
		name   string
		mode   deployment.Mode
		driver string
		want   string
	}{
		{name: "docker deployment", mode: deployment.ModeDocker, driver: "docker", want: "http://engine.example:7412"},
		{name: "kubernetes deployment", mode: deployment.ModeK8s, driver: "k8s", want: "http://pods.example:7412"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &appconfig.Config{
				DeploymentMode:    tc.mode,
				RuntimeBaseURL:    "http://engine.example:7412",
				K8sRuntimeBaseURL: "http://pods.example:7412",
			}
			session := &domain.Sandbox{Summary: domain.SandboxSummary{Driver: tc.driver}}
			env := BuildSandboxExecEnv(t.Context(), cfg, session, "/root")
			if got := env["AGENT_COMPOSE_RUNTIME_BASE_URL"]; got != tc.want {
				t.Errorf("exec runtime URL = %q, want %q", got, tc.want)
			}
		})
	}
}
