package configstore

import (
	"context"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

type projectionTestEngine struct{ calls int }

func (e *projectionTestEngine) Validate(context.Context, string, string) (schedulers.SchedulerValidationResult, error) {
	return schedulers.SchedulerValidationResult{}, nil
}

func (e *projectionTestEngine) Execute(context.Context, schedulers.SchedulerExecutionRequest, schedulers.SchedulerHost) (schedulers.SchedulerExecutionResult, error) {
	e.calls++
	return schedulers.SchedulerExecutionResult{ResultJSON: `{"ok":true}`}, nil
}

// The dedupe in EventDispatcher.pendingTargets reads event_delivery by the
// topic event id, so the run payload the dispatcher writes must project that
// same id. This drives the real Controller.UpdateTriggerEventDelivery over the
// real payload builder and a real store, instead of a fake that echoes a
// passed-in event id: a payload whose body does not carry eventId must still
// reach the delivery row.
func TestEventDeliveryProjectionUsesTheTopicEventCallbackPayload(t *testing.T) {
	cases := map[string]map[string]any{
		"payload carries its own event id": {"eventId": "evt-projected", "value": 1},
		"payload without an event id":      {"value": 1},
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, store, schedulerID := newSchedulerRunIdempotencyFixture(t)
			controller := schedulers.NewController(schedulers.ControllerDependencies{RootCtx: ctx, Store: store})
			engine := &projectionTestEngine{}
			executor := schedulers.NewRunExecutor(schedulers.RunExecutorDependencies{
				Store:  store,
				Engine: engine,
				HostFactory: func(domain.Scheduler, schedulers.RuntimeExecutionContext, schedulers.TriggerEventMetadata) schedulers.RunHost {
					return nil
				},
				ArtifactsDir: func(_, _ string) string {
					return t.TempDir()
				},
				WriteArtifact:              func(string, string, string) error { return nil },
				EnterRun:                   controller.EnterRun,
				LeaveRun:                   controller.LeaveRun,
				AddSchedulerEvent:          func(context.Context, schedulers.SchedulerEventInput) error { return nil },
				UpdateTriggerEventDelivery: controller.UpdateTriggerEventDelivery,
			})
			scheduler := domain.Scheduler{Summary: domain.SchedulerSummary{ID: schedulerID, ProjectID: "project-1"}}
			trigger := domain.SchedulerTrigger{ID: "trigger-1", Kind: domain.SchedulerTriggerKindEvent, Topic: "runtime.demo", Enabled: true}
			event := domain.SchedulerTopicEvent{
				EventID:   "evt-projected",
				Topic:     "runtime.demo",
				CreatedAt: time.Now().UTC(),
				Payload:   payload,
			}
			payloadJSON, err := schedulers.TopicEventCallbackPayloadJSON(event)
			if err != nil {
				t.Fatalf("encode payload: %v", err)
			}
			// recordMatched writes this row before the run starts.
			matched := domain.EventDelivery{
				EventID:     event.EventID,
				SchedulerID: schedulerID,
				TriggerID:   trigger.ID,
				Status:      domain.EventDeliveryStatusMatched,
			}
			if err := store.UpsertEventDelivery(ctx, matched); err != nil {
				t.Fatalf("record matched delivery: %v", err)
			}

			prepared, err := executor.Prepare(ctx, schedulers.RunTriggerRequest{
				Scheduler: scheduler, Trigger: &trigger, EventID: event.EventID,
				PayloadJSON: payloadJSON, Source: event.Topic,
			})
			if err != nil {
				t.Fatalf("prepare run: %v", err)
			}
			assertDeliveryProjection(t, store, event.EventID, schedulerID, trigger.ID, prepared.Run.ID, domain.EventDeliveryStatusRunStarted)

			if _, err := executor.Execute(ctx, prepared); err != nil {
				t.Fatalf("execute run: %v", err)
			}
			assertDeliveryProjection(t, store, event.EventID, schedulerID, trigger.ID, prepared.Run.ID, domain.EventDeliveryStatusRunSucceeded)
			if engine.calls != 1 {
				t.Fatalf("engine calls = %d, want the prepared run executed once", engine.calls)
			}
		})
	}
}

func assertDeliveryProjection(t *testing.T, store *ConfigStore, eventID, schedulerID, triggerID, runID string, status string) {
	t.Helper()
	delivery, found, err := store.GetEventDelivery(context.Background(), eventID, schedulerID, triggerID)
	if err != nil || !found {
		t.Fatalf("delivery after projection = %+v/%v/%v, want the run recorded", delivery, found, err)
	}
	if delivery.RunID != runID || delivery.Status != status {
		t.Fatalf("delivery = %+v, want run %q with status %q", delivery, runID, status)
	}
}
