package configstore

import (
	"context"
	"fmt"
	"strings"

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
