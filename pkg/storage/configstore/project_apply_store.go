package configstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/chaitin/agent-compose/ent/dao/projectscheduler"
	"github.com/chaitin/agent-compose/internal/projects"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// CommitProjectApply writes the project row, every agent, the project's volume
// links, every reconciled scheduler, and the current_revision pointer in one
// transaction. A failure anywhere leaves the previously committed revision
// fully intact.
func (s *projectStore) CommitProjectApply(ctx context.Context, commit projects.ProjectApplyCommit) (projects.ProjectApplyResult, error) {
	if commit.Revision <= 0 {
		return projects.ProjectApplyResult{}, fmt.Errorf("project revision is required")
	}
	project, err := projects.NormalizeRecord(commit.Project)
	if err != nil {
		return projects.ProjectApplyResult{}, err
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return projects.ProjectApplyResult{}, fmt.Errorf("get project apply conn: %w", err)
	}
	// Close on every exit path; the explicit Close after the commit releases the
	// connection before the read-back because the store may be limited to one
	// connection.
	defer func() { _ = conn.Close() }()
	// Kept as SQL: SQLite takes its write lock with BEGIN IMMEDIATE, and
	// PostgreSQL serializes the first write (the project upsert below) on the
	// project row, before any child is written. Two applies therefore cannot
	// interleave their children and pointer. An ent transaction begins deferred
	// and cannot keep the raw statements below on this explicitly reserved
	// connection.
	if _, err := conn.ExecContext(ctx, s.dialect.BeginWriteStatement()); err != nil {
		return projects.ProjectApplyResult{}, fmt.Errorf("begin project apply tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()
	client := newEntConnClient(s.dialect, conn)

	// Read the pointer before the upsert: a first insert writes current_revision,
	// while the ON CONFLICT branch leaves it alone, so this is the only place that
	// sees the revision the commit is about to advance past. The read takes the
	// project row lock (BEGIN IMMEDIATE already holds SQLite's write lock;
	// PostgreSQL needs FOR UPDATE) so another apply cannot commit between this
	// read, the CAS below, and the skipped-revision sweep.
	var oldRevision int64
	if err := conn.QueryRowContext(ctx, `SELECT current_revision FROM project WHERE id = ?`+s.dialect.ForUpdateClause(), project.ID).Scan(&oldRevision); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return projects.ProjectApplyResult{}, fmt.Errorf("load project revision pointer %s: %w", project.ID, err)
		}
		oldRevision = 0
	}
	project.CurrentRevision = commit.Revision
	if _, err := upsertProjectRow(ctx, conn, project); err != nil {
		return projects.ProjectApplyResult{}, err
	}
	for _, agent := range commit.Agents {
		if _, err := upsertProjectAgentRecord(ctx, client, agent); err != nil {
			return projects.ProjectApplyResult{}, err
		}
	}
	// The volume records were created before this transaction, but the mapping
	// from spec key to volume commits here with the pointer: replacing it in its
	// own transaction would let a failed apply leave the previous revision
	// preparing runs against the new volumes.
	if err := replaceProjectVolumeLinks(ctx, client, project.ID, commit.VolumeLinks); err != nil {
		return projects.ProjectApplyResult{}, fmt.Errorf("replace project volumes %s: %w", project.ID, err)
	}
	for _, write := range commit.Schedulers {
		if _, err := upsertProjectSchedulerRecord(ctx, client, write.Record); err != nil {
			return projects.ProjectApplyResult{}, err
		}
		if _, err := replaceSchedulerTriggers(ctx, client, write.Record.ID, write.Triggers, write.Reschedule); err != nil {
			return projects.ProjectApplyResult{}, err
		}
	}
	// PlanSchedulerReconcile runs outside this transaction, so a scheduler that
	// another apply enabled between planning and commit is not in Writes, and a
	// scheduler that dropped out of the spec has no removal write at all.
	// SchedulerIDs is the full set the spec declares, not the changed set:
	// sweeping against Writes would also disable schedulers the spec left
	// unchanged. Disabling every enabled row outside SchedulerIDs makes the
	// committed enabled set authoritative. Rows the user disabled through the
	// API stay untouched because only enabled=1 rows are updated.
	sweep := client.ProjectScheduler.Update().
		Where(projectscheduler.ProjectIDEQ(project.ID), projectscheduler.EnabledEQ(1))
	if len(commit.SchedulerIDs) > 0 {
		sweep = sweep.Where(projectscheduler.IDNotIn(commit.SchedulerIDs...))
	}
	if _, err := sweep.SetEnabled(0).SetUpdatedAt(time.Now().UTC().Unix()).Save(ctx); err != nil {
		return projects.ProjectApplyResult{}, fmt.Errorf("disable project schedulers missing from apply %s: %w", project.ID, err)
	}
	// Kept as SQL: the pointer advance is the commit point of the apply and must
	// share the reserved connection with the child writes above. The
	// current_revision comparison keeps the pointer monotonic: an apply that
	// reserved an older revision than the one already committed must not move it
	// backwards. Equality is allowed so an unchanged spec can be replayed.
	result, err := conn.ExecContext(ctx, `UPDATE project SET current_revision = ?, spec_hash = ?, updated_at = ?, removed_at = 0 WHERE id = ? AND current_revision <= ?`,
		commit.Revision, project.SpecHash, time.Now().UTC().Unix(), project.ID, commit.Revision)
	if err != nil {
		return projects.ProjectApplyResult{}, fmt.Errorf("advance project revision pointer %s: %w", project.ID, err)
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		// The upsert above guarantees the row exists, so a zero-row update means
		// the pointer already advanced past this revision. Read it back to keep
		// the missing-row error distinct, then fail with a conflict; the deferred
		// ROLLBACK undoes every child write of this apply.
		var current int64
		if err := conn.QueryRowContext(ctx, `SELECT current_revision FROM project WHERE id = ?`, project.ID).Scan(&current); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return projects.ProjectApplyResult{}, domain.ResourceError(domain.ErrNotFound, "project", project.ID, fmt.Sprintf("project %s not found", project.ID), nil)
			}
			return projects.ProjectApplyResult{}, fmt.Errorf("load project revision pointer %s: %w", project.ID, err)
		}
		return projects.ProjectApplyResult{}, fmt.Errorf("%w: project %s current revision %d is ahead of revision %d", projects.ErrRevisionConflict, project.ID, current, commit.Revision)
	}
	// Kept as SQL: the sweep must share the reserved transaction with the pointer
	// advance. AppendProjectRevision allocates with MAX(revision)+1, so a failed
	// apply leaves a reserved row behind. Once a later apply advances the pointer
	// past it, `revision <= current_revision` alone would expose that
	// never-committed spec, so the skipped rows are removed here. The pointer was
	// read and the CAS ran under the project row lock, so an apply that reserved
	// a number in (oldRevision, commit.Revision) cannot have committed: its CAS
	// runs after this commit and fails with a conflict, rolling back its whole
	// transaction. Rows at or above commit.Revision are other reservations and
	// stay untouched.
	if _, err := conn.ExecContext(ctx, `DELETE FROM project_revision WHERE project_id = ? AND revision > ? AND revision < ?`,
		project.ID, oldRevision, commit.Revision); err != nil {
		return projects.ProjectApplyResult{}, fmt.Errorf("drop skipped project revisions %s: %w", project.ID, err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return projects.ProjectApplyResult{}, fmt.Errorf("commit project apply tx: %w", err)
	}
	committed = true
	_ = conn.Close()

	stored, err := s.GetProject(ctx, project.ID)
	if err != nil {
		return projects.ProjectApplyResult{}, fmt.Errorf("reload applied project %s: %w", project.ID, err)
	}
	agents, err := s.ListProjectAgents(ctx, project.ID)
	if err != nil {
		return projects.ProjectApplyResult{}, err
	}
	schedulers, err := s.ListProjectSchedulers(ctx, project.ID)
	if err != nil {
		return projects.ProjectApplyResult{}, err
	}
	return projects.ProjectApplyResult{Project: stored, Agents: agents, Schedulers: schedulers}, nil
}
