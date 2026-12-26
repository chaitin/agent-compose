package configstore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/chaitin/agent-compose/ent/dao"
	"github.com/chaitin/agent-compose/ent/dao/eventdelivery"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// GetEventDelivery returns the delivery projection of one topic event to one
// scheduler trigger. found is false when the event never reached the trigger.
func (s *eventStore) GetEventDelivery(ctx context.Context, eventID, schedulerID, triggerID string) (domain.EventDelivery, bool, error) {
	entity, err := s.client.EventDelivery.Query().Where(
		eventdelivery.IDEQ(strings.TrimSpace(eventID)),
		eventdelivery.SchedulerIDEQ(strings.TrimSpace(schedulerID)),
		eventdelivery.TriggerIDEQ(strings.TrimSpace(triggerID)),
	).Only(ctx)
	if err != nil {
		if dao.IsNotFound(err) {
			return domain.EventDelivery{}, false, nil
		}
		return domain.EventDelivery{}, false, fmt.Errorf("query event delivery: %w", err)
	}
	return eventDeliveryFromEntity(entity), true, nil
}

// MarkEventDeliveryFailedByRun marks non-succeeded deliveries recorded for a
// scheduler run as run_failed. Startup recovery uses this for pre-v29
// interrupted runs whose scheduler_run.trigger_event_id is empty, avoiding any
// fallback parsing of untrusted payload_json.
func (s *eventStore) MarkEventDeliveryFailedByRun(ctx context.Context, schedulerID, runID, errText string) error {
	schedulerID = strings.TrimSpace(schedulerID)
	runID = strings.TrimSpace(runID)
	if schedulerID == "" || runID == "" {
		return nil
	}
	if _, err := s.client.EventDelivery.Update().
		Where(
			eventdelivery.SchedulerIDEQ(schedulerID),
			eventdelivery.SchedulerRunIDEQ(runID),
			eventdelivery.StatusNEQ(domain.EventDeliveryStatusRunSucceeded),
		).
		SetStatus(domain.EventDeliveryStatusRunFailed).
		SetError(strings.TrimSpace(errText)).
		SetUpdatedAt(time.Now().UTC().UnixMilli()).
		Save(ctx); err != nil {
		return fmt.Errorf("mark event delivery failed for run %s/%s: %w", schedulerID, runID, err)
	}
	return nil
}
