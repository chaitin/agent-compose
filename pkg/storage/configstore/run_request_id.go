package configstore

import (
	"context"
	"fmt"

	"github.com/chaitin/agent-compose/ent/dao"
	"github.com/chaitin/agent-compose/ent/dao/projectrun"
	"github.com/chaitin/agent-compose/ent/dao/schedulerrun"
	"github.com/chaitin/agent-compose/internal/projects"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/storage/dialect"
)

func requestIDConflict() error {
	return domain.ClassifyError(domain.ErrAlreadyExists, "client_request_id belongs to another execution", nil)
}

// The coordinator finds retries by stable ID before resolving the input.
// Keep that ID consistent with the indexed key on both creation paths.
func checkProjectRunRequestID(ctx context.Context, client *dao.Client, d dialect.Dialect, run ProjectRunRecord) error {
	key := run.ClientRequestID
	if key == "" {
		return nil
	}
	id, err := projects.StableProjectRunID(run.ProjectID, run.AgentName, run.Source, key)
	if err != nil || id != run.RunID {
		return domain.ClassifyError(domain.ErrInvalidArgument, "run id does not match client_request_id", err)
	}
	return checkRunRequestID(ctx, client, d, key, runRequestOwner{AgentRunID: id})
}

type runRequestOwner struct {
	AgentRunID     string
	SchedulerRunID string
}

// Both run tables share a single key space for as long as a run is retained.
// This check and the insert must use the same transaction. SQLite uses BEGIN
// IMMEDIATE; PostgreSQL needs a transaction lock even when no row exists yet.
func checkRunRequestID(ctx context.Context, client *dao.Client, d dialect.Dialect, key string, owner runRequestOwner) error {
	if key == "" {
		return nil
	}
	if d != nil && d.Name() == dialect.NamePostgres {
		// Kept as SQL: ent has no transaction-scoped advisory lock primitive.
		if _, err := client.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key); err != nil {
			return fmt.Errorf("lock run request key: %w", err)
		}
	}
	// Exclude only the caller's own run, not the same ID in the other table.
	taken, err := client.SchedulerRun.Query().
		Where(schedulerrun.ClientRequestIDEQ(key), schedulerrun.IDNEQ(owner.SchedulerRunID)).Exist(ctx)
	if err != nil {
		return fmt.Errorf("check scheduler run request key: %w", err)
	}
	if taken {
		return requestIDConflict()
	}
	taken, err = client.ProjectRun.Query().
		Where(projectrun.ClientRequestIDEQ(key), projectrun.IDNEQ(owner.AgentRunID)).Exist(ctx)
	if err != nil {
		return fmt.Errorf("check agent run request key: %w", err)
	}
	if taken {
		return requestIDConflict()
	}
	return nil
}
