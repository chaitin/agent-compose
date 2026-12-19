package sandboxes

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/execution"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

type ctxCheckingLifecycleStore struct {
	fakeLifecycleStore
	updateCtxErr error
	updateCalls  int
}

func (s *ctxCheckingLifecycleStore) UpdateSandbox(ctx context.Context, session *domain.Sandbox) error {
	s.updateCalls++
	s.updateCtxErr = ctx.Err()
	return s.fakeLifecycleStore.UpdateSandbox(ctx, session)
}

func TestLifecycleEnsureProxyReadyUnreachableRunningRestartsAndIndexes(t *testing.T) {
	session := lifecycleTestSession("session-running-unreachable-restart", driverpkg.RuntimeDriverDocker, domain.VMStatusRunning)
	proxyState := domain.ProxyState{Enabled: true, HostPort: unusedTCPPort(t), GuestPort: 8888}
	store := &fakeLifecycleStore{
		session:    session,
		vmState:    domain.VMState{StartedAt: time.Now().UTC()},
		proxyState: proxyState,
	}
	ensurer := &recordingWorkspaceEnsurer{}
	driver := &recordingSandboxDriver{}
	notifier := &fakeLifecycleNotifier{}
	indexer := &fakeSandboxAccessIndexer{}
	guideCalls := 0
	lifecycle := Lifecycle{
		Config:           &appconfig.Config{SandboxRoot: t.TempDir(), SandboxStartTimeout: time.Second},
		Store:            store,
		WorkspaceEnsurer: ensurer,
		Driver:           driver,
		Notifier:         notifier,
		AccessIndexer:    indexer,
		GuideWriter: func(context.Context, *domain.Sandbox, []string) {
			guideCalls++
		},
		Locks: NewLifecycleLocks(),
	}

	loaded, gotProxy, err := lifecycle.EnsureProxyReady(context.Background(), session.Summary.ID)
	if err != nil {
		t.Fatalf("EnsureProxyReady returned error: %v", err)
	}
	if loaded.Summary.VMStatus != domain.VMStatusRunning || gotProxy != proxyState {
		t.Fatalf("loaded/proxy = %#v/%#v", loaded, gotProxy)
	}
	if ensurer.calls != 1 || driver.calls != 1 || guideCalls != 1 {
		t.Fatalf("ensure/start/guide calls = %d/%d/%d, want 1/1/1", ensurer.calls, driver.calls, guideCalls)
	}
	if len(indexer.indexed) != 1 || indexer.indexed[0].Summary.ID != session.Summary.ID {
		t.Fatalf("indexed = %#v, want [%s]", indexer.indexed, session.Summary.ID)
	}
	if notifier.updated != 1 || notifier.dashboard != "sandbox_updated" || notifier.events != 1 {
		t.Fatalf("notifier = %#v, want updated=1 dashboard=sandbox_updated events=1", notifier)
	}
}

func TestLifecycleDeletionPendingBlocksResumeAndEnsureProxyReady(t *testing.T) {
	sandboxRoot := t.TempDir()
	sandboxID := "session-deleting-pending"
	if err := WriteOwnershipRecord(sandboxRoot, OwnershipRecord{
		SandboxID:      sandboxID,
		SandboxPath:    filepath.Join(sandboxRoot, sandboxID),
		LifecycleState: "deleting",
	}); err != nil {
		t.Fatalf("WriteOwnershipRecord: %v", err)
	}
	session := lifecycleTestSession(sandboxID, driverpkg.RuntimeDriverDocker, domain.VMStatusRunning)
	store := &fakeLifecycleStore{
		session:    session,
		proxyState: domain.ProxyState{Enabled: true, HostPort: unusedTCPPort(t), GuestPort: 8888},
	}
	driver := &recordingSandboxDriver{}
	ensurer := &recordingWorkspaceEnsurer{}
	lifecycle := Lifecycle{
		Config:           &appconfig.Config{SandboxRoot: sandboxRoot, SandboxStartTimeout: time.Second},
		Store:            store,
		WorkspaceEnsurer: ensurer,
		Driver:           driver,
		Locks:            NewLifecycleLocks(),
	}

	if _, err := lifecycle.Resume(context.Background(), sandboxID, ResumeOptions{RunningPolicy: RunningShortCircuit}); err == nil || !stringsContains(err.Error(), "is being deleted") {
		t.Fatalf("Resume error = %v, want deleting error", err)
	}
	if _, _, err := lifecycle.EnsureProxyReady(context.Background(), sandboxID); err == nil || !stringsContains(err.Error(), "is being deleted") {
		t.Fatalf("EnsureProxyReady error = %v, want deleting error", err)
	}
	if driver.calls != 0 || ensurer.calls != 0 || store.updated != 0 {
		t.Fatalf("side effects occurred: driver=%d ensurer=%d updated=%d", driver.calls, ensurer.calls, store.updated)
	}
}

func TestLifecycleMarkSandboxFailedSurvivesTimedOutStartContext(t *testing.T) {
	session := lifecycleTestSession("session-start-timeout", driverpkg.RuntimeDriverDocker, domain.VMStatusStopped)
	store := &ctxCheckingLifecycleStore{
		fakeLifecycleStore: fakeLifecycleStore{
			session:    session,
			proxyState: domain.ProxyState{Enabled: true, HostPort: unusedTCPPort(t), GuestPort: 8888},
		},
	}
	driver := &recordingSandboxDriver{startErr: context.DeadlineExceeded}
	lifecycle := Lifecycle{
		Config:           &appconfig.Config{SandboxRoot: t.TempDir(), SandboxStartTimeout: 20 * time.Millisecond},
		Store:            store,
		WorkspaceEnsurer: &recordingWorkspaceEnsurer{},
		Driver:           driver,
		Locks:            NewLifecycleLocks(),
	}

	timedOutCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := lifecycle.EnsureProxyReady(timedOutCtx, session.Summary.ID)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("EnsureProxyReady error = %v, want context.DeadlineExceeded", err)
	}
	if store.updateCalls != 1 || store.updateCtxErr != nil {
		t.Fatalf("UpdateSandbox calls=%d ctxErr=%v, want 1 and nil", store.updateCalls, store.updateCtxErr)
	}
	if store.session.Summary.VMStatus != domain.VMStatusFailed {
		t.Fatalf("VMStatus = %q, want %q", store.session.Summary.VMStatus, domain.VMStatusFailed)
	}
}

func TestLifecycleResumeRunningShortCircuitSkipsSideEffects(t *testing.T) {
	session := lifecycleTestSession("session-short-circuit", driverpkg.RuntimeDriverDocker, domain.VMStatusRunning)
	store := &fakeLifecycleStore{session: session}
	ensurer := &recordingWorkspaceEnsurer{}
	driver := &recordingSandboxDriver{}
	notifier := &fakeLifecycleNotifier{}
	indexer := &fakeSandboxAccessIndexer{}
	guideCalls := 0
	lifecycle := Lifecycle{
		Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
		Store:            store,
		WorkspaceEnsurer: ensurer,
		Driver:           driver,
		Notifier:         notifier,
		AccessIndexer:    indexer,
		GuideWriter: func(context.Context, *domain.Sandbox, []string) {
			guideCalls++
		},
		Locks: NewLifecycleLocks(),
	}

	res, err := lifecycle.Resume(context.Background(), session.Summary.ID, ResumeOptions{RunningPolicy: RunningShortCircuit})
	if err != nil {
		t.Fatalf("Resume returned error: %v", err)
	}
	if res.Resumed || res.Sandbox != session {
		t.Fatalf("res = %#v, want Resumed=false same sandbox", res)
	}
	if ensurer.calls != 0 || driver.calls != 0 || guideCalls != 0 || store.updated != 0 || store.events != 0 || notifier.updated != 0 || len(indexer.indexed) != 0 {
		t.Fatalf("unexpected side effects during short circuit")
	}
}

func TestLifecycleStartCreatedDeferAccessIndex(t *testing.T) {
	session := lifecycleTestSession("session-defer-index", driverpkg.RuntimeDriverDocker, domain.VMStatusStopped)
	store := &fakeLifecycleStore{session: session}
	indexer := &fakeSandboxAccessIndexer{}
	headers := []domain.TrustedHeader{{Name: "x-mpi-user-id", Value: "u1"}}
	prepareCalled := false
	lifecycle := Lifecycle{
		Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
		Store:            store,
		WorkspaceEnsurer: &recordingWorkspaceEnsurer{},
		Driver:           &recordingSandboxDriver{},
		AccessIndexer:    indexer,
		AgentPreparer: fakeAgentPreparer{fresh: func(_ context.Context, _ *domain.Sandbox, cfg execution.AgentConfig, _ *domain.AgentDefinition) error {
			prepareCalled = true
			if cfg.Provider != "codex" {
				t.Fatalf("provider = %q, want codex", cfg.Provider)
			}
			return nil
		}},
		Locks: NewLifecycleLocks(),
	}

	loaded, err := lifecycle.StartCreated(context.Background(), session, StartOptions{
		AgentConfig:      execution.AgentConfig{Provider: "codex"},
		TrustedHeaders:   headers,
		DeferAccessIndex: true,
	})
	if err != nil {
		t.Fatalf("StartCreated returned error: %v", err)
	}
	if !prepareCalled || loaded.Summary.VMStatus != domain.VMStatusRunning {
		t.Fatalf("prepareCalled=%v status=%q", prepareCalled, loaded.Summary.VMStatus)
	}
	if len(indexer.indexed) != 0 {
		t.Fatalf("indexed before explicit IndexSandboxAccess: %#v", indexer.indexed)
	}
	lifecycle.IndexSandboxAccess(loaded, headers)
	if len(indexer.indexed) != 1 || len(indexer.headers[0]) != 1 || indexer.headers[0][0].Value != "u1" {
		t.Fatalf("indexed after explicit call = %#v / %#v", indexer.indexed, indexer.headers)
	}
}
