package sandboxes

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestStickyRetirementRetryAndRuntimeFence(t *testing.T) {
	for _, laterStart := range []bool{false, true} {
		name := "retry after stop failure"
		if laterStart {
			name = "leave a later start alone"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			id := "sticky-old"
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			sandbox := lifecycleTestSession(id, "docker", domain.VMStatusRunning)
			store := &fakeLifecycleStore{session: sandbox, vmState: domain.VMState{StartAttemptedAt: start}}
			driver := &fakeSandboxDriver{}
			lifecycle := Lifecycle{Config: &appconfig.Config{SandboxRoot: root}, Store: store, Driver: driver, Locks: NewLifecycleLocks()}
			if err := WriteOwnershipRecord(root, OwnershipRecord{SandboxID: id, SandboxPath: filepath.Join(root, id), LifecycleState: "active"}); err != nil {
				t.Fatal(err)
			}
			active := WithExecutionUse(ctx)
			lifecycle.Locks.TrackExecution(active, id)
			defer ReleaseExecution(active)
			if _, err := lifecycle.RetireStickySandbox(ctx, id); err != nil || driver.stopped {
				t.Fatalf("retire active sandbox: stopped=%v err=%v", driver.stopped, err)
			}
			ReleaseExecution(active)
			cleaner := StickyRetirementCleaner{Lifecycle: &lifecycle}
			if laterStart {
				store.vmState.StartAttemptedAt = start.Add(time.Second)
			} else {
				stopFailure := errors.New("stop failed")
				driver.stopErr = stopFailure
				if result, err := cleaner.Clean(ctx, time.Time{}); !errors.Is(err, stopFailure) || result.Failed != 1 {
					t.Fatalf("failed cleanup: result=%+v err=%v", result, err)
				}
				driver.stopErr = nil
			}
			if result, err := cleaner.Clean(ctx, time.Time{}); err != nil || result.Removed != 1 {
				t.Fatalf("finish retirement: result=%+v err=%v", result, err)
			}
			if laterStart && (driver.stopped || store.session.Summary.VMStatus != domain.VMStatusRunning) {
				t.Fatal("retirement stopped a later runtime")
			}
			if !laterStart && store.session.Summary.VMStatus != domain.VMStatusStopped {
				t.Fatal("retry did not stop the old runtime")
			}
		})
	}
}
