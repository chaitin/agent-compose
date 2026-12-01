package app

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runlog"
	"github.com/chaitin/agent-compose/pkg/storage/configstore"
	"github.com/chaitin/agent-compose/pkg/storage/sandboxstore"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
	"github.com/labstack/echo/v4"
	"github.com/samber/do/v2"
)

func TestIntegrationSandboxHistoryReturnsOnlyStoredHistory(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DATA_ROOT", root)
	t.Setenv("SANDBOX_ROOT", filepath.Join(root, "sandboxes"))
	t.Setenv("RUNTIME_DRIVER", "docker")
	t.Setenv("LLM_API_ENDPOINT", "")
	ctx := context.Background()
	di := do.New()
	appconfig.Setup(di)
	do.ProvideValue(di, ctx)
	do.ProvideValue(di, slog.Default())
	do.ProvideValue(di, echo.New())
	if err := Register(di); err != nil {
		t.Fatal(err)
	}
	sandboxes := do.MustInvoke[*sandboxstore.Store](di)
	sandbox, err := sandboxes.CreateSandbox(ctx, "history", "", "docker", "guest:latest", "", "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	if err := sandboxes.AddCell(ctx, sandbox, domain.NotebookCell{ID: "stored", Type: "shell", Output: "legacy output", CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	if err := sandboxes.AddEvent(ctx, sandbox.Summary.ID, domain.SandboxEvent{ID: "lifecycle", Type: "sandbox.stopped", Message: "stopped", CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	store := do.MustInvoke[*configstore.ConfigStore](di)
	project, err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "project-history", Name: "history"})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := store.UpsertProjectAgent(ctx, domain.ProjectAgentRecord{ID: "history-agent", ProjectID: project.ID, AgentName: "worker", Provider: "codex", SpecJSON: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	path, err := runlog.RunPath(root, "new-run")
	if err != nil {
		t.Fatal(err)
	}
	writer, err := runlog.Open(path, runlog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.AppendOutput("stdout", "new run output"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProjectRun(ctx, domain.ProjectRunRecord{RunID: "new-run", ProjectID: project.ID, AgentID: agent.ID, AgentName: "worker", SandboxID: sandbox.Summary.ID, Status: domain.ProjectRunStatusSucceeded, LogsPath: path, LogFormat: runlog.FormatJSONL}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{ID: "scheduler-history", ProjectID: project.ID, AgentName: "worker", SchedulerID: "scheduler-history", SpecJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSchedulerRun(ctx, domain.SchedulerRunSummary{ID: "scheduler-run", SchedulerID: "scheduler-history", Status: domain.SchedulerRunStatusSucceeded, StartedAt: at}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddSchedulerEvent(ctx, domain.SchedulerEvent{ID: "command-start", SchedulerID: "scheduler-history", RunID: "scheduler-run", Type: "scheduler.command.started", LinkedSandboxID: sandbox.Summary.ID, LinkedCellID: "new-cell", CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(do.MustInvoke[*echo.Echo](di))
	defer server.Close()
	client := agentcomposev2connect.NewSandboxServiceClient(server.Client(), server.URL)
	response, err := client.ListSandboxHistory(ctx, connect.NewRequest(&agentcomposev2.ListSandboxHistoryRequest{SandboxId: sandbox.Summary.ID})) //nolint:staticcheck // Tests the frozen compatibility view.
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Msg.GetCells()) != 1 || response.Msg.GetCells()[0].GetId() != "stored" || response.Msg.GetCells()[0].GetOutput() != "legacy output" {
		t.Fatalf("history cells=%v", response.Msg.GetCells())
	}
	found := false
	for _, event := range response.Msg.GetEvents() {
		if event.GetId() == "lifecycle" {
			found = true
		}
		if event.GetType() == "agent.user" || event.GetType() == "agent.completed" {
			t.Fatalf("rebuilt event=%v", event)
		}
	}
	if !found {
		t.Fatalf("lifecycle event missing: %v", response.Msg.GetEvents())
	}
}
