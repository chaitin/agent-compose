package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

var (
	ErrSandboxRunning   = errors.New("sandbox is running")
	ErrSandboxInUse     = errors.New("sandbox is used by an active project run")
	ErrOwnershipUnknown = errors.New("sandbox ownership is unknown")
	ErrUnsafeResidue    = errors.New("runtime residue is unsafe to remove")
)

type RemovalStore interface {
	GetSandbox(context.Context, string) (*domain.Sandbox, error)
	ListSandboxes(context.Context, domain.SandboxListOptions) (domain.SandboxListResult, error)
	UpdateSandbox(context.Context, *domain.Sandbox) error
	RemoveSandbox(context.Context, string) error
}

type RemovalRuntime interface {
	StopSandboxVM(context.Context, *domain.Sandbox) error
	RemoveSandboxVM(context.Context, *domain.Sandbox) error
}

type SandboxAccessoryReleaser interface {
	ReleaseSandboxResources(context.Context, string) error
}

type SandboxOwnershipTarget struct {
	ProjectID string
	AgentName string
}

type SandboxOwnershipTargetResolver interface {
	ResolveSandboxTargets(context.Context, []*domain.Sandbox) (map[string]SandboxOwnershipTarget, error)
}

// SandboxActiveRunReader reports the project runs that still own a sandbox: a
// run in pending or running state, or one whose completion is staged but not
// finalized. Removing the sandbox under such a run strands the run on a missing
// runtime, so removal refuses until the run reaches a terminal outcome.
type SandboxActiveRunReader interface {
	ActiveProjectRunsForSandbox(context.Context, string) ([]string, error)
}

type RuntimeResidue struct {
	Driver         string
	RuntimeID      string
	SandboxID      string
	UpdatedAt      time.Time
	OwnershipValid bool
	Removable      bool
	BlockedReasons []string
	OwnedPaths     []string
}

type RuntimeResidueManager interface {
	ListRuntimeResidues(context.Context) ([]RuntimeResidue, []string, error)
	RemoveRuntimeResidue(context.Context, RuntimeResidue) error
}

type RemovalResult struct {
	SandboxID string
	Stopped   bool
	Removed   bool
	// InterruptedRunIDs names the active project runs a forced removal cut off.
	InterruptedRunIDs []string
}

type PruneCandidateKind string

const (
	PruneCandidateSandboxRecord  PruneCandidateKind = "sandbox-record"
	PruneCandidateRuntimeResidue PruneCandidateKind = "runtime-residue"
)

type PruneRequest struct {
	ProjectID      string
	Statuses       []string
	AgentName      string
	Driver         string
	OlderThan      time.Duration
	IncludeOrphans bool
	Force          bool
}

type PruneCandidate struct {
	Kind           PruneCandidateKind
	SandboxID      string
	ProjectID      string
	AgentName      string
	Driver         string
	Status         string
	RuntimeID      string
	UpdatedAt      time.Time
	Removable      bool
	BlockedReasons []string
	residue        *RuntimeResidue
}

type PruneResult struct {
	DryRun   bool
	Matched  []PruneCandidate
	Removed  []string
	Skipped  []PruneCandidate
	Warnings []string
}

type RemovalCoordinator struct {
	SandboxRoot   string
	Store         RemovalStore
	Runtime       RemovalRuntime
	Accessories   SandboxAccessoryReleaser
	AccessRevoker SandboxAccessRevoker
	Targets       SandboxOwnershipTargetResolver
	Residues      RuntimeResidueManager
	// ActiveRuns gates removal on project runs that still use the sandbox. A
	// daemon always wires it; it stays optional so isolated unit tests and
	// non-run compositions do not have to model run state.
	ActiveRuns SandboxActiveRunReader
	Locks      *LifecycleLocks
	Now        func() time.Time
	// StatusObserver receives a sandbox summary after a lifecycle status
	// change such as the deletion intent or a rollback. It must not block.
	StatusObserver func(*domain.SandboxSummary)
	// RemovedObserver receives the last summary after the sandbox record and
	// lifecycle journal have been removed. It must not block.
	RemovedObserver func(*domain.SandboxSummary)

	locks LifecycleLocks
}

func (c *RemovalCoordinator) Remove(ctx context.Context, sandboxID string, force bool) (RemovalResult, error) {
	return c.remove(ctx, sandboxID, force, "")
}

// RemoveForTerminalRun removes a sandbox whose owning project run has already
// reached a terminal outcome. Completion cleanup runs before the run row is
// finalized, so runID still reads as running while this removal happens. The
// caller's terminal transition is the confirmation for that one run only: the
// guard still refuses while any other project run remains active on the
// sandbox, because deleting it would strand that run's runtime.
func (c *RemovalCoordinator) RemoveForTerminalRun(ctx context.Context, sandboxID, runID string) (RemovalResult, error) {
	return c.remove(ctx, sandboxID, true, runID)
}

// remove is the single removal flow. force stops a running runtime and
// interrupts active project runs (reporting them in the result). terminalRunID
// names the run being finalized by a confirmed post-run cleanup; that run is
// excluded from the guard, while any other active run still blocks removal.
// force does not waive the guard for a journal-only intent the sandbox metadata
// never adopted: that intent is rolled back instead of removing a runtime under
// a run that started while the deletion was not yet committed.
func (c *RemovalCoordinator) remove(ctx context.Context, sandboxID string, force bool, terminalRunID string) (RemovalResult, error) {
	if c == nil || c.Store == nil || c.Runtime == nil {
		return RemovalResult{}, fmt.Errorf("sandbox removal coordinator is not configured")
	}
	sandboxID = strings.TrimSpace(sandboxID)
	terminalRunID = strings.TrimSpace(terminalRunID)
	unlock := c.lock(sandboxID)
	defer unlock()

	record, recordErr := ReadOwnershipRecord(c.SandboxRoot, sandboxID)
	sandbox, sandboxErr := c.Store.GetSandbox(ctx, sandboxID)
	recordMissing := false
	if recordErr != nil {
		if !os.IsNotExist(recordErr) {
			return RemovalResult{}, fmt.Errorf("%w: sandbox %s lifecycle record is invalid: %w", ErrOwnershipUnknown, sandboxID, recordErr)
		}
		if sandboxErr != nil {
			return RemovalResult{}, fmt.Errorf("%w: sandbox %s has neither record nor metadata", ErrOwnershipUnknown, sandboxID)
		}
		recordMissing = true
		record = ownershipFromSandbox(c.SandboxRoot, sandbox)
	}
	// A deletion intent is durable only once the sandbox metadata carries it as
	// well. The journal is written first, so a crash - or a failed metadata
	// write - between the two writes leaves a journal-only intent. Run startup
	// honors the journal, but removal must not depend on that alone to protect a
	// run: the intent was never committed, so it has to re-earn the active-run
	// guard instead of being forced through by recovery (#918).
	deletingIntent := record.LifecycleState == "deleting"
	committedIntent := deletingIntent && sandboxErr == nil && sandbox.Summary.VMStatus == domain.VMStatusDeleting
	revalidateIntent := deletingIntent && !committedIntent && sandboxErr == nil
	var interruptedRunIDs []string
	if !deletingIntent || revalidateIntent {
		if sandboxErr != nil {
			return RemovalResult{}, fmt.Errorf("%w: sandbox %s metadata is unavailable", ErrOwnershipUnknown, sandboxID)
		}
		// The run guard must run before the deletion intent is persisted: a
		// rejected removal leaves the sandbox exactly as it was, including its
		// lifecycle record.
		if terminalRunID != "" && c.Locks.InUse(sandboxID) {
			return RemovalResult{}, ErrSandboxInUse
		}
		if c.ActiveRuns != nil {
			activeRuns, err := c.ActiveRuns.ActiveProjectRunsForSandbox(ctx, sandboxID)
			if err != nil {
				return RemovalResult{}, fmt.Errorf("list active project runs for sandbox %s: %w", sandboxID, err)
			}
			if terminalRunID != "" {
				remaining := make([]string, 0, len(activeRuns))
				for _, activeRunID := range activeRuns {
					if activeRunID != terminalRunID {
						remaining = append(remaining, activeRunID)
					}
				}
				activeRuns = remaining
			}
			// A terminal cleanup may confirm the removal of its own run only;
			// unlike a forced operator removal it never interrupts other runs.
			// A revalidated journal-only intent cannot force its way through
			// either: it rolls back so the sandbox stays usable rather than
			// deleting the runtime a run started on after the intent was written.
			if len(activeRuns) > 0 && (terminalRunID != "" || !force || revalidateIntent) {
				cause := fmt.Errorf("%w: sandbox %s is used by active project runs %s", ErrSandboxInUse, sandboxID, strings.Join(activeRuns, ", "))
				if revalidateIntent {
					return RemovalResult{}, c.rollbackDeletionIntent(ctx, sandbox, record, cause)
				}
				return RemovalResult{}, cause
			}
			if len(activeRuns) > 0 {
				interruptedRunIDs = activeRuns
			}
		}
		// A revalidated intent already recorded whether the runtime must be
		// stopped, so force is not required to finish it; the guard above is the
		// decision that matters.
		if !revalidateIntent && sandbox.Summary.VMStatus == domain.VMStatusRunning && !force {
			return RemovalResult{}, fmt.Errorf("%w: %s", ErrSandboxRunning, sandboxID)
		}
		if recordMissing {
			if err := WriteOwnershipRecord(c.SandboxRoot, record); err != nil {
				return RemovalResult{}, err
			}
		}
		var commitErr error
		record, commitErr = c.commitDeletionIntent(ctx, sandbox, record)
		if commitErr != nil {
			return RemovalResult{}, commitErr
		}
		c.observeStatus(&sandbox.Summary)
	}

	result := RemovalResult{SandboxID: sandboxID, InterruptedRunIDs: interruptedRunIDs, Stopped: record.StopRequired && record.StageCompleted(DeletionStageRuntimeStop)}
	runtimeStopPending := !record.StageCompleted(DeletionStageRuntimeStop)
	if runtimeStopPending {
		if sandboxErr != nil {
			return result, c.rollbackDeletionIntent(ctx, nil, record, fmt.Errorf("load sandbox for runtime stop: %w", sandboxErr))
		}
		if record.StopRequired {
			if err := c.Runtime.StopSandboxVM(ctx, sandbox); err != nil {
				return result, c.rollbackDeletionIntent(ctx, sandbox, record, fmt.Errorf("stop sandbox runtime: %w", err))
			}
			result.Stopped = true
		}
		record.Complete(DeletionStageRuntimeStop)
	}
	// Removal stops the runtime directly rather than through LifecycleService.
	// Withdraw cached CAP bindings too, including resumed deletion attempts.
	if c.AccessRevoker != nil {
		c.AccessRevoker.RevokeSandbox(sandboxID)
	}
	// A journal failure must not retain credentials for an already stopped VM.
	if runtimeStopPending {
		if err := WriteOwnershipRecord(c.SandboxRoot, record); err != nil {
			return result, err
		}
	}
	if !record.StageCompleted(DeletionStageRuntime) {
		if sandboxErr != nil {
			return result, c.rollbackDeletionIntent(ctx, nil, record, fmt.Errorf("load sandbox for runtime remove: %w", sandboxErr))
		}
		if err := c.Runtime.RemoveSandboxVM(ctx, sandbox); err != nil {
			return result, c.rollbackDeletionIntent(ctx, sandbox, record, fmt.Errorf("remove sandbox runtime: %w", err))
		}
		record.Complete(DeletionStageRuntime)
		if err := WriteOwnershipRecord(c.SandboxRoot, record); err != nil {
			return result, err
		}
	}
	if !record.StageCompleted(DeletionStageAccessories) {
		if c.Accessories != nil {
			if err := c.Accessories.ReleaseSandboxResources(ctx, sandboxID); err != nil {
				return result, fmt.Errorf("release sandbox accessories: %w", err)
			}
		}
		record.Complete(DeletionStageAccessories)
		if err := WriteOwnershipRecord(c.SandboxRoot, record); err != nil {
			return result, err
		}
	}
	if !record.StageCompleted(DeletionStageSandboxData) {
		if err := c.Store.RemoveSandbox(ctx, sandboxID); err != nil && !errors.Is(err, os.ErrNotExist) {
			return result, fmt.Errorf("remove sandbox data: %w", err)
		}
		record.Complete(DeletionStageSandboxData)
		if err := WriteOwnershipRecord(c.SandboxRoot, record); err != nil {
			return result, err
		}
	}
	if err := RemoveOwnershipRecord(c.SandboxRoot, sandboxID); err != nil {
		return result, fmt.Errorf("remove sandbox lifecycle journal: %w", err)
	}
	result.Removed = true
	summary := &domain.SandboxSummary{ID: sandboxID, VMStatus: domain.VMStatusDeleting, UpdatedAt: record.UpdatedAt}
	if sandbox != nil {
		summary = &sandbox.Summary
	}
	c.observeRemoved(summary)
	return result, nil
}

func (c *RemovalCoordinator) Recover(ctx context.Context) []string {
	records, warnings := ListOwnershipRecords(c.SandboxRoot)
	for _, record := range records {
		if record.LifecycleState != "deleting" {
			continue
		}
		if _, err := c.Remove(ctx, record.SandboxID, true); err != nil {
			warnings = append(warnings, fmt.Sprintf("resume sandbox deletion %s: %v", record.SandboxID, err))
		}
	}
	return warnings
}

func (c *RemovalCoordinator) Prune(ctx context.Context, req PruneRequest) (PruneResult, error) {
	statuses, err := normalizePruneStatuses(req.Statuses)
	if err != nil {
		return PruneResult{}, err
	}
	listed, err := c.Store.ListSandboxes(ctx, domain.SandboxListOptions{Limit: 1 << 30})
	if err != nil {
		return PruneResult{}, err
	}
	targets := map[string]SandboxOwnershipTarget{}
	if c.Targets != nil {
		targets, err = c.Targets.ResolveSandboxTargets(ctx, listed.Sandboxes)
		if err != nil {
			return PruneResult{}, err
		}
	}
	now := c.now()
	matcher := sandboxPruneMatcher{req: req, statuses: statuses, now: now}
	result := PruneResult{DryRun: !req.Force}
	known := make(map[string]struct{}, len(listed.Sandboxes))
	for _, sandbox := range listed.Sandboxes {
		known[sandbox.Summary.ID] = struct{}{}
		target := targets[sandbox.Summary.ID]
		if !matcher.matches(sandbox, target) {
			continue
		}
		result.Matched = append(result.Matched, PruneCandidate{
			Kind: PruneCandidateSandboxRecord, SandboxID: sandbox.Summary.ID,
			ProjectID: target.ProjectID, AgentName: target.AgentName,
			Driver: sandbox.Summary.Driver, Status: sandbox.Summary.VMStatus,
			RuntimeID: sandbox.Summary.RuntimeRef, UpdatedAt: sandbox.Summary.UpdatedAt,
			Removable: true,
		})
	}
	if req.IncludeOrphans {
		if c.Residues == nil {
			result.Warnings = append(result.Warnings, "runtime residue inventory is unavailable")
		} else {
			residues, warnings, listErr := c.Residues.ListRuntimeResidues(ctx)
			result.Warnings = append(result.Warnings, warnings...)
			if listErr != nil {
				return result, listErr
			}
			for i := range residues {
				residue := residues[i]
				if _, exists := known[residue.SandboxID]; exists || !matchesResiduePrune(residue, req, now) {
					continue
				}
				candidate := PruneCandidate{Kind: PruneCandidateRuntimeResidue, SandboxID: residue.SandboxID, Driver: residue.Driver, RuntimeID: residue.RuntimeID, UpdatedAt: residue.UpdatedAt, Removable: residue.OwnershipValid && residue.Removable, BlockedReasons: append([]string(nil), residue.BlockedReasons...), residue: &residue}
				if !residue.OwnershipValid {
					candidate.BlockedReasons = append(candidate.BlockedReasons, "runtime ownership is incomplete")
				}
				result.Matched = append(result.Matched, candidate)
			}
		}
	}
	for _, candidate := range result.Matched {
		if !candidate.Removable {
			result.Skipped = append(result.Skipped, candidate)
			continue
		}
		if result.DryRun {
			continue
		}
		if candidate.Kind == PruneCandidateSandboxRecord {
			if _, err := c.Remove(ctx, candidate.SandboxID, false); err != nil {
				candidate.Removable = false
				candidate.BlockedReasons = append(candidate.BlockedReasons, err.Error())
				result.Skipped = append(result.Skipped, candidate)
				continue
			}
		} else if candidate.residue != nil {
			if err := c.Residues.RemoveRuntimeResidue(ctx, *candidate.residue); err != nil {
				candidate.Removable = false
				candidate.BlockedReasons = append(candidate.BlockedReasons, err.Error())
				result.Skipped = append(result.Skipped, candidate)
				continue
			}
		}
		result.Removed = append(result.Removed, candidateID(candidate))
	}
	return result, nil
}

// commitDeletionIntent records the deleting intent in the ownership journal and
// persists the sandbox's DELETING status. If metadata persistence fails, it
// restores the in-memory status before rolling back the journal so rollback
// does not issue a redundant second UpdateSandbox when the store never became
// DELETING (#918).
func (c *RemovalCoordinator) commitDeletionIntent(ctx context.Context, sandbox *domain.Sandbox, record OwnershipRecord) (OwnershipRecord, error) {
	record.StopRequired = sandbox.Summary.VMStatus == domain.VMStatusRunning
	// Remember the status this intent is about to replace with DELETING, so a
	// rollback can restore the real one. A sandbox already showing DELETING
	// lost its own status earlier; keep whatever the record still holds
	// instead of recording DELETING as its own predecessor.
	previousStatus := sandbox.Summary.VMStatus
	if status := strings.ToUpper(strings.TrimSpace(previousStatus)); status != "" && status != domain.VMStatusDeleting {
		record.PreviousVMStatus = status
	}
	if _, err := nextVMStatus(sandbox.Summary.VMStatus, eventDelete); err != nil {
		return record, err
	}
	record.LifecycleState = "deleting"
	record.Complete(DeletionStageIntent)
	if err := WriteOwnershipRecord(c.SandboxRoot, record); err != nil {
		return record, err
	}
	if err := transitionVMStatus(sandbox, eventDelete); err != nil {
		return record, c.rollbackDeletionIntent(ctx, sandbox, record, fmt.Errorf("transition sandbox to deleting: %w", err))
	}
	if err := c.Store.UpdateSandbox(ctx, sandbox); err != nil {
		if strings.ToUpper(strings.TrimSpace(previousStatus)) != domain.VMStatusDeleting {
			_ = rollbackDeletingVMStatus(sandbox, previousStatus)
		}
		return record, c.rollbackDeletionIntent(ctx, sandbox, record, fmt.Errorf("persist sandbox deletion intent: %w", err))
	}
	return record, nil
}

// rollbackDeletionIntent restores the pre-deletion state after a runtime
// deletion step failed. The DELETING state is persisted before the runtime call
// so that a crash mid-delete can resume; but when the call itself fails nothing
// was removed, and leaving DELETING behind strands the record in an intermediate
// state that no product path clears (it does not match prune, and every retry
// fails the same way). The sandbox's pre-deletion status is restored from the
// intent journal, so a failed removal can be retried without changing what
// `sandbox ls` reports. The failure is still returned to the caller.
//
// A nil sandbox means its metadata could not be loaded, so only the on-disk
// journal is rolled back.
func (c *RemovalCoordinator) rollbackDeletionIntent(ctx context.Context, sandbox *domain.Sandbox, record OwnershipRecord, cause error) error {
	// The recorded predecessor is the truth unless the removal really stopped a
	// running runtime, which the stop stage records. The stage is also marked
	// complete when no stop was needed, so pair it with StopRequired: only a
	// sandbox that was running and was stopped is known to be stopped now.
	previousStatus := record.PreviousVMStatus
	if record.StopRequired && record.StageCompleted(DeletionStageRuntimeStop) {
		previousStatus = domain.VMStatusStopped
	} else if previousStatus == "" {
		// Journals written before PreviousVMStatus existed cannot name their
		// predecessor. StopRequired still proves whether it was running; any
		// other non-running state is unrecoverable and falls back to stopped,
		// which is at least a real, retryable lifecycle state.
		previousStatus = domain.VMStatusStopped
		if record.StopRequired {
			previousStatus = domain.VMStatusRunning
		}
	}
	// Persist the resolved restore target, not the status the intent replaced:
	// when the stop stage already stopped a running runtime, the correct target
	// is STOPPED even though the intent recorded RUNNING. Startup recovery reads
	// this field when the metadata write below never lands, so it must name the
	// status this process would have restored.
	record.PreviousVMStatus = previousStatus
	record.LifecycleState = "active"
	record.StopRequired = false
	record.CompletedStages = nil
	if err := WriteOwnershipRecord(c.SandboxRoot, record); err != nil {
		return errors.Join(cause, fmt.Errorf("roll back sandbox deletion journal: %w", err))
	}
	if sandbox == nil || sandbox.Summary.VMStatus != domain.VMStatusDeleting {
		return cause
	}
	if err := rollbackDeletingVMStatus(sandbox, previousStatus); err != nil {
		return errors.Join(cause, fmt.Errorf("roll back sandbox deletion status: %w", err))
	}
	if err := c.Store.UpdateSandbox(ctx, sandbox); err != nil {
		return errors.Join(cause, fmt.Errorf("roll back sandbox deletion status: %w", err))
	}
	c.observeStatus(&sandbox.Summary)
	return cause
}

func (c *RemovalCoordinator) observeRemoved(summary *domain.SandboxSummary) {
	if c != nil && c.RemovedObserver != nil && summary != nil {
		c.RemovedObserver(summary)
	}
}

func (c *RemovalCoordinator) observeStatus(summary *domain.SandboxSummary) {
	if c != nil && c.StatusObserver != nil && summary != nil {
		c.StatusObserver(summary)
	}
}

func ownershipFromSandbox(root string, sandbox *domain.Sandbox) OwnershipRecord {
	return OwnershipRecord{
		Version: OwnershipRecordVersion, SandboxID: sandbox.Summary.ID,
		Driver: sandbox.Summary.Driver, RuntimeID: sandbox.Summary.RuntimeRef,
		SandboxPath: filepath.Dir(sandbox.Summary.WorkspacePath), LifecycleState: "active",
		OwnedResources: []OwnedResource{{Kind: "runtime", Identity: sandbox.Summary.RuntimeRef}, {Kind: "sandbox-directory", Path: filepath.Dir(sandbox.Summary.WorkspacePath)}},
	}
}

func (c *RemovalCoordinator) lock(id string) func() {
	if c.Locks != nil {
		return c.Locks.Lock(id)
	}
	return c.locks.Lock(id)
}

func (c *RemovalCoordinator) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

// PrunableStatus reports whether prune may target a sandbox in this canonical VM
// status.
//
// DELETING is prunable even though it is an intermediate state: a crash between
// the deletion intent write and the runtime call leaves a record there, and
// before the rollback existed no product path could clear it - prune refused the
// status and `sandbox rm` failed the same way on every retry. It is safe now
// because Remove resumes a deletion from its journal, and when a runtime step
// fails, rollbackDeletionIntent restores a real lifecycle state on both the
// record and the journal. A prune attempt can therefore only complete the
// deletion or hand back a retryable record, never strand the record in DELETING.
//
// RUNNING stays unprunable: prune never stops a live runtime behind the
// operator's back; that is what `sandbox rm --force` is for.
func PrunableStatus(status string) bool {
	switch status {
	case domain.VMStatusStopped, domain.VMStatusFailed, domain.VMStatusDeleting:
		return true
	default:
		return false
	}
}

func normalizePruneStatuses(values []string) (map[string]struct{}, error) {
	if len(values) == 0 {
		values = []string{domain.VMStatusStopped, domain.VMStatusFailed}
	}
	result := make(map[string]struct{}, len(values))
	for _, value := range values {
		status := strings.ToUpper(strings.TrimSpace(value))
		if !PrunableStatus(status) {
			return nil, fmt.Errorf("sandbox prune status %q is unsafe", value)
		}
		result[status] = struct{}{}
	}
	return result, nil
}

// sandboxPruneMatcher holds the parts of a Prune call that stay fixed across
// the sandbox list being scanned (as opposed to the sandbox/target pair,
// which vary per candidate).
type sandboxPruneMatcher struct {
	req      PruneRequest
	statuses map[string]struct{}
	now      time.Time
}

func (m sandboxPruneMatcher) matches(sandbox *domain.Sandbox, target SandboxOwnershipTarget) bool {
	if sandbox == nil {
		return false
	}
	if _, ok := m.statuses[strings.ToUpper(strings.TrimSpace(sandbox.Summary.VMStatus))]; !ok {
		return false
	}
	if m.req.ProjectID != "" && target.ProjectID != m.req.ProjectID {
		return false
	}
	if m.req.AgentName != "" && !strings.EqualFold(target.AgentName, m.req.AgentName) {
		return false
	}
	if m.req.Driver != "" && !strings.EqualFold(sandbox.Summary.Driver, m.req.Driver) {
		return false
	}
	return m.req.OlderThan <= 0 || (!sandbox.Summary.UpdatedAt.IsZero() && m.now.Sub(sandbox.Summary.UpdatedAt) >= m.req.OlderThan)
}

func matchesResiduePrune(residue RuntimeResidue, req PruneRequest, now time.Time) bool {
	if req.Driver != "" && !strings.EqualFold(residue.Driver, req.Driver) {
		return false
	}
	return req.OlderThan <= 0 || (!residue.UpdatedAt.IsZero() && now.Sub(residue.UpdatedAt) >= req.OlderThan)
}

func candidateID(candidate PruneCandidate) string {
	if candidate.SandboxID != "" {
		return candidate.SandboxID
	}
	return candidate.RuntimeID
}
