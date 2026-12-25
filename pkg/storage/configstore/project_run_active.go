package configstore

import (
	"context"
	"fmt"
	"strings"

	"github.com/chaitin/agent-compose/ent/dao/projectrun"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// ActiveProjectRunsForSandbox lists the project runs that still own a sandbox:
// runs in pending or running state, plus runs whose terminal completion is
// staged but not finalized. Removing a sandbox under such a run strands the run
// on a missing runtime.
func (s *projectStore) ActiveProjectRunsForSandbox(ctx context.Context, sandboxID string) ([]string, error) {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return nil, nil
	}
	// Kept as SQL: a read-model query over project_run with an EXISTS probe of
	// project_run_completion; ent has no edge between the mirrored tables. The
	// sandbox_id index serves the outer filter.
	rows, err := s.db.QueryContext(ctx, `SELECT r.run_id FROM project_run r
		WHERE r.sandbox_id = ?
		  AND (r.status IN (?, ?)
		       OR EXISTS (SELECT 1 FROM project_run_completion c WHERE c.run_id = r.run_id))
		ORDER BY r.run_id`, sandboxID, domain.ProjectRunStatusPending, domain.ProjectRunStatusRunning)
	if err != nil {
		return nil, fmt.Errorf("query active project runs for sandbox %s: %w", sandboxID, err)
	}
	defer func() { _ = rows.Close() }()
	var runIDs []string
	for rows.Next() {
		var runID string
		if err := rows.Scan(&runID); err != nil {
			return nil, fmt.Errorf("scan active project run for sandbox %s: %w", sandboxID, err)
		}
		runIDs = append(runIDs, runID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list active project runs for sandbox %s: %w", sandboxID, err)
	}
	return runIDs, nil
}

// HasLiveDetachedProjectRun protects a surviving guest process before its
// follower has reacquired the in-memory execution reference. A staged terminal
// completion already owns cleanup and no longer protects its own sandbox.
func (s *projectStore) HasLiveDetachedProjectRun(ctx context.Context, sandboxID string) (bool, error) {
	return s.client.ProjectRun.Query().Where(
		projectrun.SandboxIDEQ(sandboxID), projectrun.StatusEQ(domain.ProjectRunStatusRunning),
		projectrun.DetachEQ(1), projectrun.ExecutionIDNEQ(""), withoutStagedCompletion,
	).Exist(ctx)
}
