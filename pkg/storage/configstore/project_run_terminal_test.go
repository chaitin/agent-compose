package configstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// A run that already reached a terminal status must not be rewritten by a
// writer that read it while it was still running. Without the storage-level
// status guard this stale whole-row update resurrects the run as `running`.
func TestUpdateProjectRunRejectsTerminalRewrite(t *testing.T) {
	ctx := context.Background()
	fixture := newRunHistoryFixture(t, nil)
	run, err := fixture.store.GetProjectRun(ctx, fixture.standalone.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != domain.ProjectRunStatusSucceeded {
		t.Fatalf("fixture status = %q, want succeeded", run.Status)
	}

	stale := run
	stale.Status = domain.ProjectRunStatusRunning
	if _, err := fixture.store.UpdateProjectRun(ctx, stale); !errors.Is(err, domain.ErrFailedPrecondition) {
		t.Fatalf("UpdateProjectRun on a terminal run err=%v, want ErrFailedPrecondition", err)
	}

	got, err := fixture.store.GetProjectRun(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != domain.ProjectRunStatusSucceeded {
		t.Fatalf("status after rejected write = %q, want %q", got.Status, domain.ProjectRunStatusSucceeded)
	}
}

// FinalizeProjectRunCompletion races another finalizer that already committed
// a terminal status. The loser must drop its obsolete completion row instead
// of overwriting the stored result.
func TestFinalizeProjectRunCompletionKeepsFirstTerminalOutcome(t *testing.T) {
	ctx := context.Background()
	fixture := newRunHistoryFixture(t, nil)
	base, err := fixture.store.GetProjectRun(ctx, fixture.standalone.RunID)
	if err != nil {
		t.Fatal(err)
	}
	run := base
	run.RunID = "run-finalize-race"
	run.Status = domain.ProjectRunStatusRunning
	if _, err := fixture.store.CreateProjectRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, created, err := fixture.store.StageProjectRunCompletion(ctx, domain.ProjectRunCompletionRecord{
		RunID:          run.RunID,
		TargetStatus:   domain.ProjectRunStatusSucceeded,
		TransitionJSON: fmt.Sprintf(`{"run_id":%q,"status":"succeeded"}`, run.RunID),
	}, nil); err != nil || !created {
		t.Fatalf("stage completion created=%v err=%v", created, err)
	}

	// Another finalizer wins first.
	if _, err := fixture.store.db.ExecContext(ctx, `UPDATE project_run SET status = ? WHERE run_id = ?`, domain.ProjectRunStatusCanceled, run.RunID); err != nil {
		t.Fatal(err)
	}

	finalized, err := fixture.store.FinalizeProjectRunCompletion(ctx, run, domain.ProjectRunEventRecord{
		ID: "terminal-status-" + run.RunID, RunID: run.RunID, Kind: domain.ProjectRunEventKindStatus,
	})
	if err != nil {
		t.Fatalf("FinalizeProjectRunCompletion returned error: %v", err)
	}
	if finalized.Status != domain.ProjectRunStatusCanceled {
		t.Fatalf("finalized status = %q, want the first terminal outcome %q", finalized.Status, domain.ProjectRunStatusCanceled)
	}
	if _, err := fixture.store.GetProjectRunCompletion(ctx, run.RunID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("obsolete completion row err=%v, want sql.ErrNoRows", err)
	}
}

func TestUpdateProjectRunWithEventsRejectsTerminalRewrite(t *testing.T) {
	ctx := context.Background()
	fixture := newRunHistoryFixture(t, nil)
	run, err := fixture.store.GetProjectRun(ctx, fixture.standalone.RunID)
	if err != nil {
		t.Fatal(err)
	}
	stale := run
	stale.Status = domain.ProjectRunStatusRunning
	if _, err := fixture.store.UpdateProjectRunWithEvents(ctx, stale, nil); !errors.Is(err, domain.ErrFailedPrecondition) {
		t.Fatalf("UpdateProjectRunWithEvents on a terminal run err=%v, want ErrFailedPrecondition", err)
	}
	got, err := fixture.store.GetProjectRun(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != domain.ProjectRunStatusSucceeded {
		t.Fatalf("status after rejected write = %q, want %q", got.Status, domain.ProjectRunStatusSucceeded)
	}
}
