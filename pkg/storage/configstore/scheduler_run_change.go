package configstore

import (
	"context"
	"fmt"
	"strings"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/chaitin/agent-compose/ent/dao"
	"github.com/chaitin/agent-compose/ent/dao/schedulerevent"
	"github.com/chaitin/agent-compose/ent/dao/schedulerrun"
	"github.com/chaitin/agent-compose/ent/dao/schedulerrunchangecounter"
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
func nextSchedulerRunChangeSeq(ctx context.Context, tx *dao.Tx) (int64, error) {
	if err := tx.SchedulerRunChangeCounter.Create().
		SetID(schedulerRunChangeCounterID).
		SetValue(1).
		OnConflict(entsql.ConflictColumns(schedulerrunchangecounter.FieldID)).
		AddValue(1).
		Exec(ctx); err != nil {
		return 0, fmt.Errorf("advance scheduler run change sequence: %w", err)
	}
	counter, err := tx.SchedulerRunChangeCounter.Get(ctx, schedulerRunChangeCounterID)
	if err != nil {
		return 0, fmt.Errorf("read advanced scheduler run change sequence: %w", err)
	}
	return counter.Value, nil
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

// addSchedulerEventChangingRun inserts an event that links a sandbox to a run.
// sandbox_ids is derived from these events, so the first link of a sandbox to
// a run changes what StreamSchedulerRuns returns and advances the run's
// change_seq in the same transaction. Repeating an existing link does not.
func (s *schedulerStore) addSchedulerEventChangingRun(ctx context.Context, event domain.SchedulerEvent) error {
	schedulerID := strings.TrimSpace(event.SchedulerID)
	runID := strings.TrimSpace(event.RunID)
	sandboxID := strings.TrimSpace(event.LinkedSandboxID)
	return helper.WithTx(ctx, s.client, func(tx *dao.Tx) error {
		linked, err := tx.SchedulerEvent.Query().Where(
			schedulerevent.LinkedSandboxIDNEQ(""),
			schedulerevent.LinkedSandboxIDEQ(sandboxID),
			schedulerevent.IDEQ(schedulerID),
			schedulerevent.SchedulerRunIDEQ(runID),
		).Exist(ctx)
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
