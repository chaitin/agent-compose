package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/chaitin/agent-compose/pkg/cleanup"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// RetireStickySandbox stops a superseded sandbox if idle, or journals the stop
// for cleanup. Callers claim the retiring binding before invoking this method;
// they may install its replacement once the old stop is durable.
func (l *Lifecycle) RetireStickySandbox(ctx context.Context, sandboxID string) (StopOutcome, error) {
	unlock := l.Locks.Lock(sandboxID)
	defer unlock()
	sandbox, err := l.Store.GetSandbox(ctx, sandboxID)
	if errors.Is(err, os.ErrNotExist) {
		return StopOutcome{}, nil
	}
	if err != nil {
		return StopOutcome{}, err
	}
	outcome, err := l.StopIfIdleWhileLocked(ctx, sandbox)
	if !errors.Is(err, ErrSandboxInUse) {
		return outcome, err
	}
	if l.Config == nil || l.Config.SandboxRoot == "" {
		return StopOutcome{}, fmt.Errorf("sticky retirement sandbox root is required")
	}
	root := l.Config.SandboxRoot
	record, err := ReadOwnershipRecord(root, sandboxID)
	if errors.Is(err, os.ErrNotExist) {
		record = ownershipFromSandbox(root, sandbox)
	} else if err != nil {
		return StopOutcome{}, fmt.Errorf("load sticky sandbox ownership for deferred stop: %w", err)
	}
	if record.LifecycleState != "active" || sandbox.Summary.VMStatus == domain.VMStatusDeleting {
		return StopOutcome{}, fmt.Errorf("sandbox is being deleted")
	}
	vm, err := l.Store.GetVMState(sandboxID)
	if err != nil {
		return StopOutcome{}, fmt.Errorf("load sticky sandbox runtime for deferred stop: %w", err)
	}
	if record.StickyRetirementStart == nil || !record.StickyRetirementStart.Equal(vm.StartAttemptedAt) {
		record.StickyRetirementStart = &vm.StartAttemptedAt
		if err := WriteOwnershipRecord(root, record); err != nil {
			return StopOutcome{}, fmt.Errorf("persist deferred sticky sandbox stop: %w", err)
		}
	}
	return StopOutcome{}, nil
}

// StickyRetirementCleaner retries only journaled stops, not every unbound
// sandbox. It does not remove sandbox data or override its stopped-runtime policy.
type StickyRetirementCleaner struct {
	Lifecycle *Lifecycle
	OnStopped func(context.Context, *domain.Sandbox)
}

func (c StickyRetirementCleaner) Name() string { return "sticky-sandbox-retirement" }

func (c StickyRetirementCleaner) Clean(ctx context.Context, _ time.Time) (cleanup.Result, error) {
	if c.Lifecycle == nil || c.Lifecycle.Config == nil || c.Lifecycle.Config.SandboxRoot == "" {
		return cleanup.Result{}, fmt.Errorf("sticky retirement sandbox root is required")
	}
	records, warnings := ListOwnershipRecords(c.Lifecycle.Config.SandboxRoot)
	var result cleanup.Result
	var joined error
	for _, warning := range warnings {
		joined = errors.Join(joined, errors.New(warning))
	}
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return result, errors.Join(joined, err)
		}
		if record.StickyRetirementStart == nil || record.LifecycleState != "active" {
			continue
		}
		result.Matched++
		outcome, err := c.Lifecycle.finishStickyRetirement(ctx, record.SandboxID)
		if outcome.Changed() && c.OnStopped != nil {
			c.OnStopped(ctx, outcome.Sandbox)
		}
		switch {
		case errors.Is(err, ErrSandboxInUse):
			result.Skipped++
		case err != nil:
			result.Failed++
			joined = errors.Join(joined, fmt.Errorf("retire sticky sandbox %s: %w", record.SandboxID, err))
		default:
			result.Removed++ // the stop intent has been resolved
		}
	}
	return result, joined
}

func (l *Lifecycle) finishStickyRetirement(ctx context.Context, sandboxID string) (StopOutcome, error) {
	unlock := l.Locks.Lock(sandboxID)
	defer unlock()
	root := l.Config.SandboxRoot
	record, err := ReadOwnershipRecord(root, sandboxID)
	if errors.Is(err, os.ErrNotExist) {
		return StopOutcome{}, nil // sandbox was removed since the scan
	}
	if err != nil || record.StickyRetirementStart == nil || record.LifecycleState != "active" {
		return StopOutcome{}, err
	}
	sandbox, err := l.Store.GetSandbox(ctx, sandboxID)
	if err != nil {
		return StopOutcome{}, err
	}
	vm, err := l.Store.GetVMState(sandboxID)
	if err != nil {
		return StopOutcome{}, err
	}
	var outcome StopOutcome
	if record.StickyRetirementStart.Equal(vm.StartAttemptedAt) {
		outcome, err = l.StopIfIdleWhileLocked(ctx, sandbox)
		if err != nil {
			return outcome, err
		}
		// A successful runtime release may have changed the ownership record.
		record, err = ReadOwnershipRecord(root, sandboxID)
		if err != nil {
			return outcome, err
		}
	}
	// A later start attempt supersedes the intent; never stop its runtime.
	record.StickyRetirementStart = nil
	return outcome, WriteOwnershipRecord(root, record)
}
