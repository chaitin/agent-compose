package sandboxes_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/sandboxes"
)

type retentionTestActiveRuns struct {
	runs map[string][]string
}

func (r *retentionTestActiveRuns) ActiveProjectRunsForSandbox(_ context.Context, sandboxID string) ([]string, error) {
	return append([]string(nil), r.runs[sandboxID]...), nil
}

// Retention removes with force=true so a committed archive can be deleted on a
// retry. That bypasses the removal coordinator's active-run guard, so the
// cleaner itself must refuse to archive or delete a sandbox another run still
// uses, then retry once that run has finished.
func TestSandboxRetentionSkipsSandboxWithActiveRun(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	store, sandbox := newWorkspaceCleanupSandbox(t, now.Add(-48*time.Hour))
	sandboxDir := store.SandboxDir(sandbox.Summary.ID)
	archiveRoot := filepath.Join(t.TempDir(), "archives")
	locks := sandboxes.NewLifecycleLocks()
	activeRuns := &retentionTestActiveRuns{runs: map[string][]string{sandbox.Summary.ID: {"run-1"}}}
	removal := &sandboxes.RemovalCoordinator{
		SandboxRoot: workspaceCleanupSandboxRoot(sandboxDir), Store: store,
		Runtime: workspaceCleanupTestRuntime{}, Locks: locks, ActiveRuns: activeRuns,
	}
	cleaner := &sandboxes.SandboxRetentionCleaner{
		Store: store, Locks: locks, ArchiveRoot: archiveRoot,
		SandboxRoot: workspaceCleanupSandboxRoot(sandboxDir), Removal: removal, ActiveRuns: activeRuns,
		Now: func() time.Time { return now },
	}

	first, err := cleaner.Clean(ctx, now.Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("cleanup with active run: %v", err)
	}
	if first.Matched != 0 || first.Removed != 0 || first.Skipped != 1 || first.Failed != 0 {
		t.Fatalf("cleanup with active run result = %#v", first)
	}
	if _, err := os.Stat(sandbox.Summary.WorkspacePath); err != nil {
		t.Fatalf("workspace was reclaimed despite the active run: %v", err)
	}
	if _, err := os.Stat(sandboxDir); err != nil {
		t.Fatalf("sandbox directory was removed despite the active run: %v", err)
	}
	if archives, err := filepath.Glob(filepath.Join(archiveRoot, sandbox.Summary.ID, "*.tar.zst")); err != nil || len(archives) != 0 {
		t.Fatalf("archives with active run = %v, error %v", archives, err)
	}
	if _, err := store.GetSandbox(ctx, sandbox.Summary.ID); err != nil {
		t.Fatalf("sandbox record was removed despite the active run: %v", err)
	}
	events, err := store.ListEvents(ctx, sandbox.Summary.ID)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	skipped := false
	for _, event := range events {
		if event.Type == "sandbox.retention_skipped" {
			skipped = true
		}
	}
	if !skipped {
		t.Fatalf("retention skip was not recorded in sandbox events: %#v", events)
	}

	// The run has finished; the next round can archive and remove.
	delete(activeRuns.runs, sandbox.Summary.ID)
	second, err := cleaner.Clean(ctx, now.Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("cleanup after run finished: %v", err)
	}
	if second.Matched != 1 || second.Removed != 1 || second.Skipped != 0 || second.Failed != 0 {
		t.Fatalf("cleanup after run finished result = %#v", second)
	}
	if _, err := os.Stat(sandboxDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sandbox directory remains after cleanup: %v", err)
	}
	if _, err := store.GetSandbox(ctx, sandbox.Summary.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sandbox record remains after cleanup: %v", err)
	}
	archives, err := filepath.Glob(filepath.Join(archiveRoot, sandbox.Summary.ID, "*.tar.zst"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("archives after cleanup = %v, error %v", archives, err)
	}
}
