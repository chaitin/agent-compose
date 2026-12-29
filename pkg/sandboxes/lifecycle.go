package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/workspaces"
)

type LifecycleStore interface {
	GetSandbox(context.Context, string) (*domain.Sandbox, error)
	UpdateSandbox(context.Context, *domain.Sandbox) error
	GetVMState(string) (domain.VMState, error)
	SaveVMState(string, domain.VMState) error
	GetProxyState(string) (domain.ProxyState, error)
	AddEvent(context.Context, string, domain.SandboxEvent) error
}

type SandboxDriver interface {
	StartSandboxVM(context.Context, *domain.Sandbox) error
	StopSandboxVM(context.Context, *domain.Sandbox) error
}

type SandboxStopPreparer interface {
	PrepareSandboxStop(context.Context, *domain.Sandbox, domain.VMState, time.Duration) (StopPreparationResult, error)
}

type SandboxForceStopInitiator interface {
	BeginSandboxForceStop(*domain.Sandbox) error
}

type SandboxStopFinalizer interface {
	FinishSandboxStop(*domain.Sandbox)
}

type SandboxRuntimeValidator interface {
	ValidateSandboxRuntime(*domain.Sandbox) error
}

type RuntimeLivenessProvider interface {
	IsSandboxAlive(context.Context, string, *domain.Sandbox, domain.VMState) (bool, bool, error)
}

type FacadeTokenRevoker interface {
	RevokeLLMFacadeTokensForSandbox(context.Context, string) error
}

// SandboxAccessRevoker withdraws in-memory access associated with a sandbox
// after its runtime has stopped or become unreachable.
type SandboxAccessRevoker interface {
	RevokeSandbox(string)
}

// SandboxAccessIndexer registers a running sandbox's base capability token for
// in-memory capability access enforcement.
type SandboxAccessIndexer interface {
	IndexSandbox(context.Context, *domain.Sandbox)
}

type LifecycleNotifier interface {
	PublishSandboxUpdated(*domain.SandboxSummary)
	PublishEventAdded(string, domain.SandboxEvent)
	NotifyDashboard(string)
}

type CapabilityGuideWriter func(context.Context, *domain.Sandbox, []string)

type DetachedRunReader interface {
	HasLiveDetachedProjectRun(context.Context, string) (bool, error)
}

type Lifecycle struct {
	Config           *appconfig.Config
	Store            LifecycleStore
	WorkspaceEnsurer workspaces.WorkspaceEnsurer
	Driver           SandboxDriver
	Liveness         RuntimeLivenessProvider
	TokenRevoker     FacadeTokenRevoker
	AccessRevoker    SandboxAccessRevoker
	AccessIndexer    SandboxAccessIndexer
	Notifier         LifecycleNotifier
	GuideWriter      CapabilityGuideWriter
	// PrepareAgentEnvironment prepares guest agent runtime configuration from
	// persisted sandbox tags before resuming an unstarted or runtime-released
	// sandbox.
	PrepareAgentEnvironment func(context.Context, *domain.Sandbox) error
	Locks                   *LifecycleLocks
	DetachedRuns            DetachedRunReader
}

// Lock acquires the per-sandbox lifecycle lock and returns its unlock function.
// It is nil-safe on both l and l.Locks.
func (l *Lifecycle) Lock(sandboxID string) func() {
	if l == nil {
		return func() {}
	}
	return l.Locks.Lock(sandboxID)
}

// TryLock attempts to acquire the per-sandbox lifecycle lock without blocking.
// It is nil-safe on both l and l.Locks.
func (l *Lifecycle) TryLock(sandboxID string) (func(), bool) {
	if l == nil {
		return func() {}, true
	}
	return l.Locks.TryLock(sandboxID)
}

// TrackExecution records an active execution reference for sandboxID on
// l.Locks. It is nil-safe on both l and l.Locks.
func (l *Lifecycle) TrackExecution(ctx context.Context, sandboxID string) {
	if l == nil {
		return
	}
	l.Locks.TrackExecution(ctx, sandboxID)
}

func (l *Lifecycle) sandboxRoot() string {
	if l == nil || l.Config == nil {
		return ""
	}
	return strings.TrimSpace(l.Config.SandboxRoot)
}

func (l *Lifecycle) deletionPending(sandboxID string) bool {
	sandboxRoot := l.sandboxRoot()
	if sandboxRoot == "" {
		return false
	}
	return DeletionPending(sandboxRoot, sandboxID)
}

func (l *Lifecycle) checkNotDeleting(sandbox *domain.Sandbox) error {
	if sandbox == nil {
		return fmt.Errorf("sandbox is required")
	}
	if l.deletionPending(sandbox.Summary.ID) || sandbox.Summary.VMStatus == domain.VMStatusDeleting {
		return sandboxDeletingError(sandbox.Summary.ID)
	}
	return nil
}

func (l *Lifecycle) reloadLocked(ctx context.Context, sandbox *domain.Sandbox) (*domain.Sandbox, error) {
	current, err := l.Store.GetSandbox(ctx, sandbox.Summary.ID)
	if err != nil {
		return nil, err
	}
	domain.RestoreSandboxTransientFields(current, sandbox)
	return current, nil
}

func sandboxDeletingError(sandboxID string) error {
	if strings.TrimSpace(sandboxID) == "" {
		return domain.ClassifyError(domain.ErrConflict, "sandbox is being deleted", nil)
	}
	return domain.ClassifyError(domain.ErrConflict, fmt.Sprintf("sandbox %s is being deleted", sandboxID), nil)
}

// CheckResumable verifies that a sandbox is not pending deletion and that its
// runtime driver is compiled and valid before any resume side effects occur.
func (l *Lifecycle) CheckResumable(sandbox *domain.Sandbox) error {
	if sandbox == nil {
		return fmt.Errorf("sandbox is required")
	}
	if l == nil {
		return fmt.Errorf("sandbox lifecycle is required")
	}
	if err := l.checkNotDeleting(sandbox); err != nil {
		return err
	}
	return l.checkResumableDriver(sandbox)
}

func (l *Lifecycle) checkResumableDriver(sandbox *domain.Sandbox) error {
	defaultDriver := ""
	if l.Config != nil {
		defaultDriver = l.Config.RuntimeDriver
	}
	driver, err := driverpkg.ResolveSandboxRuntimeDriver(sandbox.Summary.Driver, defaultDriver)
	if err != nil {
		return err
	}
	if err := driverpkg.ValidateCompiledRuntimeDriver(driver); err != nil {
		if errors.Is(err, driverpkg.ErrRuntimeDriverNotCompiled) {
			return domain.ClassifyError(domain.ErrUnsupported, "", err)
		}
		return err
	}
	return l.validateSandboxRuntime(sandbox)
}

func (l *Lifecycle) validateSandboxRuntime(session *domain.Sandbox) error {
	validator, ok := l.Driver.(SandboxRuntimeValidator)
	if !ok {
		return nil
	}
	return validator.ValidateSandboxRuntime(session)
}

const stalePendingSandboxLastError = "sandbox startup interrupted before runtime reached running state"

func (l *Lifecycle) ReconcilePendingSandbox(ctx context.Context, session *domain.Sandbox, startedAt time.Time) (*domain.Sandbox, error) {
	if session == nil || session.Summary.VMStatus != domain.VMStatusPending {
		return session, nil
	}
	if !session.Summary.CreatedAt.Before(startedAt) {
		return session, nil
	}
	if l == nil || l.Store == nil {
		return nil, fmt.Errorf("sandbox store is required")
	}
	if l.Locks != nil {
		unlock := l.Lock(session.Summary.ID)
		defer unlock()
		current, err := l.Store.GetSandbox(ctx, session.Summary.ID)
		if err != nil {
			return nil, err
		}
		if current.Summary.VMStatus != domain.VMStatusPending || !current.Summary.CreatedAt.Before(startedAt) {
			return current, nil
		}
		session = current
	}
	if l.deletionPending(session.Summary.ID) {
		return session, nil
	}
	vmState, err := l.Store.GetVMState(session.Summary.ID)
	if err != nil {
		return nil, err
	}
	if !vmState.StartedAt.IsZero() {
		return session, nil
	}
	if _, err := nextVMStatus(session.Summary.VMStatus, eventFail); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	vmState.StoppedAt = now
	vmState.BoxID = ""
	if strings.TrimSpace(vmState.LastError) == "" {
		vmState.LastError = stalePendingSandboxLastError
	}
	if err := l.Store.SaveVMState(session.Summary.ID, vmState); err != nil {
		return nil, err
	}
	if err := transitionVMStatus(session, eventFail); err != nil {
		return nil, err
	}
	if err := l.Store.UpdateSandbox(ctx, session); err != nil {
		return nil, err
	}
	l.publishSandboxUpdated(&session.Summary)
	event := domain.SandboxEvent{
		ID:        uuid.NewString(),
		Type:      "sandbox.startup_interrupted",
		Level:     "warn",
		Message:   "sandbox marked failed after a previous startup was interrupted before the VM became ready",
		CreatedAt: now,
	}
	_ = l.Store.AddEvent(ctx, session.Summary.ID, event)
	l.publishEventAdded(session.Summary.ID, event)
	return l.Store.GetSandbox(ctx, session.Summary.ID)
}

func (l *Lifecycle) ReconcileRuntimeState(ctx context.Context, session *domain.Sandbox) (*domain.Sandbox, error) {
	if session == nil || session.Summary.VMStatus != domain.VMStatusRunning {
		return session, nil
	}
	if l == nil || l.Store == nil {
		return nil, fmt.Errorf("sandbox store is required")
	}
	defaultDriver := ""
	if l.Config != nil {
		defaultDriver = l.Config.RuntimeDriver
	}
	driver, err := driverpkg.ResolveSandboxRuntimeDriver(session.Summary.Driver, defaultDriver)
	if err != nil {
		return nil, err
	}
	if driver == driverpkg.RuntimeDriverMicrosandbox {
		proxyState, err := l.Store.GetProxyState(session.Summary.ID)
		if err != nil {
			return nil, err
		}
		if proxyState.Enabled && JupyterTargetReachable(proxyState, 250*time.Millisecond) {
			return session, nil
		}
	}
	if l.Liveness == nil {
		return session, nil
	}
	vmState, err := l.Store.GetVMState(session.Summary.ID)
	if err != nil {
		return nil, err
	}
	alive, ok, err := l.Liveness.IsSandboxAlive(ctx, driver, session, vmState)
	if err != nil {
		return nil, err
	}
	if !ok || alive {
		return session, nil
	}
	unlock, locked := l.TryLock(session.Summary.ID)
	if !locked {
		// Another lifecycle transition or long-running exec/attach holds this
		// sandbox's lock. Skip opportunistic reconciliation so list/get/stop
		// callers (including stop's pre-lock force-stop cancellation) are never
		// blocked behind an active exec.
		return session, nil
	}
	defer unlock()

	current, err := l.Store.GetSandbox(ctx, session.Summary.ID)
	if err != nil {
		return nil, err
	}
	if current.Summary.VMStatus != domain.VMStatusRunning {
		return current, nil
	}
	if l.deletionPending(current.Summary.ID) {
		return current, nil
	}
	currentVMState, err := l.Store.GetVMState(current.Summary.ID)
	if err != nil {
		return nil, err
	}
	if !currentVMState.StartedAt.Equal(vmState.StartedAt) {
		return current, nil
	}
	if _, err := nextVMStatus(current.Summary.VMStatus, eventRuntimeLost); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	currentVMState.StoppedAt = now
	currentVMState.LastError = ""
	currentVMState.BoxID = ""
	if err := l.Store.SaveVMState(current.Summary.ID, currentVMState); err != nil {
		return nil, err
	}
	if err := transitionVMStatus(current, eventRuntimeLost); err != nil {
		return nil, err
	}
	if err := l.Store.UpdateSandbox(ctx, current); err != nil {
		return nil, err
	}
	if l.TokenRevoker != nil {
		_ = l.TokenRevoker.RevokeLLMFacadeTokensForSandbox(ctx, current.Summary.ID)
	}
	if l.AccessRevoker != nil {
		l.AccessRevoker.RevokeSandbox(current.Summary.ID)
	}
	event := domain.SandboxEvent{
		ID:        uuid.NewString(),
		Type:      "sandbox.runtime_lost",
		Level:     "warn",
		Message:   "sandbox marked stopped after runtime became unreachable",
		CreatedAt: now,
	}
	_ = l.Store.AddEvent(ctx, current.Summary.ID, event)
	l.publishSandboxUpdated(&current.Summary)
	l.publishEventAdded(current.Summary.ID, event)
	return l.Store.GetSandbox(ctx, current.Summary.ID)
}

type stoppedRuntimeRecoveryStore interface {
	LifecycleStore
	ListSandboxes(context.Context, domain.SandboxListOptions) (domain.SandboxListResult, error)
}

func (l *Lifecycle) RecoverStoppedRuntimeReleases(ctx context.Context) []string {
	store, ok := l.Store.(stoppedRuntimeRecoveryStore)
	if !ok {
		return []string{"stopped runtime recovery store does not support sandbox listing"}
	}
	listed, err := store.ListSandboxes(ctx, domain.SandboxListOptions{Limit: 1 << 30})
	if err != nil {
		return []string{fmt.Sprintf("list sandboxes for stopped runtime recovery: %v", err)}
	}
	var warnings []string
	for _, sandbox := range listed.Sandboxes {
		state := EffectiveStoppedRuntimeState(sandbox)
		if EffectiveStoppedRuntimePolicy(sandbox) != domain.StoppedRuntimePolicyRemove ||
			(state != domain.StoppedRuntimeStateReleasePending && state != domain.StoppedRuntimeStateReleased) {
			continue
		}
		if _, err := l.StopLoaded(ctx, sandbox); err != nil {
			warnings = append(warnings, fmt.Sprintf("recover stopped runtime release %s: %v", sandbox.Summary.ID, err))
		}
	}
	return warnings
}

func (l *Lifecycle) publishSandboxUpdated(summary *domain.SandboxSummary) {
	if l.Notifier == nil {
		return
	}
	l.Notifier.PublishSandboxUpdated(summary)
	l.Notifier.NotifyDashboard("sandbox_updated")
}

func (l *Lifecycle) publishEventAdded(sessionID string, event domain.SandboxEvent) {
	if l.Notifier != nil {
		l.Notifier.PublishEventAdded(sessionID, event)
	}
}

func JupyterTargetReachable(proxyState domain.ProxyState, timeout time.Duration) bool {
	_, port := driverpkg.JupyterConnectTarget(proxyState)
	if port <= 0 {
		return false
	}
	conn, err := net.DialTimeout("tcp", driverpkg.JupyterConnectAddress(proxyState), timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
