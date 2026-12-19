package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/google/uuid"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/execution"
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

// AgentEnvironmentPreparer prepares guest agent runtime configuration before
// starting a sandbox VM.
type AgentEnvironmentPreparer interface {
	PrepareSandboxAgentEnvironment(context.Context, *domain.Sandbox, execution.AgentConfig, *domain.AgentDefinition) error
	PrepareSandboxAgentEnvironmentFromTags(context.Context, *domain.Sandbox) error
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
	AgentPreparer    AgentEnvironmentPreparer
	Locks            *LifecycleLocks
	DetachedRuns     DetachedRunReader
}

// CheckResumable verifies that a sandbox is not pending deletion and that its
// runtime driver is compiled and valid before any resume side effects occur.
func (l Lifecycle) CheckResumable(sandbox *domain.Sandbox) error {
	if sandbox == nil {
		return fmt.Errorf("sandbox is being deleted")
	}
	sandboxRoot := ""
	defaultDriver := ""
	if l.Config != nil {
		sandboxRoot = l.Config.SandboxRoot
		defaultDriver = l.Config.RuntimeDriver
	}
	if DeletionPending(sandboxRoot, sandbox.Summary.ID) || sandbox.Summary.VMStatus == domain.VMStatusDeleting {
		return fmt.Errorf("sandbox %s is being deleted", sandbox.Summary.ID)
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

func (l Lifecycle) validateSandboxRuntime(session *domain.Sandbox) error {
	validator, ok := l.Driver.(SandboxRuntimeValidator)
	if !ok {
		return nil
	}
	return validator.ValidateSandboxRuntime(session)
}

func (l Lifecycle) ReconcileRuntimeState(ctx context.Context, session *domain.Sandbox) (*domain.Sandbox, error) {
	if session == nil || session.Summary.VMStatus != domain.VMStatusRunning {
		return session, nil
	}
	driver, err := driverpkg.ResolveSandboxRuntimeDriver(session.Summary.Driver, l.Config.RuntimeDriver)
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
	now := time.Now().UTC()
	vmState.StoppedAt = now
	vmState.LastError = ""
	vmState.BoxID = ""
	if err := l.Store.SaveVMState(session.Summary.ID, vmState); err != nil {
		return nil, err
	}
	session.Summary.VMStatus = domain.VMStatusStopped
	if err := l.Store.UpdateSandbox(ctx, session); err != nil {
		return nil, err
	}
	if l.TokenRevoker != nil {
		_ = l.TokenRevoker.RevokeLLMFacadeTokensForSandbox(ctx, session.Summary.ID)
	}
	if l.AccessRevoker != nil {
		l.AccessRevoker.RevokeSandbox(session.Summary.ID)
	}
	event := domain.SandboxEvent{
		ID:        uuid.NewString(),
		Type:      "sandbox.runtime_lost",
		Level:     "warn",
		Message:   "sandbox marked stopped after runtime became unreachable",
		CreatedAt: now,
	}
	_ = l.Store.AddEvent(ctx, session.Summary.ID, event)
	if l.Notifier != nil {
		l.Notifier.PublishSandboxUpdated(&session.Summary)
		l.Notifier.NotifyDashboard("sandbox_updated")
		l.Notifier.PublishEventAdded(session.Summary.ID, event)
	}
	return l.Store.GetSandbox(ctx, session.Summary.ID)
}

type stoppedRuntimeRecoveryStore interface {
	LifecycleStore
	ListSandboxes(context.Context, domain.SandboxListOptions) (domain.SandboxListResult, error)
}

func (l Lifecycle) RecoverStoppedRuntimeReleases(ctx context.Context) []string {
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

func (l Lifecycle) publishSandboxUpdated(summary *domain.SandboxSummary) {
	if l.Notifier == nil {
		return
	}
	l.Notifier.PublishSandboxUpdated(summary)
	l.Notifier.NotifyDashboard("sandbox_updated")
}

func (l Lifecycle) publishEventAdded(sessionID string, event domain.SandboxEvent) {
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
