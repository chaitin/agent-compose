package execution

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestBuildSandboxExecEnvIncludesWorkspaceBin(t *testing.T) {
	for _, workspace := range []string{"", "/custom/workspace"} {
		t.Run(workspace, func(t *testing.T) {
			cfg := &appconfig.Config{GuestWorkspacePath: workspace}
			env := BuildSandboxExecEnv(context.Background(), cfg, &domain.Sandbox{}, "/root")
			want := filepath.Join(env["WORKSPACE"], "bin")
			if first, _, _ := strings.Cut(env["PATH"], ":"); first != want {
				t.Fatalf("PATH = %q, want workspace bin %q first", env["PATH"], want)
			}
			if !strings.Contains(env["PATH"], ":/usr/bin:/sbin:/bin") {
				t.Fatalf("PATH lost system directories: %q", env["PATH"])
			}
		})
	}
}

func TestIntegrationSandboxExecFindsWorkspaceExecutable(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "workspace with spaces")
	bin := filepath.Join(workspace, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ac-persistent-tool"), []byte("#!/bin/sh\nprintf workspace-tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := BuildSandboxExecEnv(context.Background(), &appconfig.Config{GuestWorkspacePath: workspace}, &domain.Sandbox{}, "/root")
	command := exec.CommandContext(context.Background(), "/bin/sh", "-c", "ac-persistent-tool")
	command.Env = []string{"PATH=" + env["PATH"]}
	output, err := command.CombinedOutput()
	if err != nil || string(output) != "workspace-tool" {
		t.Fatalf("workspace executable: output=%q err=%v", output, err)
	}
}

// The exec command path reaches the guest environment through
// BuildRuntimeCommandExecSpec, while the agent path reaches it through
// RunAgent. Both share BuildSandboxExecEnv, so this asserts the trace context
// survives the exec call site too rather than trusting the shared helper alone.
func TestRuntimeCommandExecSpecRelaysTraceContext(t *testing.T) {
	cfg := &appconfig.Config{AgentTelemetry: appconfig.AgentTelemetryConfig{Endpoint: "http://collector:4318"}}
	sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sandbox-1"}}

	ctx := domain.NewContextWithTraceContext(context.Background(), domain.TraceContext{Traceparent: testTraceparent, Tracestate: testTracestate})
	spec := BuildRuntimeCommandExecSpec(ctx, cfg, sandbox, "/request.json", "/root")
	if !strings.Contains(spec.Args[1], "export PATH="+ShellQuote(spec.Env["PATH"])) {
		t.Fatal("runtime command does not restore PATH after login shell initialization")
	}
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
