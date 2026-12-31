package app

import (
	"context"
	"log/slog"
	"time"

	"github.com/samber/do/v2"

	"github.com/chaitin/agent-compose/pkg/agentcompose/adapters"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/dashboard"
	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runs"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	"github.com/chaitin/agent-compose/pkg/storage/configstore"
)

func NewSchedulerController(di do.Injector) (*schedulers.Controller, error) {
	config := do.MustInvoke[*appconfig.Config](di)
	queue, err := newSchedulerRunQueue(config)
	if err != nil {
		return nil, err
	}
	var controller *schedulers.Controller
	configDB := do.MustInvoke[*configstore.ConfigStore](di)
	bus := do.MustInvoke[*schedulers.Bus](di)
	var notifier schedulers.ControllerNotifier
	if hub, err := do.Invoke[*dashboard.Hub](di); err == nil {
		notifier = hub
	}
	// The default keeps events within the publisher's Project. A deployment
	// that relied on daemon-wide delivery sees its cross-Project events
	// acknowledged as having no subscriber, so the effective scope is logged
	// where an operator will look first.
	slog.Info("scheduler event delivery scope", "scope", config.EventDeliveryScope, "env", "EVENT_DELIVERY_SCOPE")
	controller = schedulers.NewController(schedulers.ControllerDependencies{
		RootCtx: do.MustInvoke[context.Context](di),
		RunTimeout: func(override time.Duration) time.Duration {
			if override > 0 {
				return override
			}
			if config.SchedulerRunTimeout > 0 {
				return config.SchedulerRunTimeout
			}
			return 20 * time.Minute
		},
		Store:              configDB,
		EventDeliveryScope: config.EventDeliveryScope,
		MaxEventHopDepth:   config.EventMaxHopDepth,
		Engine:             do.MustInvoke[schedulers.SchedulerEngine](di),
		Publisher:          bus,
		Notifier:           notifier,
		Observer:           do.MustInvoke[*eventStreamBridge](di),
		Artifacts:          schedulers.FSArtifacts{DataRoot: config.DataRoot, ArchiveRoot: config.RunLogArchiveRoot},
		ReserveSlots: func(event domain.SchedulerTopicEvent, count int) ([]*events.Reservation, bool) {
			return reserveSchedulerEventQueueSlots(config, &queue, event, count)
		},
		HostFactory: func(scheduler domain.Scheduler, execution schedulers.RuntimeExecutionContext, triggerEvent schedulers.TriggerEventMetadata) schedulers.RunHost {
			events := schedulers.HostEventRecorder(nil)
			if execution.Kind == schedulers.ExecutionKindTrigger {
				events = adapters.SchedulerHostEvents{Controller: controller}
			}
			return schedulers.NewRuntimeHost(schedulers.RunHostDependencies{
				Store:                   configDB,
				Events:                  events,
				Sessions:                do.MustInvoke[*adapters.SchedulerSandboxRunner](di),
				CommandExecutor:         adapters.SchedulerHostCommandExecutor{Executor: do.MustInvoke[*adapters.SchedulerCommandExecutor](di)},
				ProjectAgentRunner:      schedulerProjectAgentRunner{controller: do.MustInvoke[*runs.Controller](di)},
				LLM:                     adapters.SchedulerHostLLMRunner{Client: do.MustInvoke[*adapters.LLMClient](di)},
				SandboxRPC:              do.MustInvoke[*adapters.SandboxRPCBridge](di),
				Publisher:               controller,
				CommandRequiresCleanup:  schedulers.CommandRequestRequiresCleanup,
				LinkedSandboxIDFromJSON: adapters.SchedulerSandboxRPCLinkedSandboxID,
				DefaultRuntimeDriver:    config.RuntimeDriver,
			}, scheduler, execution, triggerEvent)
		},
	})
	return controller, nil
}

func newSchedulerRunQueue(config *appconfig.Config) (*events.RunQueue, error) {
	if config == nil {
		return events.NewRunQueueFromConfig(8, "")
	}
	return events.NewRunQueueFromConfig(config.WebhookQueueDefaultWorkers, config.WebhookQueueRulesJSON)
}

func reserveSchedulerEventQueueSlots(config *appconfig.Config, queue **events.RunQueue, event domain.SchedulerTopicEvent, count int) ([]*events.Reservation, bool) {
	if count <= 0 {
		return nil, true
	}
	if event.Source != domain.TopicEventSourceWebhook {
		return events.NoopReservations(count), true
	}
	if *queue == nil {
		next, err := newSchedulerRunQueue(config)
		if err != nil {
			slog.Warn("failed to initialize webhook queue config", "error", err)
			next = events.NewRunQueue(0)
		}
		*queue = next
	}
	reservations := make([]*events.Reservation, 0, count)
	for i := 0; i < count; i++ {
		reservation, ok := (*queue).Reserve(event)
		if !ok {
			for _, reserved := range reservations {
				reserved.Release()
			}
			return nil, false
		}
		reservations = append(reservations, reservation)
	}
	return reservations, true
}
