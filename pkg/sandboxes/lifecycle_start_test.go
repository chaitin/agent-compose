package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync"
	"testing"
	"time"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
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

	if _, err := lifecycle.Resume(context.Background(), sandboxID, ResumeOptions{}); err == nil || !errors.Is(err, domain.ErrConflict) || !stringsContains(err.Error(), "is being deleted") {
		t.Fatalf("Resume error = %v, want conflict deleting error", err)
	}
	if _, _, err := lifecycle.EnsureProxyReady(context.Background(), sandboxID); err == nil || !errors.Is(err, domain.ErrConflict) || !stringsContains(err.Error(), "is being deleted") {
		t.Fatalf("EnsureProxyReady error = %v, want conflict deleting error", err)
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

	res, err := lifecycle.Resume(context.Background(), session.Summary.ID, ResumeOptions{})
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
	session := lifecycleTestSession("session-defer-index", driverpkg.RuntimeDriverDocker, domain.VMStatusPending)
	store := &fakeLifecycleStore{session: session}
	indexer := &fakeSandboxAccessIndexer{}
	prepareCalled := false
	lifecycle := Lifecycle{
		Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
		Store:            store,
		WorkspaceEnsurer: &recordingWorkspaceEnsurer{},
		Driver:           &recordingSandboxDriver{},
		AccessIndexer:    indexer,
		Locks:            NewLifecycleLocks(),
	}

	loaded, err := lifecycle.StartCreated(context.Background(), session, StartOptions{
		PrepareAgent: func(_ context.Context, _ *domain.Sandbox) error {
			prepareCalled = true
			return nil
		},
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
	lifecycle.IndexSandboxAccess(context.Background(), loaded)
	if len(indexer.indexed) != 1 || indexer.indexed[0].Summary.ID != loaded.Summary.ID {
		t.Fatalf("indexed after explicit call = %#v", indexer.indexed)
	}
}

func TestLifecycleRefreshRunningLockedRefreshesWithoutStartingOrMarkingFailed(t *testing.T) {
	t.Run("success refreshes workspace guide and access index without VM start or status write", func(t *testing.T) {
		session := lifecycleTestSession("session-refresh-ok", driverpkg.RuntimeDriverDocker, domain.VMStatusRunning)
		store := &fakeLifecycleStore{session: session}
		ensurer := &recordingWorkspaceEnsurer{}
		driver := &recordingSandboxDriver{startErr: errors.New("must not start")}
		notifier := &fakeLifecycleNotifier{}
		indexer := &fakeSandboxAccessIndexer{}
		guideCalls := 0
		agentCalls := 0
		lifecycle := &Lifecycle{
			Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
			Store:            store,
			WorkspaceEnsurer: ensurer,
			Driver:           driver,
			Notifier:         notifier,
			AccessIndexer:    indexer,
			PrepareAgentEnvironment: func(context.Context, *domain.Sandbox) error {
				agentCalls++
				return nil
			},
			GuideWriter: func(context.Context, *domain.Sandbox, []string) {
				guideCalls++
			},
			Locks: NewLifecycleLocks(),
		}

		refreshed, err := lifecycle.RefreshRunningLocked(context.Background(), session, RefreshOptions{WriteCapabilityGuide: true})
		if err != nil {
			t.Fatalf("RefreshRunningLocked returned error: %v", err)
		}
		if refreshed.Summary.VMStatus != domain.VMStatusRunning {
			t.Fatalf("VMStatus = %q, want RUNNING", refreshed.Summary.VMStatus)
		}
		if ensurer.calls != 1 || guideCalls != 1 || driver.calls != 0 || agentCalls != 0 {
			t.Fatalf("calls ensure/guide/driver/agent = %d/%d/%d/%d, want 1/1/0/0", ensurer.calls, guideCalls, driver.calls, agentCalls)
		}
		if store.updated != 0 || store.events != 0 || notifier.updated != 0 || notifier.events != 0 {
			t.Fatalf("unexpected persistence/notifications: updated=%d events=%d notifier=%#v", store.updated, store.events, notifier)
		}
		if len(indexer.indexed) != 1 || indexer.indexed[0].Summary.ID != session.Summary.ID {
			t.Fatalf("indexed = %#v", indexer.indexed)
		}
	})

	t.Run("workspace ensure failure keeps live sandbox RUNNING", func(t *testing.T) {
		session := lifecycleTestSession("session-refresh-ensure-err", driverpkg.RuntimeDriverDocker, domain.VMStatusRunning)
		ensureErr := errors.New("temporary workspace ensure error")
		store := &fakeLifecycleStore{session: session}
		driver := &recordingSandboxDriver{}
		notifier := &fakeLifecycleNotifier{}
		lifecycle := &Lifecycle{
			Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
			Store:            store,
			WorkspaceEnsurer: &recordingWorkspaceEnsurer{err: ensureErr},
			Driver:           driver,
			Notifier:         notifier,
			Locks:            NewLifecycleLocks(),
		}

		_, err := lifecycle.RefreshRunningLocked(context.Background(), session, RefreshOptions{})
		if !errors.Is(err, ensureErr) {
			t.Fatalf("RefreshRunningLocked error = %v, want %v", err, ensureErr)
		}
		if session.Summary.VMStatus != domain.VMStatusRunning {
			t.Fatalf("VMStatus = %q, want RUNNING (must not be marked FAILED)", session.Summary.VMStatus)
		}
		if store.updated != 0 || driver.calls != 0 || notifier.updated != 0 {
			t.Fatalf("unexpected mutations on refresh failure: updated=%d driver=%d notifier=%#v", store.updated, driver.calls, notifier)
		}
	})

	t.Run("rejects non-running sandbox", func(t *testing.T) {
		session := lifecycleTestSession("session-refresh-stopped", driverpkg.RuntimeDriverDocker, domain.VMStatusStopped)
		lifecycle := &Lifecycle{
			Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
			Store:            &fakeLifecycleStore{session: session},
			WorkspaceEnsurer: &recordingWorkspaceEnsurer{},
		}
		_, err := lifecycle.RefreshRunningLocked(context.Background(), session, RefreshOptions{})
		if !errors.Is(err, domain.ErrFailedPrecondition) {
			t.Fatalf("RefreshRunningLocked(STOPPED) error = %v, want ErrFailedPrecondition", err)
		}
	})
}

func TestLifecycleEnsureProxyReadyDoesNotClassifyProvisioningNotExistAsNotFound(t *testing.T) {
	session := lifecycleTestSession("session-proxy-fs-notexist", driverpkg.RuntimeDriverDocker, domain.VMStatusStopped)
	provisionErr := fmt.Errorf("missing workspace template file: %w", fs.ErrNotExist)
	store := &fakeLifecycleStore{
		session:    session,
		proxyState: domain.ProxyState{Enabled: true, HostPort: unusedTCPPort(t), GuestPort: 8888},
	}
	lifecycle := &Lifecycle{
		Config:           &appconfig.Config{SandboxRoot: t.TempDir(), SandboxStartTimeout: time.Second},
		Store:            store,
		WorkspaceEnsurer: &recordingWorkspaceEnsurer{err: provisionErr},
		Driver:           &recordingSandboxDriver{},
		Locks:            NewLifecycleLocks(),
	}

	_, _, err := lifecycle.EnsureProxyReady(context.Background(), session.Summary.ID)
	if !errors.Is(err, provisionErr) {
		t.Fatalf("EnsureProxyReady error = %v, want %v", err, provisionErr)
	}
	if errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("EnsureProxyReady misclassified provisioning fs.ErrNotExist as domain.ErrNotFound: %v", err)
	}
}

func TestLifecycleStartCreatedLocksGuardsDeletionAndPreservesProviderEnv(t *testing.T) {
	t.Run("acquires lifecycle lock and rejects deletion pending", func(t *testing.T) {
		sandboxRoot := t.TempDir()
		sandboxID := "session-start-created-locked"
		session := lifecycleTestSession(sandboxID, driverpkg.RuntimeDriverDocker, domain.VMStatusPending)
		store := &fakeLifecycleStore{session: session}
		driver := &recordingSandboxDriver{}
		locks := NewLifecycleLocks()
		lifecycle := &Lifecycle{
			Config:           &appconfig.Config{SandboxRoot: sandboxRoot},
			Store:            store,
			WorkspaceEnsurer: &recordingWorkspaceEnsurer{},
			Driver:           driver,
			Locks:            locks,
		}

		unlock := locks.Lock(sandboxID)
		done := make(chan error, 1)
		go func() {
			_, err := lifecycle.StartCreated(context.Background(), session, StartOptions{})
			done <- err
		}()

		waitForLifecycleLockUsers(t, locks, sandboxID, 2)
		select {
		case err := <-done:
			t.Fatalf("StartCreated completed while lifecycle lock was held: %v", err)
		default:
		}

		if err := WriteOwnershipRecord(sandboxRoot, OwnershipRecord{
			SandboxID:      sandboxID,
			SandboxPath:    filepath.Join(sandboxRoot, sandboxID),
			LifecycleState: "deleting",
		}); err != nil {
			t.Fatalf("WriteOwnershipRecord: %v", err)
		}
		unlock()

		err := <-done
		if err == nil || !errors.Is(err, domain.ErrConflict) || !stringsContains(err.Error(), "is being deleted") {
			t.Fatalf("StartCreated error = %v, want conflict deleting error", err)
		}
		if driver.calls != 0 || store.updated != 0 {
			t.Fatalf("side effects occurred under deletion pending: driver=%d updated=%d", driver.calls, store.updated)
		}
	})

	t.Run("reload preserves transient ProviderEnvItems and RuntimeEnvItems", func(t *testing.T) {
		persisted := lifecycleTestSession("session-start-provider-env", driverpkg.RuntimeDriverDocker, domain.VMStatusPending)
		caller := lifecycleTestSession("session-start-provider-env", driverpkg.RuntimeDriverDocker, domain.VMStatusPending)
		caller.SetProviderEnvItems([]domain.SandboxEnvVar{{Name: "OPENAI_API_KEY", Value: "secret-val"}})

		store := &transientStrippingLifecycleStore{session: persisted}
		var observedProviderEnv []domain.SandboxEnvVar
		lifecycle := &Lifecycle{
			Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
			Store:            store,
			WorkspaceEnsurer: &recordingWorkspaceEnsurer{},
			Driver:           &recordingSandboxDriver{},
			Locks:            NewLifecycleLocks(),
		}

		loaded, err := lifecycle.StartCreated(context.Background(), caller, StartOptions{
			PrepareAgent: func(_ context.Context, sb *domain.Sandbox) error {
				observedProviderEnv = append([]domain.SandboxEnvVar(nil), sb.ProviderEnvItems...)
				sb.RuntimeEnvItems = []domain.SandboxEnvVar{{Name: "RUNTIME_TOKEN", Value: "runtime-secret"}}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("StartCreated returned error: %v", err)
		}
		if len(observedProviderEnv) != 1 || observedProviderEnv[0].Name != "OPENAI_API_KEY" || observedProviderEnv[0].Value != "secret-val" {
			t.Fatalf("PrepareAgent saw ProviderEnvItems = %#v, want OPENAI_API_KEY", observedProviderEnv)
		}
		if got := loaded.ProviderEnvItems; len(got) != 1 || got[0].Name != "OPENAI_API_KEY" || got[0].Value != "secret-val" {
			t.Fatalf("loaded ProviderEnvItems = %#v, want OPENAI_API_KEY", got)
		}
		if got := loaded.RuntimeEnvItems; len(got) != 1 || got[0].Name != "RUNTIME_TOKEN" || got[0].Value != "runtime-secret" {
			t.Fatalf("loaded RuntimeEnvItems = %#v, want RUNTIME_TOKEN", got)
		}
	})
}

type hookableLiveness struct {
	fn func(context.Context, string, *domain.Sandbox, domain.VMState) (bool, bool, error)
}

func (h hookableLiveness) IsSandboxAlive(ctx context.Context, driver string, session *domain.Sandbox, vmState domain.VMState) (bool, bool, error) {
	return h.fn(ctx, driver, session, vmState)
}

type syncLifecycleStore struct {
	mu      sync.Mutex
	session *domain.Sandbox
	vmState domain.VMState
	updated int
	events  int
}

func (s *syncLifecycleStore) GetSandbox(_ context.Context, _ string) (*domain.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *s.session
	return &cp, nil
}

func (s *syncLifecycleStore) UpdateSandbox(_ context.Context, session *domain.Sandbox) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *session
	s.session = &cp
	s.updated++
	return nil
}

func (s *syncLifecycleStore) GetVMState(_ string) (domain.VMState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.vmState, nil
}

func (s *syncLifecycleStore) SaveVMState(_ string, state domain.VMState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vmState = state
	return nil
}

func (s *syncLifecycleStore) GetProxyState(_ string) (domain.ProxyState, error) {
	return domain.ProxyState{}, nil
}

func (s *syncLifecycleStore) AddEvent(_ context.Context, _ string, _ domain.SandboxEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events++
	return nil
}

func TestLifecycleReconcileRuntimeStateSafetyInvariants(t *testing.T) {
	t.Run("nil Config does not panic", func(t *testing.T) {
		session := lifecycleTestSession("session-nil-cfg", driverpkg.RuntimeDriverDocker, domain.VMStatusRunning)
		store := &syncLifecycleStore{session: session, vmState: domain.VMState{StartedAt: time.Now().UTC()}}
		lifecycle := &Lifecycle{
			Config:   nil,
			Store:    store,
			Liveness: fakeRuntimeLiveness{alive: false, ok: true},
			Locks:    NewLifecycleLocks(),
		}
		got, err := lifecycle.ReconcileRuntimeState(context.Background(), session)
		if err != nil {
			t.Fatalf("ReconcileRuntimeState with nil Config returned error: %v", err)
		}
		if got.Summary.VMStatus != domain.VMStatusStopped {
			t.Fatalf("VMStatus = %q, want STOPPED", got.Summary.VMStatus)
		}
	})

	t.Run("skips transition if VM restarted while liveness probe ran unlocked", func(t *testing.T) {
		oldStart := time.Date(2026, 7, 17, 10, 0, 0, 0, time.UTC)
		newStart := oldStart.Add(time.Minute)
		session := lifecycleTestSession("session-restarted-race", driverpkg.RuntimeDriverDocker, domain.VMStatusRunning)
		store := &syncLifecycleStore{session: session, vmState: domain.VMState{StartedAt: oldStart, BoxID: "old-box"}}
		lifecycle := &Lifecycle{
			Config: &appconfig.Config{SandboxRoot: t.TempDir(), RuntimeDriver: driverpkg.RuntimeDriverDocker},
			Store:  store,
			Liveness: hookableLiveness{fn: func(_ context.Context, _ string, _ *domain.Sandbox, _ domain.VMState) (bool, bool, error) {
				// Simulate a concurrent restart completing while liveness probed the old box.
				store.mu.Lock()
				store.vmState.StartedAt = newStart
				store.vmState.BoxID = "new-box"
				store.mu.Unlock()
				return false, true, nil
			}},
			Locks: NewLifecycleLocks(),
		}

		got, err := lifecycle.ReconcileRuntimeState(context.Background(), session)
		if err != nil {
			t.Fatalf("ReconcileRuntimeState returned error: %v", err)
		}
		if got.Summary.VMStatus != domain.VMStatusRunning {
			t.Fatalf("VMStatus = %q, want RUNNING after concurrent restart", got.Summary.VMStatus)
		}
		if store.updated != 0 || store.events != 0 || store.vmState.BoxID != "new-box" {
			t.Fatalf("stale probe clobbered restarted sandbox: updated=%d events=%d vmState=%#v", store.updated, store.events, store.vmState)
		}
	})

	t.Run("skips transition if deletion became pending during unlocked probe", func(t *testing.T) {
		sandboxRoot := t.TempDir()
		sandboxID := "session-reconcile-deleting-race"
		session := lifecycleTestSession(sandboxID, driverpkg.RuntimeDriverDocker, domain.VMStatusRunning)
		store := &syncLifecycleStore{session: session, vmState: domain.VMState{StartedAt: time.Now().UTC()}}
		lifecycle := &Lifecycle{
			Config: &appconfig.Config{SandboxRoot: sandboxRoot, RuntimeDriver: driverpkg.RuntimeDriverDocker},
			Store:  store,
			Liveness: hookableLiveness{fn: func(_ context.Context, _ string, _ *domain.Sandbox, _ domain.VMState) (bool, bool, error) {
				if err := WriteOwnershipRecord(sandboxRoot, OwnershipRecord{
					SandboxID:      sandboxID,
					SandboxPath:    filepath.Join(sandboxRoot, sandboxID),
					LifecycleState: "deleting",
				}); err != nil {
					t.Errorf("WriteOwnershipRecord: %v", err)
				}
				return false, true, nil
			}},
			Locks: NewLifecycleLocks(),
		}

		got, err := lifecycle.ReconcileRuntimeState(context.Background(), session)
		if err != nil {
			t.Fatalf("ReconcileRuntimeState returned error: %v", err)
		}
		if got.Summary.VMStatus != domain.VMStatusRunning || store.updated != 0 || store.events != 0 {
			t.Fatalf("reconcile mutated deletion-pending sandbox: got=%#v updated=%d events=%d", got, store.updated, store.events)
		}
	})
}

func TestLifecycleStopGuardsDeletionPendingAndNilDeps(t *testing.T) {
	t.Run("rejects DeletionPending as ErrConflict", func(t *testing.T) {
		sandboxRoot := t.TempDir()
		sandboxID := "session-stop-deleting-pending"
		if err := WriteOwnershipRecord(sandboxRoot, OwnershipRecord{
			SandboxID:      sandboxID,
			SandboxPath:    filepath.Join(sandboxRoot, sandboxID),
			LifecycleState: "deleting",
		}); err != nil {
			t.Fatalf("WriteOwnershipRecord: %v", err)
		}
		session := lifecycleTestSession(sandboxID, driverpkg.RuntimeDriverDocker, domain.VMStatusRunning)
		driver := &recordingSandboxDriver{}
		lifecycle := &Lifecycle{
			Config: &appconfig.Config{SandboxRoot: sandboxRoot},
			Store:  &fakeLifecycleStore{session: session},
			Driver: driver,
			Locks:  NewLifecycleLocks(),
		}

		_, err := lifecycle.StopLoaded(context.Background(), session)
		if err == nil || !errors.Is(err, domain.ErrConflict) || !stringsContains(err.Error(), "is being deleted") {
			t.Fatalf("StopLoaded error = %v, want conflict deleting error", err)
		}
		if driver.stopCalls != 0 {
			t.Fatalf("StopSandboxVM called %d times on deletion-pending sandbox", driver.stopCalls)
		}
	})

	t.Run("nil Store or Driver returns error instead of panicking", func(t *testing.T) {
		session := lifecycleTestSession("session-stop-nil-deps", driverpkg.RuntimeDriverDocker, domain.VMStatusRunning)
		if _, err := (&Lifecycle{Driver: &recordingSandboxDriver{}}).StopLoaded(context.Background(), session); err == nil || !stringsContains(err.Error(), "sandbox store is required") {
			t.Fatalf("nil Store StopLoaded error = %v, want store required", err)
		}
		if _, err := (&Lifecycle{Store: &fakeLifecycleStore{session: session}}).StopLoaded(context.Background(), session); err == nil {
			t.Fatal("nil Driver StopLoaded on RUNNING sandbox returned nil error")
		}
	})
}

func TestLifecycleNilSandboxMessagesAndMarkFailedNotification(t *testing.T) {
	lifecycle := &Lifecycle{}
	if err := lifecycle.CheckResumable(nil); err == nil || err.Error() != "sandbox is required" {
		t.Fatalf("CheckResumable(nil) error = %v, want %q", err, "sandbox is required")
	}
	if _, err := lifecycle.ResumeLocked(context.Background(), nil, ResumeOptions{}); err == nil || err.Error() != "sandbox is required" {
		t.Fatalf("ResumeLocked(nil) error = %v, want %q", err, "sandbox is required")
	}

	session := lifecycleTestSession("session-fail-notify", driverpkg.RuntimeDriverDocker, domain.VMStatusStopped)
	store := &fakeLifecycleStore{session: session}
	notifier := &fakeLifecycleNotifier{}
	failLifecycle := &Lifecycle{
		Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
		Store:            store,
		WorkspaceEnsurer: &recordingWorkspaceEnsurer{},
		Driver:           &recordingSandboxDriver{startErr: errors.New("boom")},
		Notifier:         notifier,
		Locks:            NewLifecycleLocks(),
	}
	if _, err := failLifecycle.Resume(context.Background(), session.Summary.ID, ResumeOptions{}); err == nil {
		t.Fatal("Resume returned nil error on start failure")
	}
	if store.session.Summary.VMStatus != domain.VMStatusFailed {
		t.Fatalf("VMStatus = %q, want FAILED", store.session.Summary.VMStatus)
	}
	if notifier.updated != 1 || notifier.dashboard != "sandbox_updated" {
		t.Fatalf("markSandboxFailed notifier = %#v, want updated=1 dashboard=sandbox_updated", notifier)
	}
}

// transientStrippingLifecycleStore clones sandbox records on read/write and
// strips json:"-" transient fields, matching real JSON store persistence.
type transientStrippingLifecycleStore struct {
	session *domain.Sandbox
	vmState domain.VMState
	updated int
	events  int
}

func clonePersistedSandbox(src *domain.Sandbox) *domain.Sandbox {
	cp := *src
	cp.ProviderEnvItems = nil
	cp.RuntimeEnvItems = nil
	cp.ProviderEnvOverrideNames = nil
	return &cp
}

func (s *transientStrippingLifecycleStore) GetSandbox(context.Context, string) (*domain.Sandbox, error) {
	return clonePersistedSandbox(s.session), nil
}

func (s *transientStrippingLifecycleStore) UpdateSandbox(_ context.Context, session *domain.Sandbox) error {
	s.updated++
	s.session = clonePersistedSandbox(session)
	return nil
}

func (s *transientStrippingLifecycleStore) GetVMState(string) (domain.VMState, error) {
	return s.vmState, nil
}

func (s *transientStrippingLifecycleStore) SaveVMState(_ string, state domain.VMState) error {
	s.vmState = state
	return nil
}

func (s *transientStrippingLifecycleStore) GetProxyState(string) (domain.ProxyState, error) {
	return domain.ProxyState{}, nil
}

func (s *transientStrippingLifecycleStore) AddEvent(context.Context, string, domain.SandboxEvent) error {
	s.events++
	return nil
}

type startCtxDriver struct {
	startFn func(context.Context, *domain.Sandbox) error
	calls   int
}

func (d *startCtxDriver) StartSandboxVM(ctx context.Context, sandbox *domain.Sandbox) error {
	d.calls++
	return d.startFn(ctx, sandbox)
}

func (d *startCtxDriver) StopSandboxVM(context.Context, *domain.Sandbox) error {
	return nil
}

func TestLifecycleNilStoreAndNilReceiverFailFastWithoutSideEffects(t *testing.T) {
	t.Run("StartCreated fails fast on nil Store without running side effects", func(t *testing.T) {
		session := lifecycleTestSession("session-nil-store-start", driverpkg.RuntimeDriverDocker, domain.VMStatusPending)
		ensurer := &recordingWorkspaceEnsurer{}
		driver := &recordingSandboxDriver{}
		prepareCalls := 0
		guideCalls := 0
		lifecycle := &Lifecycle{
			Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
			Store:            nil,
			WorkspaceEnsurer: ensurer,
			Driver:           driver,
			GuideWriter:      func(context.Context, *domain.Sandbox, []string) { guideCalls++ },
			Locks:            NewLifecycleLocks(),
		}
		_, err := lifecycle.StartCreated(context.Background(), session, StartOptions{
			PrepareAgent: func(context.Context, *domain.Sandbox) error {
				prepareCalls++
				return nil
			},
		})
		if err == nil || !stringsContains(err.Error(), "sandbox store is required") {
			t.Fatalf("StartCreated error = %v, want sandbox store is required", err)
		}
		if ensurer.calls != 0 || prepareCalls != 0 || guideCalls != 0 || driver.calls != 0 {
			t.Fatalf("side effects occurred on nil Store: ensure=%d prepare=%d guide=%d driver=%d", ensurer.calls, prepareCalls, guideCalls, driver.calls)
		}
	})

	t.Run("ResumeLocked fails fast on nil Store with PrepareAgentEnvironment set", func(t *testing.T) {
		session := lifecycleTestSession("session-nil-store-resume", driverpkg.RuntimeDriverDocker, domain.VMStatusStopped)
		ensurer := &recordingWorkspaceEnsurer{}
		driver := &recordingSandboxDriver{}
		prepareCalls := 0
		lifecycle := &Lifecycle{
			Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
			Store:            nil,
			WorkspaceEnsurer: ensurer,
			Driver:           driver,
			PrepareAgentEnvironment: func(context.Context, *domain.Sandbox) error {
				prepareCalls++
				return nil
			},
		}
		_, err := lifecycle.ResumeLocked(context.Background(), session, ResumeOptions{})
		if err == nil || !stringsContains(err.Error(), "sandbox store is required") {
			t.Fatalf("ResumeLocked error = %v, want sandbox store is required", err)
		}
		if ensurer.calls != 0 || prepareCalls != 0 || driver.calls != 0 {
			t.Fatalf("side effects occurred on nil Store: ensure=%d prepare=%d driver=%d", ensurer.calls, prepareCalls, driver.calls)
		}
	})

	t.Run("RefreshRunningLocked fails fast on nil Store", func(t *testing.T) {
		session := lifecycleTestSession("session-nil-store-refresh", driverpkg.RuntimeDriverDocker, domain.VMStatusRunning)
		ensurer := &recordingWorkspaceEnsurer{}
		lifecycle := &Lifecycle{
			Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
			Store:            nil,
			WorkspaceEnsurer: ensurer,
		}
		_, err := lifecycle.RefreshRunningLocked(context.Background(), session, RefreshOptions{})
		if err == nil || !stringsContains(err.Error(), "sandbox store is required") {
			t.Fatalf("RefreshRunningLocked error = %v, want sandbox store is required", err)
		}
		if ensurer.calls != 0 {
			t.Fatalf("WorkspaceEnsurer called %d times on nil Store", ensurer.calls)
		}
	})

	t.Run("nil Lifecycle receiver guards all methods without panicking", func(t *testing.T) {
		var nilLifecycle *Lifecycle
		session := lifecycleTestSession("session-nil-receiver", driverpkg.RuntimeDriverDocker, domain.VMStatusPending)
		unlock := nilLifecycle.Lock(session.Summary.ID)
		unlock()
		nilLifecycle.IndexSandboxAccess(context.Background(), session)
		if err := nilLifecycle.CheckResumable(session); err == nil {
			t.Fatal("(*Lifecycle)(nil).CheckResumable returned nil error")
		}
		if _, err := nilLifecycle.StartCreated(context.Background(), session, StartOptions{}); err == nil {
			t.Fatal("(*Lifecycle)(nil).StartCreated returned nil error")
		}
		if _, err := nilLifecycle.ResumeLocked(context.Background(), session, ResumeOptions{}); err == nil {
			t.Fatal("(*Lifecycle)(nil).ResumeLocked returned nil error")
		}
		if _, err := nilLifecycle.RefreshRunningLocked(context.Background(), session, RefreshOptions{}); err == nil {
			t.Fatal("(*Lifecycle)(nil).RefreshRunningLocked returned nil error")
		}
		if _, _, err := nilLifecycle.EnsureProxyReady(context.Background(), session.Summary.ID); err == nil {
			t.Fatal("(*Lifecycle)(nil).EnsureProxyReady returned nil error")
		}
	})
}

func TestLifecycleEnsureProxyReadyUsesOuterContextForPostStartPersistence(t *testing.T) {
	session := lifecycleTestSession("session-proxy-outer-ctx", driverpkg.RuntimeDriverDocker, domain.VMStatusStopped)
	proxyState := domain.ProxyState{Enabled: true, HostPort: unusedTCPPort(t), GuestPort: 8888}
	store := &ctxCheckingLifecycleStore{
		fakeLifecycleStore: fakeLifecycleStore{
			session:    session,
			proxyState: proxyState,
		},
	}
	driver := &startCtxDriver{
		startFn: func(startCtx context.Context, _ *domain.Sandbox) error {
			// Wait until the bounded startCtx deadline expires right as
			// StartSandboxVM succeeds, simulating a slow VM start that finishes
			// right at SandboxStartTimeout.
			<-startCtx.Done()
			return nil
		},
	}
	lifecycle := &Lifecycle{
		Config:           &appconfig.Config{SandboxRoot: t.TempDir(), SandboxStartTimeout: 10 * time.Millisecond},
		Store:            store,
		WorkspaceEnsurer: &recordingWorkspaceEnsurer{},
		Driver:           driver,
		Locks:            NewLifecycleLocks(),
	}

	loaded, gotProxy, err := lifecycle.EnsureProxyReady(context.Background(), session.Summary.ID)
	if err != nil {
		t.Fatalf("EnsureProxyReady returned error: %v", err)
	}
	if driver.calls != 1 {
		t.Fatalf("StartSandboxVM calls = %d, want 1", driver.calls)
	}
	if store.updateCalls != 1 || store.updateCtxErr != nil {
		t.Fatalf("post-start UpdateSandbox calls=%d ctxErr=%v, want 1 and nil", store.updateCalls, store.updateCtxErr)
	}
	if loaded.Summary.VMStatus != domain.VMStatusRunning || gotProxy != proxyState {
		t.Fatalf("loaded/proxy = %#v/%#v, want RUNNING and proxyState", loaded, gotProxy)
	}
}

func TestLifecycleEmptySandboxRootDoesNotProbeCWDLifecycleJournal(t *testing.T) {
	cwd := t.TempDir()
	sandboxID := "session-cwd-journal"
	if err := WriteOwnershipRecord(cwd, OwnershipRecord{
		SandboxID:      sandboxID,
		SandboxPath:    filepath.Join(cwd, sandboxID),
		LifecycleState: "deleting",
	}); err != nil {
		t.Fatalf("WriteOwnershipRecord: %v", err)
	}
	t.Chdir(cwd)

	if DeletionPending("", sandboxID) {
		t.Fatal("DeletionPending(\"\", id) probed CWD .lifecycle journal")
	}

	for _, tc := range []struct {
		name   string
		config *appconfig.Config
	}{
		{name: "nil config", config: nil},
		{name: "empty sandbox root", config: &appconfig.Config{SandboxRoot: ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := lifecycleTestSession(sandboxID, driverpkg.RuntimeDriverDocker, domain.VMStatusPending)
			store := &fakeLifecycleStore{session: session}
			lifecycle := &Lifecycle{
				Config:           tc.config,
				Store:            store,
				WorkspaceEnsurer: &recordingWorkspaceEnsurer{},
				Driver:           &recordingSandboxDriver{},
				Locks:            NewLifecycleLocks(),
			}
			if err := lifecycle.CheckResumable(session); err != nil {
				t.Fatalf("CheckResumable errored due to CWD journal: %v", err)
			}
			started, err := lifecycle.StartCreated(context.Background(), session, StartOptions{})
			if err != nil {
				t.Fatalf("StartCreated errored due to CWD journal: %v", err)
			}
			if started.Summary.VMStatus != domain.VMStatusRunning {
				t.Fatalf("VMStatus = %q, want RUNNING", started.Summary.VMStatus)
			}
		})
	}
}

type failingDeleteIntentStore struct {
	sandbox     *domain.Sandbox
	updateErr   error
	updateCalls int
}

func (s *failingDeleteIntentStore) GetSandbox(context.Context, string) (*domain.Sandbox, error) {
	cp := *s.sandbox
	return &cp, nil
}

func (s *failingDeleteIntentStore) ListSandboxes(context.Context, domain.SandboxListOptions) (domain.SandboxListResult, error) {
	return domain.SandboxListResult{}, nil
}

func (s *failingDeleteIntentStore) UpdateSandbox(_ context.Context, sandbox *domain.Sandbox) error {
	s.updateCalls++
	if s.updateErr != nil {
		return s.updateErr
	}
	cp := *sandbox
	s.sandbox = &cp
	return nil
}

func (s *failingDeleteIntentStore) RemoveSandbox(context.Context, string) error {
	return nil
}

type noopRemovalRuntime struct{}

func (noopRemovalRuntime) StopSandboxVM(context.Context, *domain.Sandbox) error   { return nil }
func (noopRemovalRuntime) RemoveSandboxVM(context.Context, *domain.Sandbox) error { return nil }

func TestRemovalCoordinatorFailedDeletionIntentCommitDoesNotIssueSecondUpdate(t *testing.T) {
	sandboxRoot := t.TempDir()
	sandboxID := "sandbox-failed-intent"
	sandbox := &domain.Sandbox{
		Summary: domain.SandboxSummary{
			ID:            sandboxID,
			Driver:        driverpkg.RuntimeDriverDocker,
			VMStatus:      domain.VMStatusStopped,
			WorkspacePath: filepath.Join(sandboxRoot, sandboxID, "workspace"),
		},
	}
	storeErr := errors.New("db unavailable")
	store := &failingDeleteIntentStore{sandbox: sandbox, updateErr: storeErr}
	coordinator := &RemovalCoordinator{
		SandboxRoot: sandboxRoot,
		Store:       store,
		Runtime:     noopRemovalRuntime{},
		Locks:       NewLifecycleLocks(),
	}

	_, err := coordinator.Remove(context.Background(), sandboxID, false)
	if !errors.Is(err, storeErr) {
		t.Fatalf("Remove error = %v, want %v", err, storeErr)
	}
	if store.updateCalls != 1 {
		t.Fatalf("UpdateSandbox calls = %d, want 1 (rollback must not issue redundant second write)", store.updateCalls)
	}
	record, readErr := ReadOwnershipRecord(sandboxRoot, sandboxID)
	if readErr != nil {
		t.Fatalf("ReadOwnershipRecord: %v", readErr)
	}
	if record.LifecycleState != "active" {
		t.Fatalf("journal LifecycleState = %q, want active", record.LifecycleState)
	}
}

func TestLifecycleRefreshRunningLockedClearsStoppedRuntimeAndPublishesRequestedEvent(t *testing.T) {
	session := lifecycleTestSession("session-refresh-event", driverpkg.RuntimeDriverDocker, domain.VMStatusRunning)
	session.StoppedRuntime = &domain.StoppedRuntime{State: domain.StoppedRuntimeStateReleased}
	store := &fakeLifecycleStore{session: session}
	ensurer := &recordingWorkspaceEnsurer{}
	driver := &recordingSandboxDriver{startErr: errors.New("must not start")}
	notifier := &fakeLifecycleNotifier{}
	indexer := &fakeSandboxAccessIndexer{}
	lifecycle := &Lifecycle{
		Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
		Store:            store,
		WorkspaceEnsurer: ensurer,
		Driver:           driver,
		Notifier:         notifier,
		AccessIndexer:    indexer,
		Locks:            NewLifecycleLocks(),
	}

	refreshed, err := lifecycle.RefreshRunningLocked(context.Background(), session, RefreshOptions{
		EventType:    "sandbox.resumed",
		EventMessage: "sandbox resumed for project run",
	})
	if err != nil {
		t.Fatalf("RefreshRunningLocked returned error: %v", err)
	}
	if refreshed.StoppedRuntime != nil {
		t.Fatalf("StoppedRuntime = %#v, want nil", refreshed.StoppedRuntime)
	}
	if store.updated != 1 || store.events != 1 {
		t.Fatalf("store updated/events = %d/%d, want 1/1", store.updated, store.events)
	}
	if notifier.updated != 1 || notifier.dashboard != "sandbox_updated" || notifier.events != 1 {
		t.Fatalf("notifier = %#v, want updated=1 dashboard=sandbox_updated events=1", notifier)
	}
	if driver.calls != 0 || ensurer.calls != 1 || len(indexer.indexed) != 1 {
		t.Fatalf("driver/ensurer/indexed = %d/%d/%d, want 0/1/1", driver.calls, ensurer.calls, len(indexer.indexed))
	}
}

func TestLifecycleReclaimedWorkspaceRejectedWithoutMarkingFailed(t *testing.T) {
	newReclaimed := func(id, status string) *domain.Sandbox {
		s := lifecycleTestSession(id, driverpkg.RuntimeDriverDocker, status)
		s.WorkspaceReclamation = &domain.SandboxWorkspaceReclamation{
			State:       domain.SandboxWorkspaceReclamationStateReclaimed,
			CompletedAt: time.Now().UTC(),
		}
		return s
	}

	t.Run("Resume keeps STOPPED status", func(t *testing.T) {
		session := newReclaimed("session-reclaimed-resume", domain.VMStatusStopped)
		store := &fakeLifecycleStore{session: session}
		ensurer := &recordingWorkspaceEnsurer{}
		driver := &recordingSandboxDriver{}
		lifecycle := &Lifecycle{
			Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
			Store:            store,
			WorkspaceEnsurer: ensurer,
			Driver:           driver,
			Locks:            NewLifecycleLocks(),
		}

		_, err := lifecycle.Resume(context.Background(), session.Summary.ID, ResumeOptions{})
		if !errors.Is(err, domain.ErrFailedPrecondition) {
			t.Fatalf("Resume error = %v, want ErrFailedPrecondition", err)
		}
		if store.session.Summary.VMStatus != domain.VMStatusStopped {
			t.Fatalf("VMStatus = %q, want STOPPED", store.session.Summary.VMStatus)
		}
		if store.updated != 0 || ensurer.calls != 0 || driver.calls != 0 {
			t.Fatalf("unexpected side effects: updated=%d ensurer=%d driver=%d", store.updated, ensurer.calls, driver.calls)
		}
	})

	t.Run("EnsureProxyReady keeps STOPPED status", func(t *testing.T) {
		session := newReclaimed("session-reclaimed-proxy", domain.VMStatusStopped)
		store := &fakeLifecycleStore{
			session:    session,
			proxyState: domain.ProxyState{Enabled: true, HostPort: unusedTCPPort(t), GuestPort: 8888},
		}
		ensurer := &recordingWorkspaceEnsurer{}
		driver := &recordingSandboxDriver{}
		lifecycle := &Lifecycle{
			Config:           &appconfig.Config{SandboxRoot: t.TempDir(), SandboxStartTimeout: time.Second},
			Store:            store,
			WorkspaceEnsurer: ensurer,
			Driver:           driver,
			Locks:            NewLifecycleLocks(),
		}

		_, _, err := lifecycle.EnsureProxyReady(context.Background(), session.Summary.ID)
		if !errors.Is(err, domain.ErrFailedPrecondition) {
			t.Fatalf("EnsureProxyReady error = %v, want ErrFailedPrecondition", err)
		}
		if store.session.Summary.VMStatus != domain.VMStatusStopped {
			t.Fatalf("VMStatus = %q, want STOPPED", store.session.Summary.VMStatus)
		}
		if store.updated != 0 || ensurer.calls != 0 || driver.calls != 0 {
			t.Fatalf("unexpected side effects: updated=%d ensurer=%d driver=%d", store.updated, ensurer.calls, driver.calls)
		}
	})

	t.Run("RefreshRunningLocked keeps RUNNING status", func(t *testing.T) {
		session := newReclaimed("session-reclaimed-refresh", domain.VMStatusRunning)
		store := &fakeLifecycleStore{session: session}
		ensurer := &recordingWorkspaceEnsurer{}
		lifecycle := &Lifecycle{
			Config:           &appconfig.Config{SandboxRoot: t.TempDir()},
			Store:            store,
			WorkspaceEnsurer: ensurer,
			Locks:            NewLifecycleLocks(),
		}

		_, err := lifecycle.RefreshRunningLocked(context.Background(), session, RefreshOptions{})
		if !errors.Is(err, domain.ErrFailedPrecondition) {
			t.Fatalf("RefreshRunningLocked error = %v, want ErrFailedPrecondition", err)
		}
		if store.session.Summary.VMStatus != domain.VMStatusRunning {
			t.Fatalf("VMStatus = %q, want RUNNING", store.session.Summary.VMStatus)
		}
		if store.updated != 0 || ensurer.calls != 0 {
			t.Fatalf("unexpected side effects: updated=%d ensurer=%d", store.updated, ensurer.calls)
		}
	})
}

func TestLifecycleReconcileRuntimeStateSkipsWhenLockHeld(t *testing.T) {
	session := lifecycleTestSession("session-reconcile-locked", driverpkg.RuntimeDriverDocker, domain.VMStatusRunning)
	store := &syncLifecycleStore{session: session, vmState: domain.VMState{StartedAt: time.Now().UTC()}}
	locks := NewLifecycleLocks()
	lifecycle := &Lifecycle{
		Config:   &appconfig.Config{SandboxRoot: t.TempDir(), RuntimeDriver: driverpkg.RuntimeDriverDocker},
		Store:    store,
		Liveness: fakeRuntimeLiveness{alive: false, ok: true},
		Locks:    locks,
	}

	unlock := locks.Lock(session.Summary.ID)
	unlocked := false
	defer func() {
		if !unlocked {
			unlock()
		}
	}()

	done := make(chan struct{})
	var got *domain.Sandbox
	var err error
	go func() {
		defer close(done)
		got, err = lifecycle.ReconcileRuntimeState(context.Background(), session)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ReconcileRuntimeState blocked while lifecycle lock was held")
	}
	if err != nil {
		t.Fatalf("ReconcileRuntimeState returned error: %v", err)
	}
	if got.Summary.VMStatus != domain.VMStatusRunning || store.updated != 0 || store.events != 0 {
		t.Fatalf("locked reconcile mutated sandbox: got=%#v updated=%d events=%d", got, store.updated, store.events)
	}

	unlock()
	unlocked = true
	// After the lock is released, TryLock succeeds and cleans up map entries.
	gotAfter, err := lifecycle.ReconcileRuntimeState(context.Background(), session)
	if err != nil {
		t.Fatalf("ReconcileRuntimeState after unlock returned error: %v", err)
	}
	if gotAfter.Summary.VMStatus != domain.VMStatusStopped {
		t.Fatalf("VMStatus after unlock = %q, want STOPPED", gotAfter.Summary.VMStatus)
	}
	locks.mu.Lock()
	remaining := len(locks.locks)
	locks.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("lifecycle lock map leaked %d entries after TryLock release", remaining)
	}
}
