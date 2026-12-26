package adapters

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/capabilities"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/storage/configstore"
	"github.com/chaitin/agent-compose/pkg/storage/database"
)

type detachedCapabilitySandboxStore struct {
	trustedHeaderSandboxStore
	vm domain.VMState
}

func (s *detachedCapabilitySandboxStore) GetVMState(string) (domain.VMState, error) {
	return s.vm, nil
}

func TestIntegrationDetachedCapabilityResolvesOriginalTokenAfterRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "data.db")
	open := func() *database.Database {
		t.Helper()
		db, err := database.Open(ctx, database.Config{SQLitePath: path, SQLiteMaxOpenConns: 4})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	store := configstore.FromDB(db.DB())
	if _, err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "project-1", Name: "project", SourcePath: "/project", SourceJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectAgent(ctx, domain.ProjectAgentRecord{ID: "agent-1", ProjectID: "project-1", AgentName: "worker"}); err != nil {
		t.Fatal(err)
	}
	const sandboxID = "sandbox-1"
	sandbox := &domain.Sandbox{
		Summary: domain.SandboxSummary{ID: sandboxID, VMStatus: domain.VMStatusRunning, Tags: []domain.SandboxTag{
			{Name: "project", Value: "project-1"}, {Name: domain.AgentSandboxTagID, Value: "agent-1"},
			{Name: capabilities.CapsetTagName, Value: "dev"},
		}},
		EnvItems: []domain.SandboxEnvVar{{Name: capabilities.SandboxTokenEnvName, Value: "base-token", Secret: true}},
	}
	vm := domain.VMState{BoxID: "guest-1", StartedAt: time.Now().UTC()}
	sandboxStore := &detachedCapabilitySandboxStore{trustedHeaderSandboxStore{sandbox: sandbox}, vm}
	old := NewCapabilitySandboxResolver(sandboxStore, store)
	requestCtx := domain.WithRootExecution(domain.NewContextWithTrustedHeaders(ctx, []domain.TrustedHeader{
		{Name: "x-mpi-user-id", Value: "user-1"}, {Name: "x-mpi-role", Value: "auditor"},
	}), domain.ExecutionScheduler, "request-1")
	token, _, err := old.BindExecution(requestCtx, sandbox)
	if err != nil {
		t.Fatal(err)
	}
	want, err := old.ResolveCapabilitySandbox(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	started, err := store.CreateProjectRun(ctx, domain.ProjectRunRecord{
		RunID: "run-1", ProjectID: "project-1", AgentID: "agent-1", AgentName: "worker", SandboxID: sandboxID, Status: domain.ProjectRunStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	started.ExecutionID, started.DetachKind = "exec-1", domain.DetachKindCommand
	started.Deadline = time.Now().Add(time.Hour)
	binding := domain.DetachedRunCapability{
		TokenHash: capabilities.TokenDigest(token), Scope: "00112233445566778899aabbccddeeff",
		RuntimeID: vm.BoxID, RuntimeStartedAt: vm.StartedAt, AgentID: want.AgentID,
		CapsetIDs: want.CapsetIDs, TrustedHeaders: want.TrustedHeaders, Execution: want.Execution,
	}
	if err := store.RecordDetachedProjectRun(ctx, started, binding); err != nil {
		t.Fatal(err)
	}
	// Simulate losing the daemon resolver (and all its in-memory bindings)
	// without executing shutdown cleanup. Open a fresh DB owner as well.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store = configstore.FromDB(open().DB())
	fresh := NewCapabilitySandboxResolver(sandboxStore, store)
	assertDenied := func() {
		t.Helper()
		if _, err := fresh.ResolveCapabilitySandbox(ctx, token); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("original token should be denied: %v", err)
		}
	}
	lifecycle := sandboxes.Lifecycle{Locks: sandboxes.NewLifecycleLocks(), DetachedRuns: store}
	if _, err := lifecycle.StopIfIdle(ctx, sandbox); !errors.Is(err, sandboxes.ErrSandboxInUse) {
		t.Fatalf("automatic stop before reattach = %v, want ErrSandboxInUse", err)
	}
	if err := fresh.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	// Concurrent work may update the current sandbox grant set; existing
	// credentials must not gain those new capabilities.
	sandbox.Summary.Tags = append(sandbox.Summary.Tags, domain.SandboxTag{Name: capabilities.CapsetTagName, Value: "new-capset"})
	fresh.IndexSandbox(ctx, sandbox)
	got, err := fresh.ResolveCapabilitySandbox(ctx, token)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("recovered binding = %+v, want %+v; err = %v", got, want, err)
	}
	fresh.RevokeSandbox(sandboxID)
	assertDenied()
	fresh.IndexSandbox(ctx, sandbox)
	sandboxStore.vm.StartedAt = vm.StartedAt.Add(time.Second)
	assertDenied()
	sandboxStore.vm = vm
	// An expired run is denied even before its follower records completion.
	persisted, err := store.GetProjectRun(ctx, started.RunID)
	if err != nil {
		t.Fatal(err)
	}
	persisted.Deadline = time.Now().Add(-time.Hour)
	if _, err := store.UpdateProjectRun(ctx, persisted); err != nil {
		t.Fatal(err)
	}
	assertDenied()
	persisted.Deadline = started.Deadline
	if _, err := store.UpdateProjectRun(ctx, persisted); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.StageProjectRunCompletion(ctx, domain.ProjectRunCompletionRecord{
		RunID: started.RunID, TargetStatus: domain.ProjectRunStatusSucceeded, TransitionJSON: `{}`,
	}, nil); err != nil {
		t.Fatal(err)
	}
	assertDenied()
	if active, err := store.HasLiveDetachedProjectRun(ctx, sandboxID); err != nil || active {
		t.Fatalf("staged completion still vetoes sandbox stop: active=%v err=%v", active, err)
	}
	if scope, err := store.DetachedRunCapabilityScope(ctx, started.RunID, started.ExecutionID); err != nil || scope != "" {
		t.Fatalf("completed capability stored scope = %q, err = %v", scope, err)
	}
}
