package schedulers

import (
	"strings"

	"github.com/chaitin/agent-compose/pkg/identity"
)

// eventRunID returns the stable scheduler run id for one topic event delivered
// to one scheduler trigger.
//
// Topic event dispatch is at-least-once: a claim can expire after the bus
// publish and before the ack, so the same event is dispatched again. Deriving
// the run id from the delivery key makes a redelivery address the run that
// already exists instead of creating a second one. It returns an empty id when
// any key part is missing, because a partial key cannot identify a run.
func eventRunID(eventID, schedulerID, triggerID string) string {
	eventID = strings.TrimSpace(eventID)
	schedulerID = strings.TrimSpace(schedulerID)
	triggerID = strings.TrimSpace(triggerID)
	if eventID == "" || schedulerID == "" || triggerID == "" {
		return ""
	}
	return identity.NewID(identity.ResourceRun, eventID, schedulerID, triggerID)
}
