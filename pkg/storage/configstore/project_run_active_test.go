package configstore

import (
	"context"
	"reflect"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// A sandbox is only safe to remove when no project run still owns it: a
// pending/running run, or one whose terminal completion is staged but not yet
// finalized. Missing any of those lets a removal strand the run on a sandbox
// that no longer exists (issue #898).
func TestActiveProjectRunsForSandboxReportsActiveRunsAndPendingCompletions(t *testing.T) {
	ctx := context.Background()
	fixture := newRunHistoryFixture(t, nil)
	base, err := fixture.store.GetProjectRun(ctx, fixture.standalone.RunID)
	if err != nil {
		t.Fatal(err)
	}
	const sandboxID = "sandbox-active-run"
	runs := []domain.ProjectRunRecord{
		{RunID: "run-active-pending", ProjectID: base.ProjectID, AgentName: base.AgentName, AgentID: base.AgentID, Status: domain.ProjectRunStatusPending, SandboxID: sandboxID},
		{RunID: "run-active-running", ProjectID: base.ProjectID, AgentName: base.AgentName, AgentID: base.AgentID, Status: domain.ProjectRunStatusRunning, SandboxID: sandboxID},
		{RunID: "run-terminal-clean", ProjectID: base.ProjectID, AgentName: base.AgentName, AgentID: base.AgentID, Status: domain.ProjectRunStatusSucceeded, SandboxID: sandboxID},
		{RunID: "run-terminal-completion", ProjectID: base.ProjectID, AgentName: base.AgentName, AgentID: base.AgentID, Status: domain.ProjectRunStatusSucceeded, SandboxID: sandboxID},
		{RunID: "run-other-sandbox", ProjectID: base.ProjectID, AgentName: base.AgentName, AgentID: base.AgentID, Status: domain.ProjectRunStatusRunning, SandboxID: "sandbox-other"},
	}
	for _, run := range runs {
		if _, err := fixture.store.CreateProjectRun(ctx, run); err != nil {
			t.Fatalf("create project run %s: %v", run.RunID, err)
		}
	}
	now := time.Now().UTC().UnixMilli()
	if err := fixture.store.projectStore.client.ProjectRunCompletion.Create().
		SetID("run-terminal-completion").
		SetTargetStatus(domain.ProjectRunStatusSucceeded).
		SetTransitionJSON("{}").
		SetCleanupAction("").
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Exec(ctx); err != nil {
		t.Fatalf("stage completion row: %v", err)
	}

	got, err := fixture.store.ActiveProjectRunsForSandbox(ctx, sandboxID)
	if err != nil {
		t.Fatalf("ActiveProjectRunsForSandbox: %v", err)
	}
	want := []string{"run-active-pending", "run-active-running", "run-terminal-completion"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("active runs = %v, want %v", got, want)
	}
	if got, err := fixture.store.ActiveProjectRunsForSandbox(ctx, "sandbox-with-no-runs"); err != nil || len(got) != 0 {
		t.Fatalf("unused sandbox runs = %v, err = %v", got, err)
	}
	if got, err := fixture.store.ActiveProjectRunsForSandbox(ctx, "  "); err != nil || len(got) != 0 {
		t.Fatalf("blank sandbox runs = %v, err = %v", got, err)
	}
}
