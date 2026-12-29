package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/google/uuid"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

type StartOptions struct {
	// PrepareAgent prepares guest agent runtime configuration for a freshly
	// created sandbox before StartSandboxVM runs.
	PrepareAgent         func(context.Context, *domain.Sandbox) error
	CapsetIDs            []string // GuideWriter falls back to sandbox capset tags when empty
	WriteCapabilityGuide bool
	EventMessage         string // defaults to "sandbox started with <driver> driver using guest image <image>"
	// DeferAccessIndex defers AccessIndexer.IndexSandbox so callers can index
	// only after a subsequent step (such as a sticky binding CAS) succeeds.
	DeferAccessIndex bool
}

type ResumeOptions struct {
	// RestartIfRunning forces a runtime start even when the persisted VMStatus
	// is already RUNNING (used for unreachable proxy cold-recovery and explicit
	// ResumeSandbox RPCs). When false, an already RUNNING sandbox short-circuits.
	RestartIfRunning     bool
	CapsetIDs            []string // GuideWriter falls back to sandbox capset tags when empty
	WriteCapabilityGuide bool
	EventMessage         string // defaults to "sandbox resumed with <driver> driver using guest image <image>"
}

type RefreshOptions struct {
	CapsetIDs            []string // GuideWriter falls back to sandbox capset tags when empty
	WriteCapabilityGuide bool
	// EventType, when non-empty, persists and publishes a sandbox lifecycle
	// event together with sandbox-updated stream and dashboard notifications
	// after the refresh succeeds.
	EventType    string
	EventMessage string
}

type ResumeResult struct {
	Sandbox *domain.Sandbox
	Resumed bool
}

type provisionParams struct {
	freshCreate          bool
	startCtx             context.Context
	prepareAgent         func(context.Context, *domain.Sandbox) error
	capsetIDs            []string
	writeCapabilityGuide bool
	eventType            string
	eventMessage         string
	deferAccessIndex     bool
}

// sandboxLookupError classifies a failed sandbox lookup. The store reports a
// missing sandbox as a wrapped fs.ErrNotExist whose message embeds the absolute
// metadata path, and the Jupyter proxy route that consumes this error is exempt
// from daemon authentication. A missing sandbox therefore becomes a domain
// not-found naming only the id, which transports map to 404/NotFound; the cause
// is deliberately dropped rather than exposed.
func sandboxLookupError(id string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return domain.ResourceError(domain.ErrNotFound, "sandbox", id, "", nil)
	}
	return err
}

// proxyStateLookupError classifies a failed proxy-state read. A sandbox without
// persisted proxy state never had Jupyter enabled, so it is reported as that
// domain condition instead of a storage error that embeds the proxy-state path.
func proxyStateLookupError(id string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return jupyterNotEnabledError(id)
	}
	return err
}

// ErrJupyterNotEnabled reports that a sandbox has no enabled Jupyter proxy. The
// error carrying it names the session only, so a transport may return it to a
// client verbatim instead of echoing the readiness failure behind it.
var ErrJupyterNotEnabled = errors.New("jupyter is not enabled")

// jupyterNotEnabledError classifies the condition so transports can tell it apart
// from a readiness failure whose message is not safe to return, while keeping the
// message clients already match on.
func jupyterNotEnabledError(id string) error {
	return domain.ClassifyError(ErrJupyterNotEnabled, fmt.Sprintf("jupyter is not enabled for session %s", id), nil)
}

const markSandboxFailedTimeout = 5 * time.Second

// StartCreated locks sandbox, verifies it is not pending deletion, and runs
// workspace provisioning, agent preparation, capability guide publication,
// runtime startup, persistence, notifications, and optional access indexing for
// a newly created sandbox record.
func (l *Lifecycle) StartCreated(ctx context.Context, sandbox *domain.Sandbox, opts StartOptions) (*domain.Sandbox, error) {
	if sandbox == nil {
		return nil, fmt.Errorf("sandbox is required")
	}
	if l == nil || l.Store == nil {
		return nil, fmt.Errorf("sandbox store is required")
	}
	unlock := l.Lock(sandbox.Summary.ID)
	defer unlock()
	current, err := l.reloadLocked(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	sandbox = current
	if err := l.checkNotDeleting(sandbox); err != nil {
		return nil, err
	}
	eventMessage := opts.EventMessage
	if eventMessage == "" {
		eventMessage = "sandbox started with " + sandbox.Summary.Driver + " driver using guest image " + sandbox.Summary.GuestImage
	}
	return l.provisionAndStart(ctx, sandbox, provisionParams{
		freshCreate:          true,
		prepareAgent:         opts.PrepareAgent,
		capsetIDs:            opts.CapsetIDs,
		writeCapabilityGuide: opts.WriteCapabilityGuide,
		eventType:            "sandbox.created",
		eventMessage:         eventMessage,
		deferAccessIndex:     opts.DeferAccessIndex,
	})
}

// Resume locks sandboxID, loads its current persisted record, and resumes it
// via resumeCurrentLocked.
func (l *Lifecycle) Resume(ctx context.Context, sandboxID string, opts ResumeOptions) (ResumeResult, error) {
	if l == nil || l.Store == nil {
		return ResumeResult{}, fmt.Errorf("sandbox store is required")
	}
	unlock := l.Lock(sandboxID)
	defer unlock()
	session, err := l.Store.GetSandbox(ctx, sandboxID)
	if err != nil {
		return ResumeResult{}, sandboxLookupError(sandboxID, err)
	}
	return l.resumeCurrentLocked(ctx, ctx, session, opts, false)
}

// ResumeLocked resumes sandbox while the caller already owns its lifecycle lock.
func (l *Lifecycle) ResumeLocked(ctx context.Context, sandbox *domain.Sandbox, opts ResumeOptions) (ResumeResult, error) {
	if sandbox == nil {
		return ResumeResult{}, fmt.Errorf("sandbox is required")
	}
	if l == nil || l.Store == nil {
		return ResumeResult{}, fmt.Errorf("sandbox store is required")
	}
	current, err := l.reloadLocked(ctx, sandbox)
	if err != nil {
		return ResumeResult{}, err
	}
	return l.resumeCurrentLocked(ctx, ctx, current, opts, false)
}

// RefreshRunningLocked refreshes workspace mounts, capability guide files, and
// capability access indexing for an already RUNNING sandbox while the caller
// owns its lifecycle lock, clearing any stale StoppedRuntime marker and
// optionally persisting/publishing a lifecycle event when opts.EventType is
// non-empty. It never starts the VM, never mutates VMStatus, and never marks a
// live sandbox FAILED on workspace-ensure error.
func (l *Lifecycle) RefreshRunningLocked(ctx context.Context, sandbox *domain.Sandbox, opts RefreshOptions) (*domain.Sandbox, error) {
	if sandbox == nil {
		return nil, fmt.Errorf("sandbox is required")
	}
	if l == nil || l.Store == nil {
		return nil, fmt.Errorf("sandbox store is required")
	}
	current, err := l.reloadLocked(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	sandbox = current
	if err := l.CheckResumable(sandbox); err != nil {
		return nil, err
	}
	if sandbox.Summary.VMStatus != domain.VMStatusRunning {
		return nil, fmt.Errorf("%w: sandbox %s is %s, not running", domain.ErrFailedPrecondition, sandbox.Summary.ID, sandbox.Summary.VMStatus)
	}
	if domain.SandboxWorkspaceUnavailable(sandbox) {
		return nil, domain.ClassifyError(domain.ErrFailedPrecondition, "sandbox workspace was reclaimed and cannot be resumed", nil)
	}
	if l.WorkspaceEnsurer == nil {
		return nil, fmt.Errorf("workspace ensurer is not configured")
	}
	if err := l.WorkspaceEnsurer.Ensure(ctx, sandbox); err != nil {
		return nil, err
	}
	if opts.WriteCapabilityGuide && l.GuideWriter != nil {
		l.GuideWriter(ctx, sandbox, opts.CapsetIDs)
	}
	if sandbox.StoppedRuntime != nil {
		sandbox.StoppedRuntime = nil
		if err := l.Store.UpdateSandbox(ctx, sandbox); err != nil {
			return nil, err
		}
	}
	if opts.EventType != "" {
		l.publishSandboxUpdated(&sandbox.Summary)
		event := domain.SandboxEvent{
			ID:        uuid.NewString(),
			Type:      opts.EventType,
			Level:     "info",
			Message:   opts.EventMessage,
			CreatedAt: time.Now().UTC(),
		}
		_ = l.Store.AddEvent(ctx, sandbox.Summary.ID, event)
		l.publishEventAdded(sandbox.Summary.ID, event)
		reloaded, err := l.reloadLocked(ctx, sandbox)
		if err != nil {
			return nil, err
		}
		sandbox = reloaded
	}
	if l.AccessIndexer != nil {
		l.AccessIndexer.IndexSandbox(ctx, sandbox)
	}
	return sandbox, nil
}

func (l *Lifecycle) resumeCurrentLocked(ctx, startCtx context.Context, sandbox *domain.Sandbox, opts ResumeOptions, deletionChecked bool) (ResumeResult, error) {
	if deletionChecked {
		if err := l.checkResumableDriver(sandbox); err != nil {
			return ResumeResult{}, err
		}
	} else if err := l.CheckResumable(sandbox); err != nil {
		return ResumeResult{}, err
	}
	if sandbox.Summary.VMStatus == domain.VMStatusRunning && !opts.RestartIfRunning {
		return ResumeResult{Sandbox: sandbox, Resumed: false}, nil
	}
	eventMessage := opts.EventMessage
	if eventMessage == "" {
		eventMessage = "sandbox resumed with " + sandbox.Summary.Driver + " driver using guest image " + sandbox.Summary.GuestImage
	}
	loaded, err := l.provisionAndStart(ctx, sandbox, provisionParams{
		freshCreate:          false,
		startCtx:             startCtx,
		capsetIDs:            opts.CapsetIDs,
		writeCapabilityGuide: opts.WriteCapabilityGuide,
		eventType:            "sandbox.resumed",
		eventMessage:         eventMessage,
	})
	if err != nil {
		return ResumeResult{}, err
	}
	return ResumeResult{Sandbox: loaded, Resumed: true}, nil
}

// IndexSandboxAccess registers a running sandbox in the capability access
// resolver. Callers that start a sandbox with StartOptions.DeferAccessIndex
// call this only after their subsequent business step (such as a sticky CAS)
// has succeeded.
func (l *Lifecycle) IndexSandboxAccess(ctx context.Context, sandbox *domain.Sandbox) {
	if l != nil && l.AccessIndexer != nil && sandbox != nil {
		l.AccessIndexer.IndexSandbox(ctx, sandbox)
	}
}

func (l *Lifecycle) EnsureProxyReady(ctx context.Context, sessionID string) (*domain.Sandbox, domain.ProxyState, error) {
	if l == nil || l.Store == nil {
		return nil, domain.ProxyState{}, fmt.Errorf("sandbox store is required")
	}
	unlock := l.Lock(sessionID)
	defer unlock()
	session, err := l.Store.GetSandbox(ctx, sessionID)
	if err != nil {
		return nil, domain.ProxyState{}, sandboxLookupError(sessionID, err)
	}
	if err := l.checkNotDeleting(session); err != nil {
		return nil, domain.ProxyState{}, err
	}
	proxyState, err := l.Store.GetProxyState(session.Summary.ID)
	if err != nil {
		return nil, domain.ProxyState{}, proxyStateLookupError(session.Summary.ID, err)
	}
	if !proxyState.Enabled {
		return nil, domain.ProxyState{}, jupyterNotEnabledError(session.Summary.ID)
	}
	if session.Summary.VMStatus == domain.VMStatusRunning && JupyterTargetReachable(proxyState, 1500*time.Millisecond) {
		return session, proxyState, nil
	}
	startTimeout := time.Duration(0)
	if l.Config != nil {
		startTimeout = l.Config.SandboxStartTimeout
	}
	startCtx := ctx
	var cancel context.CancelFunc
	if startTimeout > 0 {
		startCtx, cancel = context.WithTimeout(ctx, startTimeout)
		defer cancel()
	}
	resumed, err := l.resumeCurrentLocked(ctx, startCtx, session, ResumeOptions{
		RestartIfRunning:     true,
		WriteCapabilityGuide: true,
	}, true)
	if err != nil {
		return nil, domain.ProxyState{}, err
	}
	proxyState, err = l.Store.GetProxyState(session.Summary.ID)
	if err != nil {
		return nil, domain.ProxyState{}, proxyStateLookupError(session.Summary.ID, err)
	}
	return resumed.Sandbox, proxyState, nil
}

func (l *Lifecycle) provisionAndStart(ctx context.Context, sandbox *domain.Sandbox, params provisionParams) (*domain.Sandbox, error) {
	if sandbox == nil {
		return nil, fmt.Errorf("sandbox is required")
	}
	if l == nil || l.Store == nil {
		return nil, fmt.Errorf("sandbox store is required")
	}
	transitionEvent := eventResume
	if params.freshCreate {
		transitionEvent = eventStart
	}
	if _, err := nextVMStatus(sandbox.Summary.VMStatus, transitionEvent); err != nil {
		return nil, err
	}
	// Pre-start admission guard: a sandbox whose workspace was already reclaimed
	// by retention policy is ineligible to resume and keeps its existing status
	// rather than transitioning to FAILED.
	if domain.SandboxWorkspaceUnavailable(sandbox) {
		return nil, domain.ClassifyError(domain.ErrFailedPrecondition, "sandbox workspace was reclaimed and cannot be resumed", nil)
	}
	startCtx := params.startCtx
	if startCtx == nil {
		startCtx = ctx
	}
	if l.WorkspaceEnsurer == nil {
		l.markSandboxFailed(ctx, sandbox)
		return nil, fmt.Errorf("workspace ensurer is not configured")
	}
	if err := l.WorkspaceEnsurer.Ensure(startCtx, sandbox); err != nil {
		l.markSandboxFailed(ctx, sandbox)
		return nil, err
	}

	if err := l.prepareAgentForStart(startCtx, sandbox, params); err != nil {
		l.markSandboxFailed(ctx, sandbox)
		return nil, err
	}

	if params.writeCapabilityGuide && l.GuideWriter != nil {
		l.GuideWriter(startCtx, sandbox, params.capsetIDs)
	}

	if l.Driver == nil {
		l.markSandboxFailed(ctx, sandbox)
		return nil, fmt.Errorf("sandbox driver is required")
	}
	if err := l.Driver.StartSandboxVM(startCtx, sandbox); err != nil {
		l.markSandboxFailed(ctx, sandbox)
		return nil, err
	}

	if err := transitionVMStatus(sandbox, transitionEvent); err != nil {
		return nil, err
	}
	sandbox.StoppedRuntime = nil
	if err := l.Store.UpdateSandbox(ctx, sandbox); err != nil {
		return nil, err
	}
	l.publishSandboxUpdated(&sandbox.Summary)
	event := domain.SandboxEvent{
		ID:        uuid.NewString(),
		Type:      params.eventType,
		Level:     "info",
		Message:   params.eventMessage,
		CreatedAt: time.Now().UTC(),
	}
	_ = l.Store.AddEvent(ctx, sandbox.Summary.ID, event)
	l.publishEventAdded(sandbox.Summary.ID, event)
	loaded, err := l.reloadLocked(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	if !params.deferAccessIndex && l.AccessIndexer != nil {
		l.AccessIndexer.IndexSandbox(ctx, loaded)
	}
	return loaded, nil
}

func (l *Lifecycle) prepareAgentForStart(ctx context.Context, sandbox *domain.Sandbox, params provisionParams) error {
	if params.freshCreate {
		if params.prepareAgent == nil {
			return nil
		}
		return params.prepareAgent(ctx, sandbox)
	}
	if l.PrepareAgentEnvironment == nil {
		return nil
	}
	vmState, err := l.Store.GetVMState(sandbox.Summary.ID)
	if err != nil {
		return err
	}
	if !vmState.StartedAt.IsZero() && !RuntimeReleaseIntentional(sandbox) {
		return nil
	}
	return l.PrepareAgentEnvironment(ctx, sandbox)
}

func (l *Lifecycle) markSandboxFailed(ctx context.Context, sandbox *domain.Sandbox) {
	if sandbox == nil {
		return
	}
	if err := transitionVMStatus(sandbox, eventFail); err != nil {
		return
	}
	if l == nil || l.Store == nil {
		return
	}
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markSandboxFailedTimeout)
	defer cancel()
	if err := l.Store.UpdateSandbox(failCtx, sandbox); err == nil {
		l.publishSandboxUpdated(&sandbox.Summary)
	}
}
