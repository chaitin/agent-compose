package sandboxes_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/chaitin/agent-compose/pkg/sandboxes"
)

// DeletionPending is the startup gate's view of the lifecycle journal. A
// sandbox is pending deletion only when its journal is readable and records
// that state; a missing or unreadable journal is not evidence of a deletion,
// because removal itself refuses to act on a record it cannot read.
func TestDeletionPendingReportsOnlyReadableDeletingRecords(t *testing.T) {
	writeRecord := func(t *testing.T, root, sandboxID, state string) {
		t.Helper()
		if err := sandboxes.WriteOwnershipRecord(root, sandboxes.OwnershipRecord{
			SandboxID: sandboxID, SandboxPath: filepath.Join(root, sandboxID), LifecycleState: state,
		}); err != nil {
			t.Fatalf("WriteOwnershipRecord: %v", err)
		}
	}

	t.Run("missing journal", func(t *testing.T) {
		if sandboxes.DeletionPending(t.TempDir(), "sandbox-missing") {
			t.Fatal("missing journal reported a pending deletion")
		}
	})

	t.Run("active journal", func(t *testing.T) {
		root := t.TempDir()
		writeRecord(t, root, "sandbox-active", "active")
		if sandboxes.DeletionPending(root, "sandbox-active") {
			t.Fatal("active journal reported a pending deletion")
		}
	})

	t.Run("deleting journal", func(t *testing.T) {
		root := t.TempDir()
		writeRecord(t, root, "sandbox-deleting", "deleting")
		if !sandboxes.DeletionPending(root, "sandbox-deleting") {
			t.Fatal("deleting journal did not report a pending deletion")
		}
	})

	t.Run("corrupt journal", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(sandboxes.LifecycleRoot(root), 0o700); err != nil {
			t.Fatal(err)
		}
		path, err := sandboxes.OwnershipRecordPath(root, "sandbox-corrupt")
		if err != nil {
			t.Fatalf("OwnershipRecordPath: %v", err)
		}
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if sandboxes.DeletionPending(root, "sandbox-corrupt") {
			t.Fatal("corrupt journal reported a pending deletion")
		}
	})

	t.Run("unreadable lifecycle root", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "root-is-a-file")
		if err := os.WriteFile(root, []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		if sandboxes.DeletionPending(root, "sandbox-unreadable") {
			t.Fatal("unreadable lifecycle root reported a pending deletion")
		}
	})

	t.Run("invalid sandbox id", func(t *testing.T) {
		if sandboxes.DeletionPending(t.TempDir(), "../escape") {
			t.Fatal("invalid sandbox id reported a pending deletion")
		}
	})
}
