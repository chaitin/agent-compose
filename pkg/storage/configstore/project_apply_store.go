package configstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/chaitin/agent-compose/internal/projects"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// CommitProjectApply writes the project row, every agent, every reconciled
// scheduler, and the current_revision pointer in one transaction. A failure
// anywhere leaves the previously committed revision fully intact.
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
	// Kept as SQL: the commit reserves SQLite's write lock with BEGIN IMMEDIATE
	// (and locks the project row on PostgreSQL) before the first child write, so
	// two applies cannot interleave their children and pointer. An ent
	// transaction begins deferred and cannot keep the raw statements below on
	// this explicitly reserved connection.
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

	project.CurrentRevision = commit.Revision
	if _, err := upsertProjectRow(ctx, conn, project); err != nil {
		return projects.ProjectApplyResult{}, err
	}
	for _, agent := range commit.Agents {
		if _, err := upsertProjectAgentRecord(ctx, client, agent); err != nil {
			return projects.ProjectApplyResult{}, err
		}
	}
	for _, write := range commit.Schedulers {
		if _, err := upsertProjectSchedulerRecord(ctx, client, write.Record); err != nil {
			return projects.ProjectApplyResult{}, err
		}
		if _, err := replaceSchedulerTriggers(ctx, client, write.Record.ID, write.Triggers, write.Reschedule); err != nil {
			return projects.ProjectApplyResult{}, err
		}
	}
	for _, removal := range commit.RemovedSchedulers {
		if _, err := setProjectSchedulerEnabledRecord(ctx, client, removal.ProjectID, removal.SchedulerID, false); err != nil {
			// A scheduler that vanished between planning and commit is already
			// in the state the apply wants.
			if errors.Is(err, domain.ErrNotFound) {
				continue
			}
			return projects.ProjectApplyResult{}, err
		}
	}
	// Kept as SQL: the pointer advance is the commit point of the apply and must
	// share the reserved connection with the child writes above.
	result, err := conn.ExecContext(ctx, `UPDATE project SET current_revision = ?, spec_hash = ?, updated_at = ?, removed_at = 0 WHERE id = ?`,
		commit.Revision, project.SpecHash, time.Now().UTC().Unix(), project.ID)
	if err != nil {
		return projects.ProjectApplyResult{}, fmt.Errorf("advance project revision pointer %s: %w", project.ID, err)
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		return projects.ProjectApplyResult{}, domain.ResourceError(domain.ErrNotFound, "project", project.ID, fmt.Sprintf("project %s not found", project.ID), nil)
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
