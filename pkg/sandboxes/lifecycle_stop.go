package sandboxes

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// StopOutcome describes the observable runtime transitions completed by a
// Lifecycle stop operation.
type StopOutcome struct {
	Sandbox         *domain.Sandbox
	DriverStopped   bool
	RuntimeReleased bool
	Preparation     StopPreparationResult
}

const defaultSandboxForceStopTimeout = 30 * time.Second

// Changed reports whether the driver was stopped or its private runtime was
// released by this operation.
func (o StopOutcome) Changed() bool {
	return o.DriverStopped || o.RuntimeReleased
}

// StopIfIdle is for automatic cleanup only. Check before initiating force
// stop, since that already cancels running guest processes.
func (l *Lifecycle) StopIfIdle(ctx context.Context, session *domain.Sandbox) (StopOutcome, error) {
	if session == nil {
		return StopOutcome{}, fmt.Errorf("sandbox is required")
	}
	if l == nil {
		return StopOutcome{}, fmt.Errorf("sandbox lifecycle is required")
	}
	unlock := l.Lock(session.Summary.ID)
	defer unlock()
	return l.StopIfIdleWhileLocked(ctx, session)
}

// StopIfIdleWhileLocked requires the caller to hold the sandbox lifecycle lock.
func (l *Lifecycle) StopIfIdleWhileLocked(ctx context.Context, session *domain.Sandbox) (StopOutcome, error) {
	if session == nil {
		return StopOutcome{}, fmt.Errorf("sandbox is required")
	}
	if l == nil {
		return StopOutcome{}, fmt.Errorf("sandbox lifecycle is required")
	}
	id := session.Summary.ID
	if l.Locks.InUse(id) {
		return StopOutcome{}, ErrSandboxInUse
	}
	if l.DetachedRuns != nil {
		active, err := l.DetachedRuns.HasLiveDetachedProjectRun(ctx, id)
		if err != nil {
			return StopOutcome{}, err
		}
		if active {
			return StopOutcome{}, ErrSandboxInUse
		}
	}
	return l.StopLoadedWhileLocked(ctx, session)
}

// StopLoaded serializes and performs the complete stop lifecycle for a loaded
// sandbox, including policy application, persistence, events, and access
// revocation.
func (l *Lifecycle) StopLoaded(ctx context.Context, session *domain.Sandbox) (StopOutcome, error) {
	return l.StopLoadedWithOptions(ctx, session, StopOptions{Mode: StopModeForce})
}

func (l *Lifecycle) StopLoadedWithOptions(ctx context.Context, session *domain.Sandbox, options StopOptions) (StopOutcome, error) {
	if session == nil {
		return StopOutcome{}, fmt.Errorf("sandbox is required")
	}
	if l == nil {
		return StopOutcome{}, fmt.Errorf("sandbox store is required")
	}
	finalizer, canFinalize := l.Driver.(SandboxStopFinalizer)
	stopAcquired := false
	defer func() {
		if stopAcquired && canFinalize {
			finalizer.FinishSandboxStop(session)
		}
	}()
	preparation := StopPreparationResult{Outcome: StopPreparationSkipped}
	stopCtx := ctx
	if options.Mode == StopModeGraceful {
		prepared, err := l.prepareSandboxStop(ctx, session, options.GracePeriod)
		if err != nil {
			return StopOutcome{}, err
		}
		preparation = prepared
		stopAcquired = true
		// Graceful preparation is request-scoped, but runtime containment must
		// complete even when that request is cancelled. Keep the request's
		// values for logging/tracing while removing its cancellation and
		// deadline, then apply the daemon-owned stop timeout.
		stopTimeout := defaultSandboxForceStopTimeout
		if l.Config != nil && l.Config.SandboxStopTimeout > 0 {
			stopTimeout = l.Config.SandboxStopTimeout
		}
		runtimeDriver := session.Summary.Driver
		if runtimeDriver == "" && l.Config != nil {
			runtimeDriver = l.Config.RuntimeDriver
		}
		stopTimeout = driverpkg.SandboxStopContextTimeout(runtimeDriver, stopTimeout)
		var cancel context.CancelFunc
		stopCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
		defer cancel()
	} else if initiator, ok := l.Driver.(SandboxForceStopInitiator); ok {
		// Exec handlers hold the same lifecycle lock while guest work is active.
		// Cancellation must therefore start before waiting for that lock; the
		// locked stop path remains the boundary that waits and stops the runtime.
		if err := initiator.BeginSandboxForceStop(session); err != nil {
			return StopOutcome{}, err
		}
		stopAcquired = true
	} else {
		stopAcquired = true
	}
	unlock := l.Lock(session.Summary.ID)
	defer unlock()
	outcome, err := l.stopLoadedWhileLocked(stopCtx, session)
	outcome.Preparation = preparation
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return outcome, err
}

func (l *Lifecycle) prepareSandboxStop(ctx context.Context, session *domain.Sandbox, gracePeriod time.Duration) (StopPreparationResult, error) {
	preparer, ok := l.Driver.(SandboxStopPreparer)
	if !ok {
		return StopPreparationResult{}, domain.ClassifyError(domain.ErrUnsupported, "sandbox driver does not support graceful stop", nil)
	}
	if l.Store == nil {
		return StopPreparationResult{}, fmt.Errorf("sandbox store is required")
	}
	if gracePeriod <= 0 && l.Config != nil {
		gracePeriod = l.Config.SandboxGracefulStopTimeout
	}
	if gracePeriod <= 0 {
		gracePeriod = 10 * time.Second
	}
	vmState, err := l.Store.GetVMState(session.Summary.ID)
	if err != nil {
		return StopPreparationResult{}, fmt.Errorf("load sandbox VM state before graceful stop: %w", err)
	}
	return preparer.PrepareSandboxStop(ctx, session, vmState, gracePeriod)
}

// StopLoadedWhileLocked performs the complete stop lifecycle while the caller
// owns the sandbox lifecycle lock. Callers should normally use StopLoaded.
func (l *Lifecycle) StopLoadedWhileLocked(ctx context.Context, session *domain.Sandbox) (StopOutcome, error) {
	if session == nil {
		return StopOutcome{}, fmt.Errorf("sandbox is required")
	}
	if l == nil {
		return StopOutcome{}, fmt.Errorf("sandbox store is required")
	}
	if initiator, ok := l.Driver.(SandboxForceStopInitiator); ok {
		if err := initiator.BeginSandboxForceStop(session); err != nil {
			return StopOutcome{}, err
		}
	}
	if finalizer, ok := l.Driver.(SandboxStopFinalizer); ok {
		defer finalizer.FinishSandboxStop(session)
	}
	return l.stopLoadedWhileLocked(ctx, session)
}

func (l *Lifecycle) stopLoadedWhileLocked(ctx context.Context, session *domain.Sandbox) (StopOutcome, error) {
	if l == nil || l.Store == nil {
		return StopOutcome{}, fmt.Errorf("sandbox store is required")
	}
	current, err := l.reloadLocked(ctx, session)
	if err != nil {
		return StopOutcome{}, err
	}
	session = current
	if err := l.checkNotDeleting(session); err != nil {
		return StopOutcome{}, err
	}
	result, stopErr := StopSandboxRuntime(ctx, StopSandboxRuntimeDeps{SandboxRoot: l.sandboxRoot(), Store: l.Store, Driver: l.Driver}, session)
	if result.Stopped || result.Released {
		l.publishSandboxUpdated(&session.Summary)
	}
	for _, event := range result.RuntimeEvents {
		l.publishEventAdded(session.Summary.ID, event)
	}
	if result.Stopped {
		event := domain.SandboxEvent{
			ID:        uuid.NewString(),
			Type:      "sandbox.stopped",
			Level:     "info",
			Message:   SandboxStoppedEventMessage(session, result),
			CreatedAt: time.Now().UTC(),
		}
		_ = l.Store.AddEvent(ctx, session.Summary.ID, event)
		l.publishEventAdded(session.Summary.ID, event)
	}
	outcome := StopOutcome{
		Sandbox:         session,
		DriverStopped:   result.Stopped,
		RuntimeReleased: result.Released,
	}
	if session.Summary.VMStatus == domain.VMStatusStopped && l.AccessRevoker != nil {
		l.AccessRevoker.RevokeSandbox(session.Summary.ID)
	}
	if stopErr != nil {
		return outcome, stopErr
	}
	loaded, err := l.Store.GetSandbox(ctx, session.Summary.ID)
	if err != nil {
		return StopOutcome{}, err
	}
	outcome.Sandbox = loaded
	return outcome, nil
}
