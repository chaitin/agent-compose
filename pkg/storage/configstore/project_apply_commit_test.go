package configstore

import (
	"context"
	"errors"
	"testing"

	"github.com/chaitin/agent-compose/internal/projects"
	"github.com/chaitin/agent-compose/pkg/compose"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// TestCommitProjectApplyRollsBackEveryWriteStep injects a failure at each write
// of the apply commit and re-reads the project. Without the single transaction,
// the revision pointer or a child row would already be durable, so the project
// would report a revision whose agents or schedulers were never written.
func TestCommitProjectApplyRollsBackEveryWriteStep(t *testing.T) {
	steps := []struct {
		name    string
		trigger string
	}{
		{
			name:    "project row",
			trigger: `CREATE TRIGGER fail_apply BEFORE UPDATE ON project BEGIN SELECT RAISE(ABORT, 'injected project failure'); END`,
		},
		{
			name:    "project agent",
			trigger: `CREATE TRIGGER fail_apply BEFORE UPDATE ON project_agent BEGIN SELECT RAISE(ABORT, 'injected agent failure'); END`,
		},
		{
			name:    "project scheduler",
			trigger: `CREATE TRIGGER fail_apply BEFORE UPDATE ON project_scheduler BEGIN SELECT RAISE(ABORT, 'injected scheduler failure'); END`,
		},
		{
			name:    "scheduler trigger",
			trigger: `CREATE TRIGGER fail_apply BEFORE INSERT ON scheduler_trigger BEGIN SELECT RAISE(ABORT, 'injected trigger failure'); END`,
		},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			ctx := context.Background()
			store, project, revision := newProjectApplyFixture(t)
			seedProjectApplyChildren(t, store, project, revision.Revision)
			if _, err := store.db.ExecContext(ctx, step.trigger); err != nil {
				t.Fatalf("install failure trigger: %v", err)
			}

			next, created, err := store.AppendProjectRevision(ctx, domain.ProjectRevisionRecord{
				ProjectID: project.ID, SpecHash: "spec-2", SpecJSON: `{"v":2}`,
			})
			if err != nil || !created {
				t.Fatalf("append revision created=%t err=%v", created, err)
			}
			if _, err := store.CommitProjectApply(ctx, projectApplyCommit(project, next.Revision, 7_200_000)); err == nil {
				t.Fatal("CommitProjectApply succeeded despite the injected failure")
			}

			stored, err := store.GetProject(ctx, project.ID)
			if err != nil {
				t.Fatalf("reload project: %v", err)
			}
			if stored.CurrentRevision != revision.Revision {
				t.Fatalf("current revision = %d, want %d", stored.CurrentRevision, revision.Revision)
			}
			if stored.SpecHash != "spec-1" {
				t.Fatalf("spec hash = %q, want the committed revision hash", stored.SpecHash)
			}
			agent, err := store.GetProjectAgent(ctx, project.ID, "worker")
			if err != nil {
				t.Fatalf("reload agent: %v", err)
			}
			if agent.Revision != revision.Revision || agent.SpecJSON != `{"v":1}` {
				t.Fatalf("agent = %#v, want revision %d spec v1", agent, revision.Revision)
			}
			scheduler, err := store.GetProjectScheduler(ctx, project.ID, "scheduler-1")
			if err != nil {
				t.Fatalf("reload scheduler: %v", err)
			}
			if scheduler.Revision != revision.Revision || scheduler.SpecJSON != `{"v":1}` {
				t.Fatalf("scheduler = %#v, want revision %d spec v1", scheduler, revision.Revision)
			}
			loaded, err := store.GetScheduler(ctx, "scheduler-1")
			if err != nil {
				t.Fatalf("reload scheduler definition: %v", err)
			}
			if len(loaded.Triggers) != 1 || loaded.Triggers[0].IntervalMs != 3_600_000 {
				t.Fatalf("triggers = %#v, want the committed interval", loaded.Triggers)
			}
		})
	}
}

// TestCommitProjectApplyNeverLeavesSchedulerDisabled pins the second acceptance
// point: a failed apply must not leave a scheduler disabled when the spec asked
// for it enabled. The previous flow staged enabled=false before replacing the
// triggers and re-enabled afterwards, so a crash in between was persistent.
func TestCommitProjectApplyNeverLeavesSchedulerDisabled(t *testing.T) {
	ctx := context.Background()
	store, project, revision := newProjectApplyFixture(t)
	seedProjectApplyChildren(t, store, project, revision.Revision)
	if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER fail_apply BEFORE INSERT ON scheduler_trigger BEGIN SELECT RAISE(ABORT, 'injected trigger failure'); END`); err != nil {
		t.Fatalf("install failure trigger: %v", err)
	}

	next, _, err := store.AppendProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "spec-2", SpecJSON: `{"v":2}`,
	})
	if err != nil {
		t.Fatalf("append revision: %v", err)
	}
	if _, err := store.CommitProjectApply(ctx, projectApplyCommit(project, next.Revision, 7_200_000)); err == nil {
		t.Fatal("CommitProjectApply succeeded despite the injected failure")
	}

	scheduler, err := store.GetProjectScheduler(ctx, project.ID, "scheduler-1")
	if err != nil {
		t.Fatalf("reload scheduler: %v", err)
	}
	if !scheduler.Enabled {
		t.Fatal("scheduler left disabled after a failed apply, want the spec's enabled state")
	}
}

// TestCommitProjectApplyIdempotentReapply pins the third acceptance point: the
// same spec appends no revision and rewrites no scheduler trigger.
func TestCommitProjectApplyIdempotentReapply(t *testing.T) {
	ctx := context.Background()
	store, project, revision := newProjectApplyFixture(t)
	seedProjectApplyChildren(t, store, project, revision.Revision)
	before, err := store.GetScheduler(ctx, "scheduler-1")
	if err != nil {
		t.Fatalf("load scheduler: %v", err)
	}

	same, created, err := store.AppendProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "spec-1", SpecJSON: `{"v":1}`,
	})
	if err != nil {
		t.Fatalf("append same revision: %v", err)
	}
	if created {
		t.Fatal("AppendProjectRevision created a revision for an unchanged spec")
	}
	if same.Revision != revision.Revision {
		t.Fatalf("revision = %d, want %d", same.Revision, revision.Revision)
	}
	// An unchanged scheduler plans no write, so committing the same revision
	// leaves the trigger schedule untouched.
	if _, err := store.CommitProjectApply(ctx, projects.ProjectApplyCommit{
		Project:      domain.ProjectRecord{ID: project.ID, Name: project.Name, SpecHash: "spec-1"},
		Revision:     same.Revision,
		SchedulerIDs: []string{"scheduler-1"},
	}); err != nil {
		t.Fatalf("recommit same revision: %v", err)
	}

	after, err := store.GetScheduler(ctx, "scheduler-1")
	if err != nil {
		t.Fatalf("reload scheduler: %v", err)
	}
	if len(after.Triggers) != 1 || !after.Triggers[0].NextFireAt.Equal(before.Triggers[0].NextFireAt) {
		t.Fatalf("trigger next fire = %#v, want preserved %v", after.Triggers, before.Triggers[0].NextFireAt)
	}
	stored, err := store.GetProject(ctx, project.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if stored.CurrentRevision != revision.Revision {
		t.Fatalf("current revision = %d, want %d", stored.CurrentRevision, revision.Revision)
	}
}

// TestCommitProjectApplyAdvancesRevision pins the happy path: a commit whose
// revision is ahead of the stored pointer advances it.
func TestCommitProjectApplyAdvancesRevision(t *testing.T) {
	ctx := context.Background()
	store, project, revision := newProjectApplyFixture(t)
	seedProjectApplyChildren(t, store, project, revision.Revision)

	second, created, err := store.AppendProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "spec-2", SpecJSON: revision.SpecJSON,
	})
	if err != nil || !created {
		t.Fatalf("append revision 2 created=%t err=%v", created, err)
	}
	if _, err := store.CommitProjectApply(ctx, projectApplyCommit(project, second.Revision, 7_200_000)); err != nil {
		t.Fatalf("commit revision 2: %v", err)
	}

	stored, err := store.GetProject(ctx, project.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if stored.CurrentRevision != second.Revision {
		t.Fatalf("current revision = %d, want %d", stored.CurrentRevision, second.Revision)
	}
	if stored.SpecHash != "spec-2" {
		t.Fatalf("spec hash = %q, want spec-2", stored.SpecHash)
	}
}

// TestCommitProjectApplyRejectsStaleRevision pins the monotonic pointer CAS: an
// apply that reserved an older revision than the one already committed must not
// move the pointer backwards. The whole transaction rolls back, so the newer
// children and hash stay visible.
func TestCommitProjectApplyRejectsStaleRevision(t *testing.T) {
	ctx := context.Background()
	store, project, revision := newProjectApplyFixture(t)
	seedProjectApplyChildren(t, store, project, revision.Revision)

	second, created, err := store.AppendProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "spec-2", SpecJSON: revision.SpecJSON,
	})
	if err != nil || !created {
		t.Fatalf("append revision 2 created=%t err=%v", created, err)
	}
	if _, err := store.CommitProjectApply(ctx, projectApplyCommit(project, second.Revision, 7_200_000)); err != nil {
		t.Fatalf("commit revision 2: %v", err)
	}

	stale := projects.ProjectApplyCommit{
		Project:      domain.ProjectRecord{ID: project.ID, Name: project.Name, SpecHash: "spec-1"},
		Revision:     revision.Revision,
		SchedulerIDs: []string{"scheduler-1"},
		Agents: []domain.ProjectAgentRecord{{
			ProjectID: project.ID, AgentName: "worker", Revision: revision.Revision, SpecJSON: `{"v":1}`,
		}},
		Schedulers: []projects.SchedulerReconcileWrite{{
			Record: domain.ProjectSchedulerRecord{
				ID: "scheduler-1", ProjectID: project.ID, SchedulerID: "scheduler-1", AgentName: "worker",
				Revision: revision.Revision, Enabled: true, TriggerCount: 1, SpecJSON: `{"v":1}`,
			},
			Triggers: []domain.SchedulerTrigger{{
				SchedulerID: "scheduler-1", ID: "tick", Kind: domain.SchedulerTriggerKindInterval, IntervalMs: 3_600_000, Enabled: true,
			}},
		}},
	}
	if _, err := store.CommitProjectApply(ctx, stale); !errors.Is(err, projects.ErrRevisionConflict) {
		t.Fatalf("CommitProjectApply error = %v, want ErrRevisionConflict", err)
	}

	stored, err := store.GetProject(ctx, project.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if stored.CurrentRevision != second.Revision {
		t.Fatalf("current revision = %d, want %d", stored.CurrentRevision, second.Revision)
	}
	if stored.SpecHash != "spec-2" {
		t.Fatalf("spec hash = %q, want spec-2", stored.SpecHash)
	}
	agent, err := store.GetProjectAgent(ctx, project.ID, "worker")
	if err != nil {
		t.Fatalf("reload agent: %v", err)
	}
	if agent.Revision != second.Revision || agent.SpecJSON != `{"v":2}` {
		t.Fatalf("agent = %#v, want revision %d spec v2", agent, second.Revision)
	}
	scheduler, err := store.GetProjectScheduler(ctx, project.ID, "scheduler-1")
	if err != nil {
		t.Fatalf("reload scheduler: %v", err)
	}
	if scheduler.Revision != second.Revision || scheduler.SpecJSON != `{"v":2}` {
		t.Fatalf("scheduler = %#v, want revision %d spec v2", scheduler, second.Revision)
	}
	loaded, err := store.GetScheduler(ctx, "scheduler-1")
	if err != nil {
		t.Fatalf("reload scheduler definition: %v", err)
	}
	if len(loaded.Triggers) != 1 || loaded.Triggers[0].IntervalMs != 7_200_000 {
		t.Fatalf("triggers = %#v, want the committed 7200000 interval", loaded.Triggers)
	}
}

// TestGetProjectRevisionHidesUncommittedRevision pins that a reserved revision
// stays invisible until CommitProjectApply advances the pointer past it.
func TestGetProjectRevisionHidesUncommittedRevision(t *testing.T) {
	ctx := context.Background()
	store, project, revision := newProjectApplyFixture(t)
	seedProjectApplyChildren(t, store, project, revision.Revision)

	// Reserve revision 2 without committing it.
	second, created, err := store.AppendProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "spec-2", SpecJSON: revision.SpecJSON,
	})
	if err != nil || !created {
		t.Fatalf("append revision 2 created=%t err=%v", created, err)
	}
	if _, err := store.GetProjectRevision(ctx, project.ID, second.Revision); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetProjectRevision(uncommitted) error = %v, want ErrNotFound", err)
	}
	if got, err := store.GetProjectRevision(ctx, project.ID, revision.Revision); err != nil || got.Revision != revision.Revision {
		t.Fatalf("GetProjectRevision(committed) = %#v, %v", got, err)
	}
	// The reserved row still exists; only the pointer hides it.
	var count int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_revision WHERE project_id = ? AND revision = ?`, project.ID, second.Revision).Scan(&count); err != nil {
		t.Fatalf("count reserved revision: %v", err)
	}
	if count != 1 {
		t.Fatalf("reserved revision %d row count = %d, want 1", second.Revision, count)
	}

	// Commit revision 2 and the pointer makes it visible.
	if _, err := store.CommitProjectApply(ctx, projectApplyCommit(project, second.Revision, 7_200_000)); err != nil {
		t.Fatalf("commit revision 2: %v", err)
	}
	if got, err := store.GetProjectRevision(ctx, project.ID, second.Revision); err != nil || got.Revision != second.Revision {
		t.Fatalf("GetProjectRevision(committed 2) = %#v, %v", got, err)
	}
}

// TestCommitProjectApplyDropsReservedRevisionSkippedByPointer pins that a
// revision reserved by a failed apply is removed once a later commit advances
// the pointer past it. MAX(revision)+1 leaves a hole, so `revision <=
// current_revision` would otherwise expose a spec whose children rolled back.
func TestCommitProjectApplyDropsReservedRevisionSkippedByPointer(t *testing.T) {
	ctx := context.Background()
	store, project, revision := newProjectApplyFixture(t)
	seedProjectApplyChildren(t, store, project, revision.Revision)

	// A failed apply reserves revision 2 without committing it.
	skipped, created, err := store.AppendProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "spec-2", SpecJSON: revision.SpecJSON,
	})
	if err != nil || !created {
		t.Fatalf("append skipped revision created=%t err=%v", created, err)
	}

	// The retry reserves revision 3 and commits it.
	next, created, err := store.AppendProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "spec-3", SpecJSON: revision.SpecJSON,
	})
	if err != nil || !created {
		t.Fatalf("append committed revision created=%t err=%v", created, err)
	}
	if _, err := store.CommitProjectApply(ctx, projects.ProjectApplyCommit{
		Project:      domain.ProjectRecord{ID: project.ID, Name: project.Name, SpecHash: "spec-3"},
		Revision:     next.Revision,
		SchedulerIDs: []string{"scheduler-1"},
	}); err != nil {
		t.Fatalf("commit revision %d: %v", next.Revision, err)
	}

	if _, err := store.GetProjectRevision(ctx, project.ID, skipped.Revision); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetProjectRevision(skipped %d) error = %v, want ErrNotFound", skipped.Revision, err)
	}
	if got, err := store.GetProjectRevision(ctx, project.ID, next.Revision); err != nil || got.Revision != next.Revision {
		t.Fatalf("GetProjectRevision(committed %d) = %#v, %v", next.Revision, got, err)
	}
	var count int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_revision WHERE project_id = ? AND revision = ?`, project.ID, skipped.Revision).Scan(&count); err != nil {
		t.Fatalf("count skipped revision: %v", err)
	}
	if count != 0 {
		t.Fatalf("project_revision still has the skipped revision %d", skipped.Revision)
	}
}

// TestCommitProjectApplyDisablesSchedulerMissedByPlan pins the authoritative
// sweep: a scheduler enabled when the plan ran but absent from the commit's
// spec must be disabled by the commit transaction, not left enabled on an
// older revision.
func TestCommitProjectApplyDisablesSchedulerMissedByPlan(t *testing.T) {
	ctx := context.Background()
	store, project, revision := newProjectApplyFixture(t)
	seedProjectApplyChildren(t, store, project, revision.Revision)

	second, created, err := store.AppendProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "spec-2", SpecJSON: revision.SpecJSON,
	})
	if err != nil || !created {
		t.Fatalf("append revision 2 created=%t err=%v", created, err)
	}
	// The plan for revision 2 saw no scheduler at all: the changed set and the
	// spec set are both empty, but scheduler-1 is still enabled from revision 1.
	if _, err := store.CommitProjectApply(ctx, projects.ProjectApplyCommit{
		Project:  domain.ProjectRecord{ID: project.ID, Name: project.Name, SpecHash: "spec-2"},
		Revision: second.Revision,
		Agents: []domain.ProjectAgentRecord{{
			ProjectID: project.ID, AgentName: "worker", Revision: second.Revision, SpecJSON: `{"v":2}`,
		}},
	}); err != nil {
		t.Fatalf("commit revision 2: %v", err)
	}

	stored, err := store.GetProject(ctx, project.ID)
	if err != nil {
		t.Fatalf("reload project: %v", err)
	}
	if stored.CurrentRevision != second.Revision {
		t.Fatalf("current revision = %d, want %d", stored.CurrentRevision, second.Revision)
	}
	scheduler, err := store.GetProjectScheduler(ctx, project.ID, "scheduler-1")
	if err != nil {
		t.Fatalf("reload scheduler: %v", err)
	}
	if scheduler.Enabled {
		t.Fatalf("scheduler enabled = true, want the sweep to disable it")
	}
}

// TestCommitProjectApplyKeepsPlannedSchedulerEnabled is the control: a
// scheduler the spec still declares stays enabled even though the commit
// changes nothing.
func TestCommitProjectApplyKeepsPlannedSchedulerEnabled(t *testing.T) {
	ctx := context.Background()
	store, project, revision := newProjectApplyFixture(t)
	seedProjectApplyChildren(t, store, project, revision.Revision)

	second, created, err := store.AppendProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "spec-2", SpecJSON: revision.SpecJSON,
	})
	if err != nil || !created {
		t.Fatalf("append revision 2 created=%t err=%v", created, err)
	}
	before, err := store.GetProjectScheduler(ctx, project.ID, "scheduler-1")
	if err != nil {
		t.Fatalf("load scheduler: %v", err)
	}
	if _, err := store.CommitProjectApply(ctx, projects.ProjectApplyCommit{
		Project:      domain.ProjectRecord{ID: project.ID, Name: project.Name, SpecHash: "spec-2"},
		Revision:     second.Revision,
		SchedulerIDs: []string{"scheduler-1"},
	}); err != nil {
		t.Fatalf("commit revision 2: %v", err)
	}
	scheduler, err := store.GetProjectScheduler(ctx, project.ID, "scheduler-1")
	if err != nil {
		t.Fatalf("reload scheduler: %v", err)
	}
	if !scheduler.Enabled {
		t.Fatal("scheduler enabled = false, want the spec's scheduler to stay enabled")
	}
	if !scheduler.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("updated_at = %v, want %v (an unchanged row must not be rewritten)", scheduler.UpdatedAt, before.UpdatedAt)
	}
}

// TestCommitProjectApplyCommitsVolumeLinks pins that the project's volume
// mapping moves with the revision pointer. The volume rows exist before the
// transaction, but the mapping from spec key to volume must commit with the
// pointer: a failed apply may not leave the previous revision pointing at the
// new volumes.
func TestCommitProjectApplyCommitsVolumeLinks(t *testing.T) {
	tests := []struct {
		name       string
		failCommit bool
	}{
		{name: "failed apply keeps the previous mapping", failCommit: true},
		{name: "successful apply replaces the mapping"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store, project, revision := newProjectApplyFixture(t)
			seedProjectApplyChildren(t, store, project, revision.Revision)
			original, err := store.CreateVolume(ctx, domain.VolumeRecord{Name: "original-data", Driver: domain.VolumeDriverLocal})
			if err != nil {
				t.Fatalf("create original volume: %v", err)
			}
			replacement, err := store.CreateVolume(ctx, domain.VolumeRecord{Name: "replacement-data", Driver: domain.VolumeDriverLocal})
			if err != nil {
				t.Fatalf("create replacement volume: %v", err)
			}
			if err := store.ReplaceProjectVolumes(ctx, project.ID, map[string]domain.ProjectVolumeLink{
				"data": {VolumeID: original.ID},
			}); err != nil {
				t.Fatalf("seed project volumes: %v", err)
			}
			if tt.failCommit {
				// Fail a write that runs after the volume mapping: the volume
				// replacement must roll back with the rest of the apply.
				if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER fail_apply BEFORE INSERT ON scheduler_trigger BEGIN SELECT RAISE(ABORT, 'injected trigger failure'); END`); err != nil {
					t.Fatalf("install failure trigger: %v", err)
				}
			}

			second, created, err := store.AppendProjectRevision(ctx, domain.ProjectRevisionRecord{
				ProjectID: project.ID, SpecHash: "spec-2", SpecJSON: revision.SpecJSON,
			})
			if err != nil || !created {
				t.Fatalf("append revision 2 created=%t err=%v", created, err)
			}
			commit := projectApplyCommit(project, second.Revision, 7_200_000)
			commit.VolumeLinks = map[string]domain.ProjectVolumeLink{
				"data": {VolumeID: replacement.ID},
			}
			if _, err := store.CommitProjectApply(ctx, commit); (err != nil) != tt.failCommit {
				t.Fatalf("CommitProjectApply error = %v, want failure %t", err, tt.failCommit)
			}
			if tt.failCommit {
				stored, err := store.GetProject(ctx, project.ID)
				if err != nil {
					t.Fatalf("reload project: %v", err)
				}
				if stored.CurrentRevision != revision.Revision {
					t.Fatalf("current revision = %d, want %d", stored.CurrentRevision, revision.Revision)
				}
			}

			links, err := store.ListProjectVolumes(ctx, project.ID)
			if err != nil {
				t.Fatalf("list project volumes: %v", err)
			}
			want := replacement.ID
			if tt.failCommit {
				want = original.ID
			}
			if links["data"].ID != want {
				t.Fatalf("project volume data = %q, want %q", links["data"].ID, want)
			}
		})
	}
}

func newProjectApplyFixture(t *testing.T) (*ConfigStore, domain.ProjectRecord, domain.ProjectRevisionRecord) {
	t.Helper()
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	project, err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "project-apply", Name: "project-apply"})
	if err != nil {
		t.Fatalf("upsert project: %v", err)
	}
	specJSON, err := (&compose.NormalizedProjectSpec{Name: project.Name, Agents: []compose.NormalizedAgentSpec{{
		Name: "worker", Enabled: true, Provider: "codex",
		Scheduler: &compose.NormalizedSchedulerSpec{Enabled: true, Script: "function main() {}"},
	}}}).MarshalCanonicalJSON(false)
	if err != nil {
		t.Fatalf("marshal project spec: %v", err)
	}
	revision, created, err := store.SaveProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "spec-1", SpecJSON: string(specJSON),
	})
	if err != nil || !created {
		t.Fatalf("save revision created=%t err=%v", created, err)
	}
	return store, project, revision
}

func seedProjectApplyChildren(t *testing.T, store *ConfigStore, project domain.ProjectRecord, revision int64) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.UpsertProjectAgent(ctx, domain.ProjectAgentRecord{
		ProjectID: project.ID, AgentName: "worker", Revision: revision, SpecJSON: `{"v":1}`,
	}); err != nil {
		t.Fatalf("upsert project agent: %v", err)
	}
	scheduler, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: "scheduler-1", ProjectID: project.ID, SchedulerID: "scheduler-1", AgentName: "worker",
		Revision: revision, Enabled: true, TriggerCount: 1, SpecJSON: `{"v":1}`,
	})
	if err != nil {
		t.Fatalf("upsert project scheduler: %v", err)
	}
	if _, err := store.ReplaceSchedulerTriggers(ctx, scheduler.ID, []domain.SchedulerTrigger{{
		SchedulerID: scheduler.ID, ID: "tick", Kind: domain.SchedulerTriggerKindInterval, IntervalMs: 3_600_000, Enabled: true,
	}}); err != nil {
		t.Fatalf("replace scheduler triggers: %v", err)
	}
}

func projectApplyCommit(project domain.ProjectRecord, revision int64, intervalMs int64) projects.ProjectApplyCommit {
	return projects.ProjectApplyCommit{
		Project:      domain.ProjectRecord{ID: project.ID, Name: project.Name, SpecHash: "spec-2"},
		Revision:     revision,
		SchedulerIDs: []string{"scheduler-1"},
		Agents: []domain.ProjectAgentRecord{{
			ProjectID: project.ID, AgentName: "worker", Revision: revision, SpecJSON: `{"v":2}`,
		}},
		Schedulers: []projects.SchedulerReconcileWrite{{
			Record: domain.ProjectSchedulerRecord{
				ID: "scheduler-1", ProjectID: project.ID, SchedulerID: "scheduler-1", AgentName: "worker",
				Revision: revision, Enabled: true, TriggerCount: 1, SpecJSON: `{"v":2}`,
			},
			Triggers: []domain.SchedulerTrigger{{
				SchedulerID: "scheduler-1", ID: "tick", Kind: domain.SchedulerTriggerKindInterval, IntervalMs: intervalMs, Enabled: true,
			}},
		}},
	}
}
