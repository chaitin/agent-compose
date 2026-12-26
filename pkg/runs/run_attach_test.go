package runs

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/chaitin/agent-compose/internal/projects"
	"github.com/chaitin/agent-compose/pkg/capabilities"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/storage/sandboxstore"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

func TestRunCommandInteractionMissingDependenciesPreservesLogsPath(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	config := &appconfig.Config{
		DataRoot:           root,
		SandboxRoot:        filepath.Join(root, "sandboxes"),
		RuntimeDriver:      driverpkg.RuntimeDriverDocker,
		DefaultImage:       "guest:latest",
		DockerDefaultImage: "guest:latest",
		GuestStateRoot:     "/guest/state",
	}
	store, err := sandboxstore.NewWithConfig(config)
	if err != nil {
		t.Fatalf("NewWithConfig returned error: %v", err)
	}
	sandbox, err := store.CreateSandbox(ctx, "attach session", "", driverpkg.RuntimeDriverDocker, "guest:latest", "", domain.SandboxTypeManual, nil, nil, nil)
	if err != nil {
		t.Fatalf("CreateSandbox returned error: %v", err)
	}
	run := domain.ProjectRunRecord{RunID: "run-attach-edge", ProjectID: "project-1", AgentName: "worker"}
	wantLogsPath := filepath.Join(projectRunCommandArtifactsDir(run, sandbox), "transcript.txt")

	// A bare Controller has no store/runtime configured, so
	// openCommandInteraction fails before opening an interaction. The
	// returned transition must still carry LogsPath: it is persisted via
	// completeProjectRunError and sent to the client via
	// runAttachResultResponse, matching runPromptInteraction's error path.
	transition, execErr := (&Controller{config: config}).runCommandInteraction(ctx, interactionRunContext{
		Run:     run,
		Sandbox: sandbox,
		Request: RunAgentRequest{Command: "echo hi"},
	}, RunAttachInput{}, nil, nil)
	if execErr == nil {
		t.Fatalf("runCommandInteraction with missing dependencies returned nil error")
	}
	if transition.LogsPath != wantLogsPath {
		t.Fatalf("transition.LogsPath = %q, want %q", transition.LogsPath, wantLogsPath)
	}
	if transition.ExitCode != 1 {
		t.Fatalf("transition.ExitCode = %d, want 1", transition.ExitCode)
	}
	if transition.Error == "" {
		t.Fatalf("transition.Error is empty, want a message")
	}
}

func TestRunCommandAttachUsesExecutionEnvironment(t *testing.T) {
	ctx := t.Context()
	c, _, runtime := newTestRunAttachController(t, nil)
	c.config.GuestRuntimeRoot = "/guest/private-runtime"
	c.capTokens = &recordingCapabilitySandboxIndexer{}
	vars, tags := capabilities.BuildGatewaySandboxVars("gateway.test", []string{"tools"})
	sandbox, err := c.store.CreateSandboxWithOptions(ctx, "attach", "", driverpkg.RuntimeDriverDocker, "guest:latest", "", domain.SandboxTypeManual, nil, vars, tags, sandboxstore.CreateSandboxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sandbox.Summary.VMStatus = domain.VMStatusRunning
	run := domain.ProjectRunRecord{RunID: "run-attach", ProjectID: "project-1"}
	if _, err := c.interactiveSessions.Create(run.RunID); err != nil {
		t.Fatal(err)
	}
	req := RunAgentRequest{ClientRequestID: "request", Env: []*agentcomposev2.EnvVarSpec{
		{Name: "CAP_TOKEN", Value: "override"}, {Name: "CAP_GRPC_TARGET", Value: "override"},
		{Name: "AGENT_COMPOSE_MPI_SCOPE", Value: "override"}, {Name: "RUNTIME_ROOT", Value: "override"},
		{Name: "SANDBOX_ID", Value: "override"}, {Name: "USER_OPTION", Value: "kept"},
	}}
	view, release, err := c.prepareRunCapabilities(ctx, sandbox, req)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, err = c.openCommandInteraction(ctx, interactionRunContext{Run: run, Sandbox: view, Request: req}, "true", RunAttachInput{})
	if err != nil {
		t.Fatal(err)
	}
	task := c.withGuestPaths().interactiveDetachedTask(run, view, interactiveDetachStart{Env: runtime.spec.Env}, "detached")
	for _, env := range []map[string]string{runtime.spec.Env, runtime.spec.Command.Env, task.Env} {
		if env["CAP_TOKEN"] != "execution-test-token" || env["CAP_GRPC_TARGET"] != "gateway.test" || len(env["AGENT_COMPOSE_MPI_SCOPE"]) != 32 || env["RUNTIME_ROOT"] != c.config.GuestRuntimeRoot || env["SANDBOX_ID"] != sandbox.Summary.ID || env["USER_OPTION"] != "kept" {
			t.Fatal("raw command did not use daemon-owned capability environment")
		}
	}
}

func TestRunProjectCommandAttachRegisteredNotifiesRunningRun(t *testing.T) {
	// An attach retry whose idempotency key resolves to an already-running run
	// must send a started frame carrying the run id instead of closing the
	// stream silently and opening a second session.
	controller, configDB, _ := newTestRunAttachController(t, nil)
	runID, err := projects.StableProjectRunID("project-1", "worker", domain.ProjectRunSourceManual, "req-1")
	if err != nil {
		t.Fatalf("StableProjectRunID: %v", err)
	}
	configDB.runs[runID] = domain.ProjectRunRecord{
		RunID:     runID,
		ProjectID: "project-1",
		AgentName: "worker",
		Source:    domain.ProjectRunSourceManual,
		Status:    domain.ProjectRunStatusRunning,
		SandboxID: "sandbox-1",
	}

	var sent []RunAttachOutput
	err = controller.RunProjectCommandAttachRegistered(
		context.Background(), context.Background(),
		func() (RunAttachInput, error) {
			return RunAttachInput{
				Kind:    RunAttachInputStart,
				Mode:    RunAttachModePrompt,
				Request: RunAgentRequest{ProjectID: "project-1", AgentName: "worker", Source: domain.ProjectRunSourceManual, ClientRequestID: "req-1", Prompt: "already running"},
			}, nil
		},
		func(output RunAttachOutput) error { sent = append(sent, output); return nil },
		nil,
	)
	if err != nil {
		t.Fatalf("RunProjectCommandAttachRegistered() error = %v", err)
	}
	if len(sent) != 1 {
		t.Fatalf("sent %d frames, want exactly one started frame", len(sent))
	}
	if sent[0].Kind != RunAttachOutputStarted || sent[0].Run.RunID != runID || sent[0].SandboxID != "sandbox-1" {
		t.Fatalf("sent[0] = %#v, want a started frame for %s sandbox-1", sent[0], runID)
	}
}
