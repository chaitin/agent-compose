package sandboxes_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
)

// removalTestActiveRuns is the removal guard's view of the project runs that
// still own a sandbox.
type removalTestActiveRuns struct {
	runs  map[string][]string
	err   error
	calls atomic.Int64
}

func (r *removalTestActiveRuns) ActiveProjectRunsForSandbox(_ context.Context, sandboxID string) ([]string, error) {
	r.calls.Add(1)
	if r.err != nil {
		return nil, r.err
	}
	return append([]string(nil), r.runs[sandboxID]...), nil
}

// A sandbox with an active project run must be rejected before the deletion
// intent is persisted. Removing it deletes the runtime the run is executing in,
// and the run then fails on storage instead of a domain error (issue #898).
func TestRemovalCoordinatorRejectsActiveProjectRunBeforeDeletionIntent(t *testing.T) {
	root := t.TempDir()
	sandbox := removalTestSandbox(t, removalTestSandboxSpec{Root: root, ID: "sandbox-in-use", Status: domain.VMStatusStopped, Updated: time.Now().Add(-time.Hour)})
	store := &removalTestStore{sandboxes: map[string]*domain.Sandbox{sandbox.Summary.ID: sandbox}}
	runtime := &removalTestRuntime{}
	activeRuns := &removalTestActiveRuns{runs: map[string][]string{sandbox.Summary.ID: {"run-1", "run-2"}}}
	coordinator := &sandboxes.RemovalCoordinator{SandboxRoot: root, Store: store, Runtime: runtime, ActiveRuns: activeRuns}

	_, err := coordinator.Remove(context.Background(), sandbox.Summary.ID, false)
	if !errors.Is(err, sandboxes.ErrSandboxInUse) {
		t.Fatalf("Remove with active run error = %v, want ErrSandboxInUse", err)
	}
	if store.sandboxes[sandbox.Summary.ID].Summary.VMStatus != domain.VMStatusStopped {
		t.Fatalf("sandbox status after rejection = %q, want unchanged %q", store.sandboxes[sandbox.Summary.ID].Summary.VMStatus, domain.VMStatusStopped)
	}
	record, readErr := sandboxes.ReadOwnershipRecord(root, sandbox.Summary.ID)
	if readErr != nil {
		t.Fatalf("ReadOwnershipRecord: %v", readErr)
	}
	if record.LifecycleState != "active" || record.StageCompleted(sandboxes.DeletionStageIntent) {
		t.Fatalf("rejected removal changed the journal: %#v", record)
	}
	if runtime.stopCalls != 0 || runtime.removeCalls != 0 || store.removeCalls != 0 {
		t.Fatalf("rejected removal touched the runtime/store: stop=%d remove=%d store=%d", runtime.stopCalls, runtime.removeCalls, store.removeCalls)
	}
}

// The rejection path must not create a lifecycle journal for a sandbox that
// never had one; the sandbox stays exactly as it was.
func TestRemovalCoordinatorRejectedRemovalDoesNotCreateLifecycleRecord(t *testing.T) {
	root := t.TempDir()
	sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{
		ID: "sandbox-no-record", Driver: "docker", VMStatus: domain.VMStatusStopped,
		RuntimeRef: "runtime-sandbox-no-record", WorkspacePath: filepath.Join(root, "sandbox-no-record", "workspace"),
	}}
	store := &removalTestStore{sandboxes: map[string]*domain.Sandbox{sandbox.Summary.ID: sandbox}}
	coordinator := &sandboxes.RemovalCoordinator{
		SandboxRoot: root, Store: store, Runtime: &removalTestRuntime{},
		ActiveRuns: &removalTestActiveRuns{runs: map[string][]string{sandbox.Summary.ID: {"run-1"}}},
	}

	_, err := coordinator.Remove(context.Background(), sandbox.Summary.ID, false)
	if !errors.Is(err, sandboxes.ErrSandboxInUse) {
		t.Fatalf("Remove with active run error = %v, want ErrSandboxInUse", err)
	}
	recordPath, err := sandboxes.OwnershipRecordPath(root, sandbox.Summary.ID)
	if err != nil {
		t.Fatalf("OwnershipRecordPath: %v", err)
	}
	if _, statErr := os.Stat(recordPath); !os.IsNotExist(statErr) {
		t.Fatalf("rejected removal created a lifecycle record: %v", statErr)
	}
}

// Force is the explicit way to remove a sandbox from under an active run: the
// runs are interrupted, the sandbox is still removed, and the result names the
// runs so the caller can report them instead of silently losing work.
func TestRemovalCoordinatorForceRemovesSandboxAndReportsInterruptedRuns(t *testing.T) {
	root := t.TempDir()
	sandbox := removalTestSandbox(t, removalTestSandboxSpec{Root: root, ID: "sandbox-force", Status: domain.VMStatusRunning, Updated: time.Now().Add(-time.Hour)})
	store := &removalTestStore{sandboxes: map[string]*domain.Sandbox{sandbox.Summary.ID: sandbox}}
	runtime := &removalTestRuntime{}
	coordinator := &sandboxes.RemovalCoordinator{
		SandboxRoot: root, Store: store, Runtime: runtime,
		ActiveRuns: &removalTestActiveRuns{runs: map[string][]string{sandbox.Summary.ID: {"run-1", "run-2"}}},
	}

	result, err := coordinator.Remove(context.Background(), sandbox.Summary.ID, true)
	if err != nil {
		t.Fatalf("forced Remove: %v", err)
	}
	if !result.Removed || !result.Stopped {
		t.Fatalf("forced Remove result = %#v, want removed and stopped", result)
	}
	if want := []string{"run-1", "run-2"}; !reflect.DeepEqual(result.InterruptedRunIDs, want) {
		t.Fatalf("interrupted runs = %v, want %v", result.InterruptedRunIDs, want)
	}
	if _, err := store.GetSandbox(context.Background(), sandbox.Summary.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sandbox remains after forced removal: %v", err)
	}
	if runtime.stopCalls != 1 || runtime.removeCalls != 1 {
		t.Fatalf("runtime stop/remove calls = %d/%d, want 1/1", runtime.stopCalls, runtime.removeCalls)
	}
}

// Post-run cleanup runs before the run row is finalized, so the finalizing run
// still reads as active. The confirmed terminal entry point excludes exactly
// that run from the guard.
func TestRemovalCoordinatorRemoveForTerminalRunExcludesOnlyFinalizingRun(t *testing.T) {
	root := t.TempDir()
	sandbox := removalTestSandbox(t, removalTestSandboxSpec{Root: root, ID: "sandbox-terminal-run", Status: domain.VMStatusRunning, Updated: time.Now().Add(-time.Hour)})
	store := &removalTestStore{sandboxes: map[string]*domain.Sandbox{sandbox.Summary.ID: sandbox}}
	runtime := &removalTestRuntime{}
	activeRuns := &removalTestActiveRuns{runs: map[string][]string{sandbox.Summary.ID: {"run-finalizing"}}}
	coordinator := &sandboxes.RemovalCoordinator{SandboxRoot: root, Store: store, Runtime: runtime, ActiveRuns: activeRuns}

	result, err := coordinator.RemoveForTerminalRun(context.Background(), sandbox.Summary.ID, "run-finalizing")
	if err != nil {
		t.Fatalf("RemoveForTerminalRun: %v", err)
	}
	if !result.Removed {
		t.Fatalf("RemoveForTerminalRun result = %#v, want removed", result)
	}
	if got := activeRuns.calls.Load(); got != 1 {
		t.Fatalf("terminal-run cleanup consulted the active-run guard %d times, want 1", got)
	}
	if _, err := store.GetSandbox(context.Background(), sandbox.Summary.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sandbox remains after terminal-run removal: %v", err)
	}
}

// Several project runs can share one sandbox. When the creating run finishes,
// its cleanup must not remove the sandbox while a second run is still using the
// runtime; once that second run is the only remaining user, it can finish the
// cleanup.
func TestRemovalCoordinatorTerminalRunKeepsSandboxSharedWithActiveRun(t *testing.T) {
	root := t.TempDir()
	sandbox := removalTestSandbox(t, removalTestSandboxSpec{Root: root, ID: "sandbox-shared", Status: domain.VMStatusRunning, Updated: time.Now().Add(-time.Hour)})
	store := &removalTestStore{sandboxes: map[string]*domain.Sandbox{sandbox.Summary.ID: sandbox}}
	runtime := &removalTestRuntime{}
	activeRuns := &removalTestActiveRuns{runs: map[string][]string{sandbox.Summary.ID: {"run-a", "run-b"}}}
	coordinator := &sandboxes.RemovalCoordinator{SandboxRoot: root, Store: store, Runtime: runtime, ActiveRuns: activeRuns}

	_, err := coordinator.RemoveForTerminalRun(context.Background(), sandbox.Summary.ID, "run-a")
	if !errors.Is(err, sandboxes.ErrSandboxInUse) {
		t.Fatalf("terminal cleanup with a shared active run error = %v, want ErrSandboxInUse", err)
	}
	if stored := store.sandboxes[sandbox.Summary.ID]; stored.Summary.VMStatus != domain.VMStatusRunning {
		t.Fatalf("shared sandbox status after rejected cleanup = %q, want unchanged %q", stored.Summary.VMStatus, domain.VMStatusRunning)
	}
	record, readErr := sandboxes.ReadOwnershipRecord(root, sandbox.Summary.ID)
	if readErr != nil {
		t.Fatalf("ReadOwnershipRecord: %v", readErr)
	}
	if record.LifecycleState != "active" || record.StageCompleted(sandboxes.DeletionStageIntent) {
		t.Fatalf("rejected shared cleanup changed the journal: %#v", record)
	}
	if runtime.stopCalls != 0 || runtime.removeCalls != 0 || store.removeCalls != 0 {
		t.Fatalf("rejected shared cleanup touched the runtime/store: stop=%d remove=%d store=%d", runtime.stopCalls, runtime.removeCalls, store.removeCalls)
	}

	// run-a has finalized; only run-b still owns the sandbox.
	activeRuns.runs[sandbox.Summary.ID] = []string{"run-b"}
	result, err := coordinator.RemoveForTerminalRun(context.Background(), sandbox.Summary.ID, "run-b")
	if err != nil {
		t.Fatalf("terminal cleanup after the sharing run finished: %v", err)
	}
	if !result.Removed {
		t.Fatalf("terminal cleanup result = %#v, want removed", result)
	}
	if _, err := store.GetSandbox(context.Background(), sandbox.Summary.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sandbox remains after the last sharing run finished: %v", err)
	}
}

// The public Remove still refuses an active run when the caller's guard check
// races: the check runs under the per-sandbox lifecycle lock, so concurrent
// removals all fail without writing a deletion intent or touching the runtime.
func TestRemovalCoordinatorConcurrentRemovalsKeepSandboxWithActiveRun(t *testing.T) {
	root := t.TempDir()
	sandbox := removalTestSandbox(t, removalTestSandboxSpec{Root: root, ID: "sandbox-concurrent", Status: domain.VMStatusStopped, Updated: time.Now().Add(-time.Hour)})
	store := &removalTestStore{sandboxes: map[string]*domain.Sandbox{sandbox.Summary.ID: sandbox}}
	runtime := &removalTestRuntime{}
	coordinator := &sandboxes.RemovalCoordinator{
		SandboxRoot: root, Store: store, Runtime: runtime,
		ActiveRuns: &removalTestActiveRuns{runs: map[string][]string{sandbox.Summary.ID: {"run-1"}}},
	}

	const removals = 8
	start := make(chan struct{})
	errs := make(chan error, removals)
	var wg sync.WaitGroup
	for range removals {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := coordinator.Remove(context.Background(), sandbox.Summary.ID, false)
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, sandboxes.ErrSandboxInUse) {
			t.Fatalf("concurrent Remove error = %v, want ErrSandboxInUse", err)
		}
	}
	if store.sandboxes[sandbox.Summary.ID].Summary.VMStatus != domain.VMStatusStopped {
		t.Fatalf("sandbox status after concurrent rejections = %q", store.sandboxes[sandbox.Summary.ID].Summary.VMStatus)
	}
	record, err := sandboxes.ReadOwnershipRecord(root, sandbox.Summary.ID)
	if err != nil {
		t.Fatalf("ReadOwnershipRecord: %v", err)
	}
	if record.LifecycleState != "active" || record.StageCompleted(sandboxes.DeletionStageIntent) {
		t.Fatalf("concurrent rejections changed the journal: %#v", record)
	}
	if runtime.stopCalls != 0 || runtime.removeCalls != 0 || store.removeCalls != 0 {
		t.Fatalf("concurrent rejections touched the runtime/store: stop=%d remove=%d store=%d", runtime.stopCalls, runtime.removeCalls, store.removeCalls)
	}
}

// A deletion that already recorded its intent is resumed regardless of run
// state: the guard protects the transition into deletion, not crash recovery.
func TestRemovalCoordinatorResumesRecordedDeletionWithoutActiveRunGuard(t *testing.T) {
	root := t.TempDir()
	sandboxID := "sandbox-resumed-deletion"
	if err := sandboxes.WriteOwnershipRecord(root, sandboxes.OwnershipRecord{
		Version: sandboxes.OwnershipRecordVersion, SandboxID: sandboxID, Driver: "docker",
		RuntimeID: "runtime-" + sandboxID, SandboxPath: filepath.Join(root, sandboxID),
		LifecycleState: "deleting", CompletedStages: []sandboxes.DeletionStage{sandboxes.DeletionStageIntent},
	}); err != nil {
		t.Fatalf("WriteOwnershipRecord: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, sandboxID, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: sandboxID, Driver: "docker", VMStatus: domain.VMStatusDeleting, RuntimeRef: "runtime-" + sandboxID, WorkspacePath: filepath.Join(root, sandboxID, "workspace")}}
	store := &removalTestStore{sandboxes: map[string]*domain.Sandbox{sandboxID: sandbox}}
	runtime := &removalTestRuntime{}
	activeRuns := &removalTestActiveRuns{runs: map[string][]string{sandboxID: {"run-1"}}}
	coordinator := &sandboxes.RemovalCoordinator{SandboxRoot: root, Store: store, Runtime: runtime, ActiveRuns: activeRuns}

	result, err := coordinator.Remove(context.Background(), sandboxID, false)
	if err != nil {
		t.Fatalf("resumed Remove: %v", err)
	}
	if !result.Removed {
		t.Fatalf("resumed Remove result = %#v", result)
	}
	if got := activeRuns.calls.Load(); got != 0 {
		t.Fatalf("resumed deletion consulted the active-run guard %d times, want 0", got)
	}
}

// A crash between the deletion journal write and the DELETING metadata write
// leaves a journal-only intent. Run startup honors the journal, but removal must
// not depend on that alone: recovery must not force the uncommitted intent
// through an active run, because the runtime would disappear under that run
// (issue #918). The intent is rolled back instead.
func TestRemovalCoordinatorRollsBackJournalOnlyDeletionUnderActiveRun(t *testing.T) {
	root := t.TempDir()
	sandbox := removalTestSandbox(t, removalTestSandboxSpec{Root: root, ID: "sandbox-crash-window", Status: domain.VMStatusStopped, Updated: time.Now().Add(-time.Hour)})
	store := &removalTestStore{sandboxes: map[string]*domain.Sandbox{sandbox.Summary.ID: sandbox}}
	runtime := &removalTestRuntime{}
	activeRuns := &removalTestActiveRuns{runs: map[string][]string{sandbox.Summary.ID: {"run-active"}}}
	coordinator := &sandboxes.RemovalCoordinator{SandboxRoot: root, Store: store, Runtime: runtime, ActiveRuns: activeRuns}

	// Reproduce the crash window: the journal records the intent, the metadata
	// still carries the pre-deletion status.
	record, err := sandboxes.ReadOwnershipRecord(root, sandbox.Summary.ID)
	if err != nil {
		t.Fatalf("ReadOwnershipRecord: %v", err)
	}
	record.LifecycleState = "deleting"
	record.Complete(sandboxes.DeletionStageIntent)
	record.PreviousVMStatus = domain.VMStatusStopped
	if err := sandboxes.WriteOwnershipRecord(root, record); err != nil {
		t.Fatalf("WriteOwnershipRecord: %v", err)
	}

	// DeletionRecovery resumes every journal it finds with force=true.
	result, err := coordinator.Remove(context.Background(), sandbox.Summary.ID, true)
	if !errors.Is(err, sandboxes.ErrSandboxInUse) {
		t.Fatalf("resumed Remove error = %v, want ErrSandboxInUse", err)
	}
	if result.Removed {
		t.Fatalf("resumed Remove result = %#v, want no removal", result)
	}
	if got := activeRuns.calls.Load(); got != 1 {
		t.Fatalf("resumed deletion consulted the active-run guard %d times, want 1", got)
	}
	if runtime.stopCalls != 0 || runtime.removeCalls != 0 || store.removeCalls != 0 {
		t.Fatalf("resumed deletion touched the runtime/store: stop=%d remove=%d store=%d", runtime.stopCalls, runtime.removeCalls, store.removeCalls)
	}
	if stored := store.sandboxes[sandbox.Summary.ID]; stored.Summary.VMStatus != domain.VMStatusStopped {
		t.Fatalf("sandbox status after rollback = %q, want unchanged %q", stored.Summary.VMStatus, domain.VMStatusStopped)
	}
	rolledBack, err := sandboxes.ReadOwnershipRecord(root, sandbox.Summary.ID)
	if err != nil {
		t.Fatalf("ReadOwnershipRecord after rollback: %v", err)
	}
	if rolledBack.LifecycleState != "active" || rolledBack.StageCompleted(sandboxes.DeletionStageIntent) || rolledBack.StopRequired {
		t.Fatalf("journal after rollback = %#v, want an active record with no deletion stages", rolledBack)
	}
	if rolledBack.PreviousVMStatus != domain.VMStatusStopped {
		t.Fatalf("journal predecessor after rollback = %q, want %q", rolledBack.PreviousVMStatus, domain.VMStatusStopped)
	}
}

// Without an active run the journal-only intent is still completed by recovery
// after revalidating the guard, and the metadata intent is repaired along the
// way so a later crash is handled as a durable deletion.
func TestRemovalCoordinatorResumesJournalOnlyDeletionWithoutActiveRun(t *testing.T) {
	root := t.TempDir()
	sandbox := removalTestSandbox(t, removalTestSandboxSpec{Root: root, ID: "sandbox-crash-window-idle", Status: domain.VMStatusStopped, Updated: time.Now().Add(-time.Hour)})
	store := &removalTestStore{sandboxes: map[string]*domain.Sandbox{sandbox.Summary.ID: sandbox}}
	runtime := &removalTestRuntime{}
	activeRuns := &removalTestActiveRuns{}
	coordinator := &sandboxes.RemovalCoordinator{SandboxRoot: root, Store: store, Runtime: runtime, ActiveRuns: activeRuns}

	record, err := sandboxes.ReadOwnershipRecord(root, sandbox.Summary.ID)
	if err != nil {
		t.Fatalf("ReadOwnershipRecord: %v", err)
	}
	record.LifecycleState = "deleting"
	record.Complete(sandboxes.DeletionStageIntent)
	record.PreviousVMStatus = domain.VMStatusStopped
	if err := sandboxes.WriteOwnershipRecord(root, record); err != nil {
		t.Fatalf("WriteOwnershipRecord: %v", err)
	}

	result, err := coordinator.Remove(context.Background(), sandbox.Summary.ID, true)
	if err != nil || !result.Removed {
		t.Fatalf("resumed Remove result=%+v err=%v, want removed", result, err)
	}
	if got := activeRuns.calls.Load(); got != 1 {
		t.Fatalf("resumed deletion consulted the active-run guard %d times, want 1", got)
	}
	if len(store.updatedStatuses) == 0 || store.updatedStatuses[0] != domain.VMStatusDeleting {
		t.Fatalf("resumed deletion metadata statuses = %v, want the intent repaired to %q first", store.updatedStatuses, domain.VMStatusDeleting)
	}
	if _, err := store.GetSandbox(context.Background(), sandbox.Summary.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sandbox remains after resumed removal: %v", err)
	}
	if _, err := sandboxes.ReadOwnershipRecord(root, sandbox.Summary.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal remains after resumed removal: %v", err)
	}
}

// A journal-only intent on a running sandbox is still finished without force:
// the intent already recorded that the runtime must be stopped, and no active
// run blocks it. This preserves the pre-fix resume behavior for a deletion that
// crashed before committing its metadata.
func TestRemovalCoordinatorResumesJournalOnlyDeletionOnRunningSandbox(t *testing.T) {
	root := t.TempDir()
	sandbox := removalTestSandbox(t, removalTestSandboxSpec{Root: root, ID: "sandbox-crash-window-running", Status: domain.VMStatusRunning, Updated: time.Now().Add(-time.Hour)})
	store := &removalTestStore{sandboxes: map[string]*domain.Sandbox{sandbox.Summary.ID: sandbox}}
	runtime := &removalTestRuntime{}
	activeRuns := &removalTestActiveRuns{}
	coordinator := &sandboxes.RemovalCoordinator{SandboxRoot: root, Store: store, Runtime: runtime, ActiveRuns: activeRuns}

	record, err := sandboxes.ReadOwnershipRecord(root, sandbox.Summary.ID)
	if err != nil {
		t.Fatalf("ReadOwnershipRecord: %v", err)
	}
	record.LifecycleState = "deleting"
	record.Complete(sandboxes.DeletionStageIntent)
	record.StopRequired = true
	record.PreviousVMStatus = domain.VMStatusRunning
	if err := sandboxes.WriteOwnershipRecord(root, record); err != nil {
		t.Fatalf("WriteOwnershipRecord: %v", err)
	}

	result, err := coordinator.Remove(context.Background(), sandbox.Summary.ID, false)
	if err != nil || !result.Removed || !result.Stopped {
		t.Fatalf("resumed Remove result=%+v err=%v, want removed and stopped", result, err)
	}
	if got := activeRuns.calls.Load(); got != 1 {
		t.Fatalf("resumed deletion consulted the active-run guard %d times, want 1", got)
	}
	if runtime.stopCalls != 1 || runtime.removeCalls != 1 {
		t.Fatalf("runtime stop/remove calls = %d/%d, want 1/1", runtime.stopCalls, runtime.removeCalls)
	}
	if store.removeCalls != 1 {
		t.Fatalf("store removal calls = %d, want 1", store.removeCalls)
	}
}

// A failure to persist the DELETING status must withdraw the journal intent it
// was supposed to commit. Otherwise the sandbox keeps a journal-only intent that
// blocks run startup until a restart recovers it (issue #918).
func TestRemovalCoordinatorWithdrawsIntentWhenMetadataWriteFails(t *testing.T) {
	root := t.TempDir()
	sandbox := removalTestSandbox(t, removalTestSandboxSpec{Root: root, ID: "sandbox-intent-write-fails", Status: domain.VMStatusStopped, Updated: time.Now().Add(-time.Hour)})
	injected := errors.New("injected metadata write failure")
	store := &removalTestStore{
		sandboxes:    map[string]*domain.Sandbox{sandbox.Summary.ID: sandbox},
		updateErrors: []error{injected},
	}
	runtime := &removalTestRuntime{}
	activeRuns := &removalTestActiveRuns{}
	coordinator := &sandboxes.RemovalCoordinator{SandboxRoot: root, Store: store, Runtime: runtime, ActiveRuns: activeRuns}

	_, err := coordinator.Remove(context.Background(), sandbox.Summary.ID, false)
	if !errors.Is(err, injected) {
		t.Fatalf("Remove error = %v, want the wrapped metadata write failure", err)
	}
	if runtime.stopCalls != 0 || runtime.removeCalls != 0 || store.removeCalls != 0 {
		t.Fatalf("failed intent write touched the runtime/store: stop=%d remove=%d store=%d", runtime.stopCalls, runtime.removeCalls, store.removeCalls)
	}
	rolledBack, err := sandboxes.ReadOwnershipRecord(root, sandbox.Summary.ID)
	if err != nil {
		t.Fatalf("ReadOwnershipRecord after failed intent: %v", err)
	}
	if rolledBack.LifecycleState != "active" || rolledBack.StageCompleted(sandboxes.DeletionStageIntent) {
		t.Fatalf("journal after failed intent = %#v, want an active record", rolledBack)
	}
	if stored := store.sandboxes[sandbox.Summary.ID]; stored.Summary.VMStatus != domain.VMStatusStopped {
		t.Fatalf("sandbox status after failed intent = %q, want unchanged %q", stored.Summary.VMStatus, domain.VMStatusStopped)
	}

	// The sandbox is not stranded: the operator's retry starts from a clean
	// record and completes.
	result, err := coordinator.Remove(context.Background(), sandbox.Summary.ID, false)
	if err != nil || !result.Removed {
		t.Fatalf("retry Remove result=%+v err=%v, want removed", result, err)
	}
}

// A failing run lookup must fail closed: without proof that the sandbox is
// unused, removal leaves it unchanged.
func TestRemovalCoordinatorFailsClosedWhenActiveRunLookupFails(t *testing.T) {
	root := t.TempDir()
	sandbox := removalTestSandbox(t, removalTestSandboxSpec{Root: root, ID: "sandbox-lookup-error", Status: domain.VMStatusStopped, Updated: time.Now().Add(-time.Hour)})
	store := &removalTestStore{sandboxes: map[string]*domain.Sandbox{sandbox.Summary.ID: sandbox}}
	runtime := &removalTestRuntime{}
	lookupErr := errors.New("injected run lookup failure")
	coordinator := &sandboxes.RemovalCoordinator{SandboxRoot: root, Store: store, Runtime: runtime, ActiveRuns: &removalTestActiveRuns{err: lookupErr}}

	_, err := coordinator.Remove(context.Background(), sandbox.Summary.ID, false)
	if !errors.Is(err, lookupErr) {
		t.Fatalf("Remove lookup error = %v, want wrapped %v", err, lookupErr)
	}
	if errors.Is(err, sandboxes.ErrSandboxInUse) {
		t.Fatalf("lookup failure was misreported as an active-run conflict: %v", err)
	}
	if store.sandboxes[sandbox.Summary.ID].Summary.VMStatus != domain.VMStatusStopped {
		t.Fatalf("sandbox status after lookup failure = %q", store.sandboxes[sandbox.Summary.ID].Summary.VMStatus)
	}
	if record, readErr := sandboxes.ReadOwnershipRecord(root, sandbox.Summary.ID); readErr != nil || record.LifecycleState != "active" {
		t.Fatalf("journal after lookup failure = %#v, err = %v", record, readErr)
	}
	if runtime.stopCalls != 0 || runtime.removeCalls != 0 {
		t.Fatalf("lookup failure touched the runtime: stop=%d remove=%d", runtime.stopCalls, runtime.removeCalls)
	}
}
