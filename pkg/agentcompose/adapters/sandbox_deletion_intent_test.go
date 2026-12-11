package adapters

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/storage/sandboxstore"
)

// LoadOrResume returns an already running sandbox before it looks at anything
// else. A journal-only deletion intent leaves the status at its pre-deletion
// value, so the journal must be checked before that early return or a scheduled
// run keeps using a runtime deletion recovery is about to remove (issue #918).
func TestSchedulerSandboxRunnerLoadOrResumeRejectsPendingDeletionIntent(t *testing.T) {
	ctx := context.Background()
	for _, status := range []string{domain.VMStatusRunning, domain.VMStatusStopped} {
		t.Run(status, func(t *testing.T) {
			bridge, driver := newTestSandboxRPCBridge(t)
			runner := NewSchedulerSandboxRunner(SchedulerSandboxRunnerDeps{
				Config:           bridge.config,
				Store:            bridge.store,
				ConfigDB:         bridge.configDB,
				WorkspaceEnsurer: bridge.workspaceEnsurer,
				Driver:           driver,
				Streams:          bridge.streams,
				AgentExecutor:    bridge.agentExecutor,
			})
			sandbox, err := bridge.store.CreateSandbox(ctx, "pending deletion", "", driverpkg.RuntimeDriverDocker, "", "", "scheduler", nil, nil, nil)
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			sandbox.Summary.VMStatus = status
			if err := bridge.store.UpdateSandbox(ctx, sandbox); err != nil {
				t.Fatalf("UpdateSandbox: %v", err)
			}
			record, err := sandboxes.ReadOwnershipRecord(bridge.config.SandboxRoot, sandbox.Summary.ID)
			if err != nil {
				t.Fatalf("ReadOwnershipRecord: %v", err)
			}
			record.LifecycleState = "deleting"
			record.Complete(sandboxes.DeletionStageIntent)
			record.PreviousVMStatus = status
			if err := sandboxes.WriteOwnershipRecord(bridge.config.SandboxRoot, record); err != nil {
				t.Fatalf("WriteOwnershipRecord: %v", err)
			}

			resumed, eventType, err := runner.LoadOrResume(ctx, sandbox.Summary.ID)
			if err == nil || !strings.Contains(err.Error(), "being deleted") {
				t.Fatalf("LoadOrResume resumed=%#v event=%q err=%v, want a being-deleted rejection", resumed, eventType, err)
			}
			if len(driver.startCalls) != 0 {
				t.Fatalf("LoadOrResume started a sandbox with a pending deletion intent: %#v", driver.startCalls)
			}
		})
	}
}

// Every runtime start funnels through SandboxDriver.StartSandboxVM. A start that
// only consulted the status would resurrect a runtime whose deletion intent was
// already recorded in the journal but not yet in the metadata (issue #918).
func TestSandboxDriverStartSandboxVMRejectsPendingDeletionIntent(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	config := &appconfig.Config{
		DataRoot:             root,
		SandboxRoot:          filepath.Join(root, "sandboxes"),
		RuntimeDriver:        driverpkg.RuntimeDriverBoxlite,
		BoxliteHome:          filepath.Join(root, "boxlite"),
		DefaultImage:         "guest:latest",
		GuestWorkspacePath:   "/workspace",
		JupyterGuestPort:     8888,
		JupyterProxyBasePath: "/agent-compose/session",
		SandboxStartTimeout:  time.Second,
	}
	store, err := sandboxstore.NewWithConfig(config)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	session, err := store.CreateSandbox(ctx, "pending deletion", "", driverpkg.RuntimeDriverBoxlite, "guest:latest", "", domain.SandboxTypeManual, nil, nil, nil)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	record, err := sandboxes.ReadOwnershipRecord(config.SandboxRoot, session.Summary.ID)
	if err != nil {
		t.Fatalf("ReadOwnershipRecord: %v", err)
	}
	record.LifecycleState = "deleting"
	record.Complete(sandboxes.DeletionStageIntent)
	record.PreviousVMStatus = domain.VMStatusStopped
	if err := sandboxes.WriteOwnershipRecord(config.SandboxRoot, record); err != nil {
		t.Fatalf("WriteOwnershipRecord: %v", err)
	}
	driver := newTestSandboxDriver(config, store, nil, fakeRuntimeProvider{runtime: fakeSessionRuntime{
		ensureHook: func(*domain.Sandbox) { t.Error("runtime started despite a pending deletion intent") },
	}})

	if err := driver.StartSandboxVM(ctx, session); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("StartSandboxVM error = %v, want ErrConflict", err)
	}
}
