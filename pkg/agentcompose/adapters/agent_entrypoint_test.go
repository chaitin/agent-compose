package adapters

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/agentinput"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/execution"
	"github.com/chaitin/agent-compose/pkg/internal/testutil"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runs"
)

func TestIntegrationSchedulerEntrypointSandbox(t *testing.T) {
	ctx := t.Context()
	bridge, driver := newTestSandboxRPCBridge(t)
	runner := NewSchedulerSandboxRunner(SchedulerSandboxRunnerDeps{Config: bridge.config, Store: bridge.store, ConfigDB: bridge.configDB, WorkspaceEnsurer: &recordingSchedulerWorkspaceEnsurer{}, Driver: driver, AgentExecutor: bridge.agentExecutor})
	def := createNativeTestAgent(t, ctx, bridge.configDB, domain.AgentDefinition{ID: "scheduler-ep", Name: "worker", Provider: "codex", Enabled: true, Driver: driverpkg.RuntimeDriverDocker, ConfigJSON: `{"entrypoint":{"command":["node","router.mjs"]}}`})
	scheduler := domain.Scheduler{Summary: domain.SchedulerSummary{ID: "ep", Name: "ep", AgentID: def.ID, AgentName: def.AgentName, ProjectID: def.ProjectID, Driver: driverpkg.RuntimeDriverDocker, SandboxPolicy: domain.SchedulerSandboxPolicyNew}}
	session, _, err := runner.Ensure(ctx, scheduler, domain.SchedulerAgentRequest{}, false)
	if err != nil {
		t.Fatal(err)
	}
	tags, err := runs.EntrypointSandboxTags(&def)
	if err != nil || len(tags) != 2 {
		t.Fatalf("entrypoint tags: %v %v", tags, err)
	}
	for _, tag := range tags {
		if got := execution.SessionTagValue(session.Summary.Tags, tag.Name); got != tag.Value {
			t.Fatalf("%s=%q, want %q", tag.Name, got, tag.Value)
		}
	}
	request := schedulerRequestSandboxConfigHashRequest{AgentDefinition: &def}
	before, err := schedulerRequestSandboxConfigHash(request)
	if err != nil {
		t.Fatal(err)
	}
	def.ProjectRevision++
	after, err := schedulerRequestSandboxConfigHash(request)
	if err != nil || before == after {
		t.Fatalf("sticky binding survived entrypoint revision change: %v", err)
	}
}

func TestAgentEntrypointArgsAndExecSpec(t *testing.T) {
	cfg := &appconfig.Config{
		GuestStateRoot:     "/state",
		GuestWorkspacePath: "/workspace",
		GuestHomePath:      "/root",
	}
	args := agentEntrypointArgs(cfg, "/state/runs/run-1/entrypoint-request.json", []string{"node", "/opt/agent/router.mjs", "--msg=hello world"}, "/opt/agent")
	want := []string{
		"entrypoint",
		"--request-file", "/state/runs/run-1/entrypoint-request.json",
		"--state-root", "/state",
		"--workspace", "/workspace",
		"--home", "/root",
		"--cwd", "/opt/agent",
		"--",
		"node", "/opt/agent/router.mjs", "--msg=hello world",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("agentEntrypointArgs() = %v, want %v", args, want)
	}

	session := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sb-1"}}
	spec := agentRuntimeExecSpec(context.Background(), cfg, session, args)
	if spec.Command != "sh" || len(spec.Args) != 2 || spec.Args[0] != "-lc" {
		t.Fatalf("spec = %+v", spec)
	}
	script := spec.Args[1]
	if !strings.Contains(script, "agent-compose-runtime entrypoint") {
		t.Fatalf("script missing entrypoint subcommand: %s", script)
	}
	if !strings.Contains(script, "'--msg=hello world'") {
		t.Fatalf("script did not shell-quote argument with space: %s", script)
	}
}

func TestAgentRunnerExecuteAgentRunWithEntrypointWritesRequestAndRunsEntrypointSubcommand(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cfg := &appconfig.Config{
		DataRoot:            root,
		DbAddr:              filepath.Join(root, "data.db"),
		SandboxRoot:         filepath.Join(root, "sandboxes"),
		RuntimeDriver:       driverpkg.RuntimeDriverDocker,
		DefaultImage:        "guest:latest",
		GuestWorkspacePath:  "/workspace",
		GuestStateRoot:      "/data/state",
		GuestRuntimeRoot:    "/data/runtime",
		GuestHomePath:       "/root",
		RuntimeBaseURL:      "http://agent-compose.test:7410",
		SandboxStartTimeout: 2 * time.Second,
	}
	configDB, store, err := testutil.OpenStores(t, cfg)
	if err != nil {
		t.Fatalf("OpenStores: %v", err)
	}
	session, err := store.CreateSandbox(ctx, "entrypoint run", "", driverpkg.RuntimeDriverDocker, "guest:latest", "", domain.SandboxTypeManual, nil, nil, nil)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	session.Summary.VMStatus = domain.VMStatusRunning
	if err := store.UpdateSandbox(ctx, session); err != nil {
		t.Fatalf("UpdateSandbox: %v", err)
	}
	if err := store.SaveVMState(session.Summary.ID, domain.VMState{Driver: driverpkg.RuntimeDriverDocker, BoxID: "container-ep"}); err != nil {
		t.Fatalf("SaveVMState: %v", err)
	}

	rt := &fakeAgentRuntime{}
	runner := NewAgentRunner(AgentRunnerDeps{
		Config:   cfg,
		Store:    store,
		ConfigDB: configDB,
		Agents:   fakeAgentDefinitionStore{agent: domain.AgentDefinition{Provider: "codex", Model: "new-revision"}},
		Runtimes: fakeRuntimeProvider{runtime: rt},
	})

	_, parsed, err := runner.ExecuteAgentRun(ctx, AgentRunRequest{
		Session:           session,
		Agent:             "codex",
		AgentDefinitionID: "router",
		Definition:        &domain.AgentDefinition{ID: "router", ProjectID: "proj-1", ProjectRevision: 7, Provider: "codex", Model: "gpt-5"},
		RunID:             "run-ep-1",
		Message:           "triage this alert",
		Input:             []agentinput.Part{agentinput.FilePart(agentinput.File{Name: "alert.json", Source: agentinput.SourceInline, MediaType: "application/json", Data: []byte("{}")})},
		Entrypoint: &execution.AgentEntrypointRun{
			AgentEntrypointSpec: execution.AgentEntrypointSpec{Command: []string{"node", "/opt/agent/router.mjs"},
				Cwd: "/opt/agent"},
			Context: execution.AgentEntrypointContext{
				RunID:           "run-ep-1",
				ProjectID:       "proj-1",
				ProjectRevision: 7,
				AgentName:       "router",
				Source:          "manual",
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("ExecuteAgentRun() error = %v", err)
	}
	if parsed.FinalText != "done" {
		t.Fatalf("parsed.FinalText = %q, want done", parsed.FinalText)
	}
	if len(rt.specs) != 1 {
		t.Fatalf("len(rt.specs) = %d, want 1", len(rt.specs))
	}
	script := strings.Join(rt.specs[0].Args, " ")
	if !strings.Contains(script, "agent-compose-runtime entrypoint") {
		t.Fatalf("guest command = %q, want agent-compose-runtime entrypoint", script)
	}
	if strings.Contains(script, "agent-compose-runtime prompt") {
		t.Fatalf("guest command unexpectedly invoked prompt: %q", script)
	}

	reqFilePath := filepath.Join(execution.HostSandboxDir(session), "state", "runs", "run-ep-1", "entrypoint-request.json")
	raw, err := os.ReadFile(reqFilePath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", reqFilePath, err)
	}
	var payload execution.EntrypointInput
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("Unmarshal(entrypoint-request.json): %v", err)
	}
	if payload.Prompt != "triage this alert" {
		t.Fatalf("payload.Prompt = %q", payload.Prompt)
	}
	if len(payload.Files) != 1 || payload.Files[0].Name != "alert.json" {
		t.Fatalf("payload.Files = %+v", payload.Files)
	}
	if payload.Context.EffectiveConfig == nil || payload.Context.EffectiveConfig.Provider != "codex" || payload.Context.EffectiveConfig.Model != "gpt-5" {
		t.Fatalf("payload.Context.EffectiveConfig = %+v", payload.Context.EffectiveConfig)
	}
}
