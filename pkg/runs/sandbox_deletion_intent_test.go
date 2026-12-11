package runs

import (
	"strings"
	"testing"

	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
)

// A deletion intent that reached the lifecycle journal but not the sandbox
// status is invisible to the status check. Starting a run on it would bind the
// run to a sandbox deletion recovery is about to remove, so the run path must
// consult the journal before binding (issue #918).
func TestEnsureProjectRunSandboxRejectsPendingDeletionIntent(t *testing.T) {
	fixture := newControllerRunFixture(t)
	run := persistControllerFixtureRun(t, fixture, domain.ProjectRunRecord{
		RunID:       "run-deletion-intent",
		ProjectID:   "project-1",
		ProjectName: "Project",
		AgentID:     "agent-1",
		AgentName:   "worker",
		Driver:      driverpkg.RuntimeDriverDocker,
		ImageRef:    "guest:latest",
	})
	sandbox, err := fixture.store.CreateSandbox(
		fixture.ctx,
		"pending deletion",
		"",
		driverpkg.RuntimeDriverDocker,
		"guest:latest",
		"",
		domain.SandboxTypeManual,
		nil,
		nil,
		SandboxTags(run),
	)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	sandbox.Summary.VMStatus = domain.VMStatusStopped
	if err := fixture.store.UpdateSandbox(fixture.ctx, sandbox); err != nil {
		t.Fatalf("UpdateSandbox: %v", err)
	}
	// Reproduce the crash window: the journal records the deletion intent while
	// the sandbox metadata still carries the pre-deletion status.
	record, err := sandboxes.ReadOwnershipRecord(fixture.config.SandboxRoot, sandbox.Summary.ID)
	if err != nil {
		t.Fatalf("ReadOwnershipRecord: %v", err)
	}
	record.LifecycleState = "deleting"
	record.Complete(sandboxes.DeletionStageIntent)
	record.PreviousVMStatus = domain.VMStatusStopped
	if err := sandboxes.WriteOwnershipRecord(fixture.config.SandboxRoot, record); err != nil {
		t.Fatalf("WriteOwnershipRecord: %v", err)
	}

	result, err := fixture.controller.ensureProjectRunSandbox(fixture.ctx, run, Preparation{}, RunAgentRequest{SandboxID: sandbox.Summary.ID})
	if err == nil || !strings.Contains(err.Error(), "being deleted") {
		t.Fatalf("ensureProjectRunSandbox result=%+v err=%v, want a being-deleted rejection", result, err)
	}
	if fixture.driver.started {
		t.Fatal("run started the runtime of a sandbox with a pending deletion intent")
	}
	persisted, err := fixture.configDB.GetProjectRun(fixture.ctx, run.RunID)
	if err != nil {
		t.Fatalf("GetProjectRun: %v", err)
	}
	if persisted.SandboxID != "" {
		t.Fatalf("run sandbox binding = %q, want the run left unbound", persisted.SandboxID)
	}
}
