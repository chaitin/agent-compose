package configstore

import (
	"context"
	"fmt"
	"strings"

	"github.com/chaitin/agent-compose/ent/dao"
	"github.com/chaitin/agent-compose/ent/dao/schedulerevent"
	"github.com/chaitin/agent-compose/ent/dao/schedulerrun"
	"github.com/chaitin/agent-compose/ent/helper"
	"github.com/chaitin/agent-compose/pkg/idset"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

// schedulerRunChangeCounterID is the only row of scheduler_run_change_counter.
const schedulerRunChangeCounterID = 1

// withSchedulerRunChange runs write inside one transaction after taking the
// next change sequence. Incrementing the counter row locks it until commit, so
// a later transaction always receives a larger value and commits after this
// one: readers that saw change_seq N can never later observe a newly committed
// write numbered below N.
func (s *schedulerStore) withSchedulerRunChange(ctx context.Context, write func(tx *dao.Tx, changeSeq int64) error) error {
	return helper.WithTx(ctx, s.client, func(tx *dao.Tx) error {
		changeSeq, err := nextSchedulerRunChangeSeq(ctx, tx)
		if err != nil {
			return err
		}
		return write(tx, changeSeq)
	})
}

// nextSchedulerRunChangeSeq increments the counter row, creating it on the
// first write. The migration does not seed the row so that an empty database
// stays empty (pgcopy requires an empty target).
//
// Kept as SQL: ent's OnConflict builder cannot return the incremented non-ID
// value in one statement; RETURNING avoids a second round trip while holding
// the single-row counter lock on PostgreSQL.
func nextSchedulerRunChangeSeq(ctx context.Context, tx *dao.Tx) (int64, error) {
	rows, err := tx.Client().QueryContext(ctx, `INSERT INTO scheduler_run_change_counter(singleton, value)
VALUES (1, 1)
ON CONFLICT(singleton) DO UPDATE SET value = scheduler_run_change_counter.value + 1
RETURNING value`)
	if err != nil {
		return 0, fmt.Errorf("advance scheduler run change sequence: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, fmt.Errorf("read advanced scheduler run change sequence: %w", err)
		}
		return 0, fmt.Errorf("read advanced scheduler run change sequence: no row returned")
	}
	var value int64
	if err := rows.Scan(&value); err != nil {
		return 0, fmt.Errorf("scan advanced scheduler run change sequence: %w", err)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("read advanced scheduler run change sequence: %w", err)
	}
	return value, nil
}

// CurrentSchedulerRunChangeSeq returns the last committed change sequence, or
// zero before the first scheduler run write.
func (s *schedulerStore) CurrentSchedulerRunChangeSeq(ctx context.Context) (int64, error) {
	counter, err := s.client.SchedulerRunChangeCounter.Get(ctx, schedulerRunChangeCounterID)
	if dao.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read scheduler run change sequence: %w", err)
	}
	return counter.Value, nil
}

func schedulerRunSandboxLinked(ctx context.Context, client *dao.Client, schedulerID, runID, sandboxID string) (bool, error) {
	return client.SchedulerEvent.Query().Where(
		schedulerevent.LinkedSandboxIDNEQ(""),
		schedulerevent.LinkedSandboxIDEQ(sandboxID),
		schedulerevent.IDEQ(schedulerID),
		schedulerevent.SchedulerRunIDEQ(runID),
	).Exist(ctx)
}

// addSchedulerEventChangingRun inserts an event that links a sandbox to a run.
// sandbox_ids is derived from these events, so the first link of a sandbox to
// a run changes what StreamSchedulerRuns returns and advances the run's
// change_seq in the same transaction. Repeating an existing link skips the
// transaction and counter update because sandbox links are append-only while a
// run is retained.
func (s *schedulerStore) addSchedulerEventChangingRun(ctx context.Context, event domain.SchedulerEvent) error {
	schedulerID := strings.TrimSpace(event.SchedulerID)
	runID := strings.TrimSpace(event.RunID)
	sandboxID := strings.TrimSpace(event.LinkedSandboxID)
	linked, err := schedulerRunSandboxLinked(ctx, s.client, schedulerID, runID, sandboxID)
	if err != nil {
		return fmt.Errorf("check scheduler run sandbox link %s/%s: %w", schedulerID, runID, err)
	}
	if linked {
		return createSchedulerEvent(ctx, s.client, event)
	}
	return helper.WithTx(ctx, s.client, func(tx *dao.Tx) error {
		linked, err := schedulerRunSandboxLinked(ctx, tx.Client(), schedulerID, runID, sandboxID)
		if err != nil {
			return fmt.Errorf("check scheduler run sandbox link %s/%s: %w", schedulerID, runID, err)
		}
		if err := createSchedulerEvent(ctx, tx.Client(), event); err != nil {
			return err
		}
		if linked {
			return nil
		}
		changeSeq, err := nextSchedulerRunChangeSeq(ctx, tx)
		if err != nil {
			return err
		}
		// A run that is not recorded (yet) has nothing to re-emit; the event
		// itself is still kept.
		if _, err := tx.SchedulerRun.Update().
			Where(schedulerrun.SchedulerIDEQ(schedulerID), schedulerrun.IDEQ(runID)).
			SetChangeSeq(changeSeq).
			Save(ctx); err != nil {
			return fmt.Errorf("advance scheduler run %s/%s change sequence: %w", schedulerID, runID, err)
		}
		return nil
	})
}

// ListSchedulerRunsChangedAfter returns current rows within the filter's
// change sequence bounds, oldest change first. This is not a historical snapshot:
// a row updated beyond ThroughChangeSeq is returned by a later scan instead.
func (s *schedulerStore) ListSchedulerRunsChangedAfter(ctx context.Context, filter schedulers.SchedulerRunChangeFilter) ([]domain.SchedulerRunSummary, error) {
	schedulerIDs := idset.Normalize(filter.SchedulerIDs)
	if len(schedulerIDs) == 0 {
		return []domain.SchedulerRunSummary{}, nil
	}
	if filter.Limit <= 0 {
		filter.Limit = 50
	}
	query := s.client.SchedulerRun.Query().Where(
		schedulerrun.SchedulerIDIn(schedulerIDs...),
		schedulerrun.ChangeSeqGT(filter.AfterChangeSeq),
		schedulerrun.ChangeSeqLTE(filter.ThroughChangeSeq),
	)
	if filter.RequireTrigger {
		query = query.Where(schedulerrun.TriggerIDNEQ(""))
	}
	if triggerID := strings.TrimSpace(filter.TriggerID); triggerID != "" {
		query = query.Where(schedulerrun.TriggerIDEQ(triggerID))
	}
	entities, err := query.
		Order(dao.Asc(schedulerrun.FieldChangeSeq, schedulerrun.FieldSchedulerID, schedulerrun.FieldID)).
		Limit(filter.Limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query changed scheduler runs: %w", err)
	}
	items := make([]domain.SchedulerRunSummary, 0, len(entities))
	for _, entity := range entities {
		items = append(items, schedulerRunFromEntity(entity))
	}
	return items, nil
}
