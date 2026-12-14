package configstore

import (
	"context"
	"fmt"
	"strings"

	"github.com/chaitin/agent-compose/ent/dao/eventdelivery"
	"github.com/chaitin/agent-compose/ent/dao/eventsandboxlink"
	"github.com/chaitin/agent-compose/ent/dao/schedulerevent"
	"github.com/chaitin/agent-compose/ent/dao/schedulerrun"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// RollbackSchedulerRun removes a run that an event batch prepared but never
// settled. The run did not execute, so the stable event run id must not survive
// into the next delivery: pendingTargets would treat the delivery as already
// run. Deleting the run and the projection written while preparing it lets the
// next attempt prepare it again.
//
// Only a still-running event run can be removed. A terminal status means some
// other owner already executed or settled it, and no row is touched.
func (s *schedulerStore) RollbackSchedulerRun(ctx context.Context, run domain.SchedulerRunSummary) (bool, error) {
	schedulerID := strings.TrimSpace(run.SchedulerID)
	runID := strings.TrimSpace(run.ID)
	if schedulerID == "" || runID == "" {
		return false, fmt.Errorf("rollback scheduler run requires scheduler and run id")
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return false, fmt.Errorf("begin scheduler run rollback: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	client := tx.Client()
	removed, err := client.SchedulerRun.Delete().
		Where(
			schedulerrun.IDEQ(runID),
			schedulerrun.SchedulerIDEQ(schedulerID),
			schedulerrun.TriggerIDNEQ(""),
			schedulerrun.StatusEQ(domain.SchedulerRunStatusRunning),
		).
		Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("delete scheduler run %s/%s: %w", schedulerID, runID, err)
	}
	if removed == 0 {
		return false, nil
	}
	if _, err := client.EventSandboxLink.Delete().
		Where(eventsandboxlink.SchedulerIDEQ(schedulerID), eventsandboxlink.SchedulerRunIDEQ(runID)).
		Exec(ctx); err != nil {
		return false, fmt.Errorf("delete rolled back scheduler run sandbox links %s/%s: %w", schedulerID, runID, err)
	}
	if _, err := client.EventDelivery.Delete().
		Where(eventdelivery.SchedulerIDEQ(schedulerID), eventdelivery.SchedulerRunIDEQ(runID)).
		Exec(ctx); err != nil {
		return false, fmt.Errorf("delete rolled back scheduler run deliveries %s/%s: %w", schedulerID, runID, err)
	}
	if _, err := client.SchedulerEvent.Delete().
		Where(schedulerevent.IDEQ(schedulerID), schedulerevent.SchedulerRunIDEQ(runID)).
		Exec(ctx); err != nil {
		return false, fmt.Errorf("delete rolled back scheduler run events %s/%s: %w", schedulerID, runID, err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit scheduler run rollback: %w", err)
	}
	return true, nil
}
