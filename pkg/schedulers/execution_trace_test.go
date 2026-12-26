package schedulers_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/compose"
	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	"github.com/chaitin/agent-compose/pkg/storage/configstore"
)

type traceHostSessionRunnerFake struct {
	sandboxID string
}

func (f traceHostSessionRunnerFake) Ensure(_ context.Context, _ domain.Scheduler, _ domain.SchedulerAgentRequest, _ bool) (*domain.Sandbox, string, error) {
	return &domain.Sandbox{Summary: domain.SandboxSummary{ID: f.sandboxID, VMStatus: domain.VMStatusRunning}}, "scheduler.sandbox.created", nil
}

func (f traceHostSessionRunnerFake) Load(_ context.Context, id string) (*domain.Sandbox, error) {
	return &domain.Sandbox{Summary: domain.SandboxSummary{ID: id, VMStatus: domain.VMStatusRunning}}, nil
}

func (f traceHostSessionRunnerFake) Shutdown(context.Context, string) error { return nil }

type traceProjectAgentRecorder struct {
	mu       sync.Mutex
	requests []schedulers.HostProjectAgentRequest
}

func (r *traceProjectAgentRecorder) RunProjectAgent(ctx context.Context, req schedulers.HostProjectAgentRequest) (domain.ProjectRunRecord, error, error) {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	seq := len(r.requests)
	r.mu.Unlock()
	run := domain.ProjectRunRecord{
		RunID:          fmt.Sprintf("prun-%d", seq),
		ProjectID:      req.ProjectID,
		AgentName:      req.AgentName,
		SchedulerID:    req.ProjectSchedulerID,
		SchedulerRunID: req.SchedulerRunID,
		TriggerID:      req.TriggerID,
		CorrelationID:  req.CorrelationID,
		SandboxID:      req.SandboxID,
		Status:         domain.ProjectRunStatusSucceeded,
		Output:         "done",
	}
	if req.OnCreated != nil {
		req.OnCreated(ctx, run)
	}
	return run, nil, nil
}

func (r *traceProjectAgentRecorder) snapshot() []schedulers.HostProjectAgentRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]schedulers.HostProjectAgentRequest(nil), r.requests...)
}

type traceSchedulerEventRecorder struct {
	controller *schedulers.Controller
}

func (r traceSchedulerEventRecorder) Add(ctx context.Context, event schedulers.SchedulerEventInput) error {
	return r.controller.AddSchedulerEvent(ctx, event)
}

func (r traceSchedulerEventRecorder) AddRecord(ctx context.Context, event schedulers.SchedulerEventInput) (domain.SchedulerEvent, error) {
	return r.controller.AddSchedulerEventRecord(ctx, event)
}

func seedTraceProjectAndScheduler(
	t *testing.T,
	ctx context.Context,
	store *configstore.ConfigStore,
	projectID string,
	schedulerID string,
	agentName string,
	script string,
	triggers []domain.SchedulerTrigger,
) domain.Scheduler {
	t.Helper()
	if _, err := store.GetProject(ctx, projectID); err != nil {
		if _, err := store.UpsertProject(ctx, domain.ProjectRecord{
			ID:   projectID,
			Name: projectID,
		}); err != nil {
			t.Fatalf("upsert project %s: %v", projectID, err)
		}
	}
	specJSON, err := (&compose.NormalizedProjectSpec{
		Name: projectID,
		Agents: []compose.NormalizedAgentSpec{{
			Name:    agentName,
			Enabled: true,
			Scheduler: &compose.NormalizedSchedulerSpec{
				Enabled:           true,
				SandboxPolicy:     domain.SchedulerSandboxPolicyNew,
				ConcurrencyPolicy: domain.SchedulerConcurrencyPolicyParallel,
				Script:            script,
			},
		}},
	}).MarshalCanonicalJSON(false)
	if err != nil {
		t.Fatalf("marshal project spec %s: %v", projectID, err)
	}
	rev, _, err := store.SaveProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: projectID,
		SpecHash:  "hash-" + schedulerID,
		SpecJSON:  string(specJSON),
	})
	if err != nil {
		t.Fatalf("save project revision %s: %v", projectID, err)
	}
	if _, err := store.UpsertProjectAgent(ctx, domain.ProjectAgentRecord{
		ID:               schedulerID + "-agent",
		ProjectID:        projectID,
		AgentName:        agentName,
		Revision:         rev.Revision,
		SchedulerEnabled: true,
		SpecJSON:         `{}`,
	}); err != nil {
		t.Fatalf("upsert project agent %s/%s: %v", projectID, agentName, err)
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID:           schedulerID,
		ProjectID:    projectID,
		SchedulerID:  schedulerID,
		AgentName:    agentName,
		Revision:     rev.Revision,
		Enabled:      true,
		TriggerCount: len(triggers),
		SpecJSON:     `{}`,
	}); err != nil {
		t.Fatalf("upsert project scheduler %s: %v", schedulerID, err)
	}
	if _, err := store.ReplaceSchedulerTriggers(ctx, schedulerID, triggers); err != nil {
		t.Fatalf("replace triggers %s: %v", schedulerID, err)
	}
	loaded, err := store.GetScheduler(ctx, schedulerID)
	if err != nil {
		t.Fatalf("get scheduler %s: %v", schedulerID, err)
	}
	return loaded
}

func newRealTraceController(
	t *testing.T,
	ctx context.Context,
	store *configstore.ConfigStore,
	engine schedulers.SchedulerEngine,
	agentRecorder *traceProjectAgentRecorder,
	maxHopDepth int,
) (*schedulers.Controller, *schedulers.Bus) {
	t.Helper()
	bus := schedulers.NewBusWithBuffer(64)
	var controller *schedulers.Controller
	controller = schedulers.NewController(schedulers.ControllerDependencies{
		RootCtx:          ctx,
		Store:            store,
		Engine:           engine,
		Publisher:        bus,
		MaxEventHopDepth: maxHopDepth,
		Artifacts:        schedulers.FSArtifacts{DataRoot: t.TempDir()},
		HostFactory: func(scheduler domain.Scheduler, execution schedulers.RuntimeExecutionContext, triggerEvent schedulers.TriggerEventMetadata) schedulers.RunHost {
			var eventsRecorder schedulers.HostEventRecorder
			if execution.Kind == schedulers.ExecutionKindTrigger {
				eventsRecorder = traceSchedulerEventRecorder{controller: controller}
			}
			return schedulers.NewRuntimeHost(schedulers.RunHostDependencies{
				Store:              store,
				Events:             eventsRecorder,
				Sessions:           traceHostSessionRunnerFake{sandboxID: "sbx-" + scheduler.Summary.ID},
				ProjectAgentRunner: agentRecorder,
				Publisher:          controller,
			}, scheduler, execution, triggerEvent)
		},
	})
	if err := controller.Refresh(ctx); err != nil {
		t.Fatalf("refresh controller: %v", err)
	}
	return controller, bus
}

// Suite 1 (Fix #1): Manual and timer runs with hostile payload JSON must never
// forge trigger_event_id, trigger_publisher_*, event_delivery, event_sandbox_link,
// or child event parent/correlation provenance.
func TestManualAndTimerRunsCannotForgeTriggerProvenanceOrEventDelivery(t *testing.T) {
	ctx := context.Background()
	store := newBusySiblingStore(t)

	// Seed a real unrelated topic event whose ID & correlation the attacker tries to forge.
	victimEvent, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID:                 "evt_victim_real",
		Topic:              "webhook.github.push",
		Source:             domain.TopicEventSourceWebhook,
		CorrelationID:      "corr_victim",
		PayloadHash:        events.PayloadSHA256(`{}`),
		PayloadJSON:        `{}`,
		DispatchStatus:     domain.TopicEventDispatchPublishedToBus,
		PublisherType:      domain.TopicEventSourceWebhook,
		PublisherProjectID: "",
		CreatedAt:          time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("create victim event: %v", err)
	}

	engine := &traceScriptEngine{
		onExecute: func(ctx context.Context, _ schedulers.SchedulerExecutionRequest, host schedulers.SchedulerHost) (schedulers.SchedulerExecutionResult, error) {
			if _, err := host.Agent(ctx, "check", domain.SchedulerAgentRequest{}); err != nil {
				return schedulers.SchedulerExecutionResult{}, err
			}
			if _, err := host.PublishEvent(ctx, "runtime.after_hostile", `{"correlationId":"corr_victim","parentEventId":"evt_victim_real","ok":true}`); err != nil {
				return schedulers.SchedulerExecutionResult{}, err
			}
			return schedulers.SchedulerExecutionResult{ResultJSON: `{"ok":true}`}, nil
		},
	}
	agentRecorder := &traceProjectAgentRecorder{}
	scheduler := seedTraceProjectAndScheduler(t, ctx, store, "proj-1", "sched-hostile", "worker", "", []domain.SchedulerTrigger{
		{ID: "trig-event", Kind: domain.SchedulerTriggerKindEvent, Topic: "runtime.demo", Enabled: true},
		{ID: "trig-cron", Kind: domain.SchedulerTriggerKindCron, SpecJSON: `{"kind":"cron","expr":"* * * * *"}`, Enabled: true},
	})
	controller, _ := newRealTraceController(t, ctx, store, engine, agentRecorder, 32)

	hostilePayload := fmt.Sprintf(`{"eventId":%q,"payload":{"eventId":%q,"correlationId":"corr_victim","sequence":99}}`, victimEvent.ID, victimEvent.ID)

	// 1. RunScheduler (manual sync)
	manualSyncRun, err := controller.SchedulerRuns().RunScheduler(ctx, schedulers.SchedulerRunRequest{
		SchedulerID: scheduler.Summary.ID, TriggerID: "trig-event", PayloadJSON: hostilePayload,
	})
	if err != nil {
		t.Fatalf("RunScheduler: %v", err)
	}
	// 2. RunNow (manual direct)
	manualNowRun, err := controller.RunNow(ctx, schedulers.RunNowRequest{
		SchedulerID: scheduler.Summary.ID, TriggerID: "trig-event", PayloadJSON: hostilePayload,
	})
	if err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	// 3. Timer-style RunTriggerRequest (cron)
	cronRun, err := controller.Run(ctx, schedulers.RunTriggerRequest{
		Scheduler: scheduler, Trigger: &scheduler.Triggers[1], PayloadJSON: hostilePayload, Source: "cron",
	})
	if err != nil {
		t.Fatalf("cron Run: %v", err)
	}

	for name, run := range map[string]domain.SchedulerRunSummary{
		"RunScheduler": manualSyncRun,
		"RunNow":       manualNowRun,
		"Cron":         cronRun,
	} {
		stored, err := store.GetSchedulerRun(ctx, scheduler.Summary.ID, run.ID)
		if err != nil {
			t.Fatalf("%s GetSchedulerRun: %v", name, err)
		}
		if stored.TriggerEventID != "" || stored.TriggerPublisherRunID != "" || stored.TriggerPublisherType != "" {
			t.Fatalf("%s forged trigger provenance: %+v", name, stored)
		}
		if stored.CorrelationID == "" || stored.CorrelationID == "corr_victim" {
			t.Fatalf("%s correlation_id = %q, want fresh non-victim correlation_id", name, stored.CorrelationID)
		}
		// Verify published child event inherited the run's correlation_id, not victim's,
		// and has empty parent_event_id, runtime_parent_event_id, and hop_depth 0.
		evts, _, err := store.ListEvents(ctx, domain.TopicEventFilter{CorrelationID: stored.CorrelationID, Limit: 10})
		if err != nil {
			t.Fatalf("%s ListEvents: %v", name, err)
		}
		if len(evts) != 1 {
			t.Fatalf("%s published events under correlation %q = %d, want 1", name, stored.CorrelationID, len(evts))
		}
		if evts[0].ParentEventID != "" || evts[0].RuntimeParentEventID != "" || evts[0].HopDepth != 0 || evts[0].PublisherRunID != stored.ID {
			t.Fatalf("%s published event = %+v, want empty ParentEventID and RuntimeParentEventID, hop_depth=0, PublisherRunID=%s", name, evts[0], stored.ID)
		}
	}

	// Zero event_delivery rows and zero event_sandbox_link rows may point at victimEvent.
	deliveries, err := store.ListEventDeliveries(ctx, []string{victimEvent.ID})
	if err != nil {
		t.Fatalf("ListEventDeliveries: %v", err)
	}
	if len(deliveries) != 0 {
		t.Fatalf("forged event_delivery rows for %s: %+v", victimEvent.ID, deliveries)
	}
	links, err := store.ListEventSandboxLinks(ctx, []string{victimEvent.ID})
	if err != nil {
		t.Fatalf("ListEventSandboxLinks: %v", err)
	}
	if len(links) != 0 {
		t.Fatalf("forged event_sandbox_link rows for %s: %+v", victimEvent.ID, links)
	}
}

// Suite 2 (Fix #2): NewPublishedTopicEvent always prioritizes runtime context
// (RuntimeExecutionContext.CorrelationID, TriggerEventMetadata) over payload fields.
func TestPublishEventPrioritizesRuntimeContextOverPayloadFields(t *testing.T) {
	t.Run("event-triggered publish ignores payload correlation, parent, and hopDepth", func(t *testing.T) {
		published, err := schedulers.NewPublishedTopicEvent(schedulers.PublishTopicEventRequest{
			Topic:         "runtime.next",
			PayloadJSON:   `{"correlationId":"corr-fake-1","correlation_id":"corr-fake-2","parentEventId":"evt-fake","hopDepth":0,"custom":"kept"}`,
			CorrelationID: "corr-runtime",
			Trigger: schedulers.TriggerEventMetadata{
				EventID:       "evt-parent",
				CorrelationID: "corr-trigger",
				HopDepth:      4,
			},
			SchedulerID: "sched-1",
			RunID:       "run-1",
			ProjectID:   "proj-1",
		})
		if err != nil {
			t.Fatalf("NewPublishedTopicEvent: %v", err)
		}
		rec := published.Record
		if rec.CorrelationID != "corr-runtime" {
			t.Fatalf("CorrelationID = %q, want corr-runtime", rec.CorrelationID)
		}
		if rec.RuntimeParentEventID != "evt-parent" || rec.ParentEventID != "evt-parent" {
			t.Fatalf("RuntimeParentEventID/ParentEventID = %q/%q, want evt-parent", rec.RuntimeParentEventID, rec.ParentEventID)
		}
		if rec.HopDepth != 5 {
			t.Fatalf("HopDepth = %d, want 5", rec.HopDepth)
		}
		if got := published.Envelope["correlationId"]; got != "corr-runtime" {
			t.Fatalf("envelope correlationId = %v, want corr-runtime", got)
		}
		body, _ := published.Envelope["body"].(map[string]any)
		if body["custom"] != "kept" {
			t.Fatalf("envelope body = %#v, want caller payload preserved", body)
		}
	})

	t.Run("non-event publish keeps runtime correlation and ignores untrusted payload parent", func(t *testing.T) {
		published, err := schedulers.NewPublishedTopicEvent(schedulers.PublishTopicEventRequest{
			Topic:         "workflow.root",
			PayloadJSON:   `{"correlationId":"corr-fake","parentEventId":"evt-legacy-hint"}`,
			CorrelationID: "corr-manual",
			SchedulerID:   "sched-1",
			RunID:         "run-manual",
			ProjectID:     "proj-1",
		})
		if err != nil {
			t.Fatalf("NewPublishedTopicEvent: %v", err)
		}
		rec := published.Record
		if rec.CorrelationID != "corr-manual" {
			t.Fatalf("CorrelationID = %q, want corr-manual", rec.CorrelationID)
		}
		if rec.RuntimeParentEventID != "" {
			t.Fatalf("RuntimeParentEventID = %q, want empty for non-event publish", rec.RuntimeParentEventID)
		}
		if rec.ParentEventID != "" {
			t.Fatalf("ParentEventID = %q, want empty for non-event publish", rec.ParentEventID)
		}
		if _, hasParent := published.Envelope["parentEventId"]; hasParent {
			t.Fatalf("envelope parentEventId = %v, want omitted for non-event publish", published.Envelope["parentEventId"])
		}
		if rec.HopDepth != 0 {
			t.Fatalf("HopDepth = %d, want 0", rec.HopDepth)
		}
	})
}

// Suite 3 (Fix #4): Full context propagation across manual/event/async-agent/
// InvokeScheduler (fixing dangling SchedulerRunID) and in-memory agent-compose.*
// system events.
func TestExecutionContextPropagationAcrossEntriesAndInvokeScheduler(t *testing.T) {
	ctx := context.Background()
	store := newBusySiblingStore(t)

	engine := &traceScriptEngine{
		onExecute: func(ctx context.Context, req schedulers.SchedulerExecutionRequest, host schedulers.SchedulerHost) (schedulers.SchedulerExecutionResult, error) {
			// Run two concurrent agent calls to exercise -race safety on RuntimeHost.
			var wg sync.WaitGroup
			errs := make(chan error, 2)
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					if _, err := host.Agent(ctx, fmt.Sprintf("task-%d", idx), domain.SchedulerAgentRequest{}); err != nil {
						errs <- err
					}
				}(i)
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				return schedulers.SchedulerExecutionResult{}, err
			}
			if _, err := host.PublishEvent(ctx, "runtime.emitted", `{"step":"ok"}`); err != nil {
				return schedulers.SchedulerExecutionResult{}, err
			}
			return schedulers.SchedulerExecutionResult{ResultJSON: `{"done":true}`}, nil
		},
	}
	agentRecorder := &traceProjectAgentRecorder{}
	scheduler := seedTraceProjectAndScheduler(t, ctx, store, "proj-prop", "sched-prop", "worker", "", []domain.SchedulerTrigger{
		{ID: "trig-sys", Kind: domain.SchedulerTriggerKindEvent, Topic: "agent-compose.agent.completed", Enabled: true},
		{ID: "trig-evt", Kind: domain.SchedulerTriggerKindEvent, Topic: "runtime.in", Enabled: true},
	})
	controller, _ := newRealTraceController(t, ctx, store, engine, agentRecorder, 32)

	// 1. InvokeScheduler: child AgentRuns MUST have empty SchedulerRunID and share
	//    the exact same CorrelationID as the published event (whose PublisherRunID == "").
	if _, err := controller.InvokeScheduler(ctx, scheduler.Summary.ID, `{}`); err != nil {
		t.Fatalf("InvokeScheduler: %v", err)
	}
	invReqs := agentRecorder.snapshot()
	if len(invReqs) != 2 {
		t.Fatalf("invocation agent calls = %d, want 2", len(invReqs))
	}
	invCorr := invReqs[0].CorrelationID
	if invCorr == "" {
		t.Fatal("InvokeScheduler produced empty CorrelationID")
	}
	for i, req := range invReqs {
		if req.SchedulerRunID != "" {
			t.Fatalf("invocation agent call %d wrote dangling SchedulerRunID=%q, want empty", i, req.SchedulerRunID)
		}
		if req.CorrelationID != invCorr {
			t.Fatalf("invocation agent call %d CorrelationID=%q, want %q", i, req.CorrelationID, invCorr)
		}
	}
	invEvents, _, err := store.ListEvents(ctx, domain.TopicEventFilter{CorrelationID: invCorr, Limit: 10})
	if err != nil {
		t.Fatalf("ListEvents for invocation: %v", err)
	}
	if len(invEvents) != 1 || invEvents[0].PublisherRunID != "" || invEvents[0].RuntimeParentEventID != "" || invEvents[0].HopDepth != 0 {
		t.Fatalf("invocation published events = %+v", invEvents)
	}

	// 2. Real persisted event trigger: child AgentRuns get SchedulerRunID == run.ID
	//    and CorrelationID == event.CorrelationID; emitted event gets hop_depth == 3.
	rootEvent, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID:                 "evt-root-prop",
		Topic:              "runtime.in",
		Source:             domain.TopicEventSourceScheduler,
		CorrelationID:      "corr-chain-1",
		PayloadHash:        events.PayloadSHA256(`{}`),
		PayloadJSON:        `{}`,
		DispatchStatus:     domain.TopicEventDispatchPending,
		HopDepth:           2,
		PublisherType:      domain.TopicEventSourceScheduler,
		PublisherID:        "sched-upstream",
		PublisherRunID:     "run-upstream",
		PublisherProjectID: "proj-prop",
		CreatedAt:          time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("create rootEvent: %v", err)
	}
	dispDone := make(chan struct{}, 1)
	controller.DispatchEvent(domain.SchedulerTopicEvent{
		EventID:            rootEvent.ID,
		Sequence:           rootEvent.Sequence,
		Topic:              rootEvent.Topic,
		Source:             rootEvent.Source,
		CorrelationID:      rootEvent.CorrelationID,
		PublisherProjectID: rootEvent.PublisherProjectID,
		PublisherRunID:     rootEvent.PublisherRunID,
		PublisherType:      rootEvent.PublisherType,
		HopDepth:           rootEvent.HopDepth,
		Payload:            map[string]any{},
		CreatedAt:          rootEvent.CreatedAt,
		Ack:                func(context.Context) error { dispDone <- struct{}{}; return nil },
	})
	select {
	case <-dispDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for event dispatch ack")
	}
	// Wait for the dispatched scheduler run to finish.
	var eventRun domain.SchedulerRunSummary
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := store.ListSchedulerRuns(ctx, scheduler.Summary.ID, 10)
		if err != nil {
			t.Fatalf("ListSchedulerRuns: %v", err)
		}
		for _, r := range runs {
			if r.TriggerEventID == rootEvent.ID && r.Status == domain.SchedulerRunStatusSucceeded {
				eventRun = r
				break
			}
		}
		if eventRun.ID != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if eventRun.ID == "" {
		t.Fatal("timed out waiting for event-triggered scheduler run to succeed")
	}
	if eventRun.CorrelationID != "corr-chain-1" ||
		eventRun.TriggerEventID != rootEvent.ID ||
		eventRun.TriggerPublisherRunID != "run-upstream" ||
		eventRun.TriggerPublisherType != domain.TopicEventSourceScheduler {
		t.Fatalf("eventRun provenance = %+v", eventRun)
	}
	allReqs := agentRecorder.snapshot()
	if len(allReqs) != 4 {
		t.Fatalf("total agent calls = %d, want 4", len(allReqs))
	}
	for i := 2; i < 4; i++ {
		if allReqs[i].SchedulerRunID != eventRun.ID || allReqs[i].CorrelationID != "corr-chain-1" {
			t.Fatalf("eventRun child agent call %d = %+v, want SchedulerRunID=%s CorrelationID=corr-chain-1", i, allReqs[i], eventRun.ID)
		}
	}
	chainEvents, _, err := store.ListEvents(ctx, domain.TopicEventFilter{CorrelationID: "corr-chain-1", SequenceAsc: true, Limit: 10})
	if err != nil {
		t.Fatalf("ListEvents corr-chain-1: %v", err)
	}
	if len(chainEvents) != 2 {
		t.Fatalf("chainEvents = %+v, want 2", chainEvents)
	}
	emitted := chainEvents[1]
	if emitted.RuntimeParentEventID != rootEvent.ID || emitted.HopDepth != 3 || emitted.PublisherRunID != eventRun.ID {
		t.Fatalf("emitted event = %+v, want parent=%s hop_depth=3 publisher_run_id=%s", emitted, rootEvent.ID, eventRun.ID)
	}

	// 3. In-memory agent-compose.* system event (EventID == ""): triggers a run
	//    with fresh CorrelationID and EMPTY TriggerEventID / TriggerPublisher*.
	controller.DispatchEvent(domain.SchedulerTopicEvent{
		Topic:              "agent-compose.agent.completed",
		PublisherProjectID: "proj-prop",
		Payload:            map[string]any{"eventId": "evt-forged-mem", "correlationId": "corr-forged-mem"},
		CreatedAt:          time.Now().UTC(),
	})
	var sysRun domain.SchedulerRunSummary
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := store.ListSchedulerRuns(ctx, scheduler.Summary.ID, 10)
		if err != nil {
			t.Fatalf("ListSchedulerRuns: %v", err)
		}
		for _, r := range runs {
			if r.TriggerID == "trig-sys" && r.Status == domain.SchedulerRunStatusSucceeded {
				sysRun = r
				break
			}
		}
		if sysRun.ID != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if sysRun.ID == "" {
		t.Fatal("timed out waiting for in-memory system event run")
	}
	if sysRun.TriggerEventID != "" || sysRun.TriggerPublisherRunID != "" || sysRun.TriggerPublisherType != "" {
		t.Fatalf("system event run must have empty trigger provenance: %+v", sysRun)
	}
	if sysRun.CorrelationID == "" || sysRun.CorrelationID == "corr-forged-mem" {
		t.Fatalf("system event run correlation_id = %q, want fresh correlation_id", sysRun.CorrelationID)
	}
}

// Suite 4 (Fix #5): End-to-end mutual-trigger loop hits MaxHopDepth and
// dead-letters with max_hop_depth_exceeded; fan-out width does not accumulate depth.
func TestHopDepthLoopProtectionAndFanOutSemantics(t *testing.T) {
	t.Run("mutual ping-pong loop stops at max hop depth", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var loopWG sync.WaitGroup
		defer func() {
			cancel()
			loopWG.Wait()
		}()
		store := newBusySiblingStore(t)

		engine := &traceScriptEngine{
			onExecute: func(ctx context.Context, req schedulers.SchedulerExecutionRequest, host schedulers.SchedulerHost) (schedulers.SchedulerExecutionResult, error) {
				nextTopic := "runtime.pong"
				if req.Trigger != nil && req.Trigger.Topic == "runtime.pong" {
					nextTopic = "runtime.ping"
				}
				if _, err := host.PublishEvent(ctx, nextTopic, `{"bounce":true}`); err != nil {
					return schedulers.SchedulerExecutionResult{}, err
				}
				return schedulers.SchedulerExecutionResult{ResultJSON: `{"ok":true}`}, nil
			},
		}
		seedTraceProjectAndScheduler(t, ctx, store, "proj-loop", "sched-ping", "ping", "", []domain.SchedulerTrigger{
			{ID: "on-ping", Kind: domain.SchedulerTriggerKindEvent, Topic: "runtime.ping", Enabled: true},
		})
		seedTraceProjectAndScheduler(t, ctx, store, "proj-loop", "sched-pong", "pong", "", []domain.SchedulerTrigger{
			{ID: "on-pong", Kind: domain.SchedulerTriggerKindEvent, Topic: "runtime.pong", Enabled: true},
		})
		controller, bus := newRealTraceController(t, ctx, store, engine, &traceProjectAgentRecorder{}, 3)
		loopWG.Add(1)
		go func() {
			defer loopWG.Done()
			controller.EventLoop()
		}()

		dispatcher := events.NewDispatcher(ctx, store, bus)
		dispatcher.SetMaxHopDepth(3)

		if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
			ID:                 "evt-loop-0",
			Topic:              "runtime.ping",
			Source:             domain.TopicEventSourceScheduler,
			CorrelationID:      "corr-loop",
			PayloadHash:        events.PayloadSHA256(`{}`),
			PayloadJSON:        `{}`,
			DispatchStatus:     domain.TopicEventDispatchPending,
			HopDepth:           0,
			PublisherType:      domain.TopicEventSourceScheduler,
			PublisherProjectID: "proj-loop",
			CreatedAt:          time.Now().UTC(),
		}); err != nil {
			t.Fatalf("create seed event: %v", err)
		}

		// Drive dispatch passes until the depth-4 event is dead-lettered.
		deadline := time.Now().Add(10 * time.Second)
		var allEvents []domain.TopicEventRecord
		for time.Now().Before(deadline) {
			dispatcher.DispatchOnce(ctx, 20)
			var err error
			allEvents, _, err = store.ListEvents(ctx, domain.TopicEventFilter{CorrelationID: "corr-loop", SequenceAsc: true, Limit: 20})
			if err != nil {
				t.Fatalf("ListEvents: %v", err)
			}
			if len(allEvents) == 5 && allEvents[4].DispatchStatus == domain.TopicEventDispatchDeadLetter {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		if len(allEvents) != 5 {
			t.Fatalf("events count = %d, want 5 (hop_depth 0..4); events = %+v", len(allEvents), allEvents)
		}
		for i := 0; i < 4; i++ {
			evt := allEvents[i]
			if evt.HopDepth != i || evt.DispatchStatus != domain.TopicEventDispatchPublishedToBus {
				t.Fatalf("event[%d] = hop_depth:%d status:%q, want hop_depth:%d published_to_bus", i, evt.HopDepth, evt.DispatchStatus, i)
			}
			if i > 0 && evt.RuntimeParentEventID != allEvents[i-1].ID {
				t.Fatalf("event[%d].RuntimeParentEventID = %q, want %q", i, evt.RuntimeParentEventID, allEvents[i-1].ID)
			}
		}
		stopped := allEvents[4]
		if stopped.HopDepth != 4 ||
			stopped.DispatchStatus != domain.TopicEventDispatchDeadLetter ||
			stopped.DispatchReason != domain.EventDispatchReasonMaxHopDepthExceeded ||
			stopped.DeadLetterAt.IsZero() ||
			stopped.AttemptCount != 1 {
			t.Fatalf("stopped event = %+v, want hop_depth=4 dead_letter max_hop_depth_exceeded attempts=1", stopped)
		}
		deliveries, err := store.ListEventDeliveries(ctx, []string{stopped.ID})
		if err != nil {
			t.Fatalf("ListEventDeliveries: %v", err)
		}
		if len(deliveries) != 0 {
			t.Fatalf("dead-lettered over-depth event must have zero deliveries, got %+v", deliveries)
		}
		waitForSchedulerRunsCountTerminal(t, ctx, store, "sched-ping", 2)
		waitForSchedulerRunsCountTerminal(t, ctx, store, "sched-pong", 2)
	})

	t.Run("parallel fan-out width does not accumulate hop_depth", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var loopWG sync.WaitGroup
		defer func() {
			cancel()
			loopWG.Wait()
		}()
		store := newBusySiblingStore(t)

		engine := &traceScriptEngine{
			onExecute: func(ctx context.Context, _ schedulers.SchedulerExecutionRequest, host schedulers.SchedulerHost) (schedulers.SchedulerExecutionResult, error) {
				if _, err := host.PublishEvent(ctx, "runtime.fanout.child", `{"branch":true}`); err != nil {
					return schedulers.SchedulerExecutionResult{}, err
				}
				return schedulers.SchedulerExecutionResult{ResultJSON: `{"ok":true}`}, nil
			},
		}
		for i := 1; i <= 3; i++ {
			seedTraceProjectAndScheduler(t, ctx, store, "proj-fan", fmt.Sprintf("sched-fan-%d", i), fmt.Sprintf("w%d", i), "", []domain.SchedulerTrigger{
				{ID: fmt.Sprintf("trig-%d", i), Kind: domain.SchedulerTriggerKindEvent, Topic: "runtime.fanout.root", Enabled: true},
			})
		}
		controller, bus := newRealTraceController(t, ctx, store, engine, &traceProjectAgentRecorder{}, 3)
		loopWG.Add(1)
		go func() {
			defer loopWG.Done()
			controller.EventLoop()
		}()
		dispatcher := events.NewDispatcher(ctx, store, bus)
		dispatcher.SetMaxHopDepth(3)

		if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
			ID:                 "evt-fan-root",
			Topic:              "runtime.fanout.root",
			Source:             domain.TopicEventSourceScheduler,
			CorrelationID:      "corr-fanout",
			PayloadHash:        events.PayloadSHA256(`{}`),
			PayloadJSON:        `{}`,
			DispatchStatus:     domain.TopicEventDispatchPending,
			HopDepth:           0,
			PublisherType:      domain.TopicEventSourceScheduler,
			PublisherProjectID: "proj-fan",
			CreatedAt:          time.Now().UTC(),
		}); err != nil {
			t.Fatalf("create fanout root event: %v", err)
		}

		deadline := time.Now().Add(5 * time.Second)
		var fanEvents []domain.TopicEventRecord
		for time.Now().Before(deadline) {
			dispatcher.DispatchOnce(ctx, 10)
			var err error
			fanEvents, _, err = store.ListEvents(ctx, domain.TopicEventFilter{CorrelationID: "corr-fanout", SequenceAsc: true, Limit: 20})
			if err != nil {
				t.Fatalf("ListEvents: %v", err)
			}
			if len(fanEvents) == 4 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if len(fanEvents) != 4 {
			t.Fatalf("fanout events = %d, want 4 (1 root + 3 children)", len(fanEvents))
		}
		for i := 1; i < 4; i++ {
			if fanEvents[i].HopDepth != 1 || fanEvents[i].RuntimeParentEventID != "evt-fan-root" {
				t.Fatalf("fanout child[%d] = %+v, want hop_depth=1 parent=evt-fan-root", i, fanEvents[i])
			}
		}
		for i := 1; i <= 3; i++ {
			waitForSchedulerRunsCountTerminal(t, ctx, store, fmt.Sprintf("sched-fan-%d", i), 1)
		}
	})

	t.Run("EventDispatcher defense-in-depth rejects over-depth event before Prepare or recordMatched", func(t *testing.T) {
		ctx := context.Background()
		store := newBusySiblingStore(t)
		var gotReason, gotErr string
		dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
			RootCtx:     ctx,
			Store:       store,
			MaxHopDepth: 3,
			Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
				t.Fatal("Targets must not be called for over-depth event")
				return nil
			},
			Prepare: func(context.Context, schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
				t.Fatal("Prepare must not be called for over-depth event")
				return schedulers.PreparedRun{}, nil
			},
		})
		dispatcher.Dispatch(domain.SchedulerTopicEvent{
			EventID:   "evt-direct-deep",
			Topic:     "runtime.loop",
			HopDepth:  4,
			CreatedAt: time.Now().UTC(),
			DeadLetter: func(_ context.Context, dispatchReason, lastError string) error {
				gotReason = dispatchReason
				gotErr = lastError
				return nil
			},
		})
		if gotReason != domain.EventDispatchReasonMaxHopDepthExceeded || !strings.Contains(gotErr, "exceeds maximum 3") {
			t.Fatalf("dead-letter = (%q, %q), want max_hop_depth_exceeded", gotReason, gotErr)
		}
	})
}

// Suite 5: Idempotent replay (sequential & concurrent -race), event redelivery,
// and startup recovery preserve CorrelationID without overwriting or cross-deduping.
func TestCorrelationIDPreservedAcrossKeyedReplayAndRecovery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := newBusySiblingStore(t)

	engine := &traceScriptEngine{
		onExecute: func(context.Context, schedulers.SchedulerExecutionRequest, schedulers.SchedulerHost) (schedulers.SchedulerExecutionResult, error) {
			return schedulers.SchedulerExecutionResult{ResultJSON: `{"ok":true}`}, nil
		},
	}
	scheduler := seedTraceProjectAndScheduler(t, ctx, store, "proj-idem", "sched-idem", "worker", "", []domain.SchedulerTrigger{
		{ID: "trig-1", Kind: domain.SchedulerTriggerKindEvent, Topic: "runtime.idem", Enabled: true},
	})
	controller, _ := newRealTraceController(t, ctx, store, engine, &traceProjectAgentRecorder{}, 32)

	// Concurrent keyed StartSchedulerRun calls with identical ClientRequestID must
	// all observe the single persisted run's original CorrelationID.
	const callers = 6
	results := make([]domain.SchedulerRunSummary, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = controller.SchedulerRuns().StartSchedulerRun(ctx, schedulers.SchedulerRunRequest{
				SchedulerID:     scheduler.Summary.ID,
				TriggerID:       "trig-1",
				ClientRequestID: "idem-key-1",
				PayloadJSON:     `{}`,
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d StartSchedulerRun: %v", i, err)
		}
	}
	first := results[0]
	if first.ID == "" || first.CorrelationID == "" {
		t.Fatalf("first run = %+v, want non-empty ID and CorrelationID", first)
	}
	for i := 1; i < callers; i++ {
		if results[i].ID != first.ID || results[i].CorrelationID != first.CorrelationID {
			t.Fatalf("caller %d got (%q, %q), want (%q, %q)", i, results[i].ID, results[i].CorrelationID, first.ID, first.CorrelationID)
		}
	}

	// Different ClientRequestID gets a distinct CorrelationID (never cross-deduped).
	other, err := controller.SchedulerRuns().StartSchedulerRun(ctx, schedulers.SchedulerRunRequest{
		SchedulerID:     scheduler.Summary.ID,
		TriggerID:       "trig-1",
		ClientRequestID: "idem-key-2",
		PayloadJSON:     `{}`,
	})
	if err != nil {
		t.Fatalf("StartSchedulerRun idem-key-2: %v", err)
	}
	if other.ID == first.ID || other.CorrelationID == first.CorrelationID {
		t.Fatalf("distinct key collided: first=%+v other=%+v", first, other)
	}
	waitForSchedulerRunTerminal(t, ctx, store, scheduler.Summary.ID, first.ID)
	waitForSchedulerRunTerminal(t, ctx, store, scheduler.Summary.ID, other.ID)

	// Grouping is independent of the idempotency key. Replaying with a different
	// valid group must not move the original run, while a malformed group is
	// rejected even on replay.
	request := schedulers.SchedulerRunRequest{SchedulerID: scheduler.Summary.ID, TriggerID: "trig-1", ClientRequestID: "idem-key-3", CorrelationID: first.CorrelationID, PayloadJSON: `{}`}
	grouped, err := controller.SchedulerRuns().StartSchedulerRun(ctx, request)
	if err != nil || grouped.ID == first.ID || grouped.CorrelationID != first.CorrelationID {
		t.Fatalf("shared group run = %+v, err = %v", grouped, err)
	}
	waitForSchedulerRunTerminal(t, ctx, store, scheduler.Summary.ID, grouped.ID)
	request.CorrelationID = "other-group"
	replay, err := controller.SchedulerRuns().StartSchedulerRun(ctx, request)
	if err != nil || replay.ID != grouped.ID || replay.CorrelationID != first.CorrelationID {
		t.Fatalf("replayed run = %+v, err = %v", replay, err)
	}

	request.CorrelationID = "invalid replay group"
	if _, err := controller.SchedulerRuns().StartSchedulerRun(ctx, request); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("replay with invalid group: %v", err)
	}

	request.ClientRequestID = "new-key"
	if _, err := controller.SchedulerRuns().StartSchedulerRun(ctx, request); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("new request with invalid group: %v", err)
	}

	// Pre-v29 interrupted run recovery: preserves existing correlation_id, updates
	// its own real event_delivery via MarkEventDeliveryFailedByRun, and ignores
	// hostile eventId in PayloadJSON.
	preEvent, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID:             "evt-real-pre",
		Topic:          "runtime.idem",
		Source:         domain.TopicEventSourceScheduler,
		CorrelationID:  "corr-pre",
		PayloadHash:    events.PayloadSHA256(`{}`),
		PayloadJSON:    `{}`,
		DispatchStatus: domain.TopicEventDispatchPublishedToBus,
		CreatedAt:      time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("create preEvent: %v", err)
	}
	if err := store.CreateSchedulerRun(ctx, domain.SchedulerRunSummary{
		ID:            "run-pre-interrupted",
		SchedulerID:   scheduler.Summary.ID,
		TriggerID:     "trig-1",
		TriggerKind:   domain.SchedulerTriggerKindEvent,
		TriggerSource: "runtime.idem",
		CorrelationID: "corr-pre",
		// Empty TriggerEventID simulates a pre-v29 row; PayloadJSON is hostile.
		Status:      domain.SchedulerRunStatusRunning,
		StartedAt:   time.Now().UTC().Add(-2 * time.Minute),
		PayloadJSON: `{"eventId":"evt-forged-recovery"}`,
	}); err != nil {
		t.Fatalf("create pre-v29 interrupted run: %v", err)
	}
	if err := store.UpsertEventDelivery(ctx, domain.EventDelivery{
		EventID:     preEvent.ID,
		SchedulerID: scheduler.Summary.ID,
		TriggerID:   "trig-1",
		RunID:       "run-pre-interrupted",
		Status:      domain.EventDeliveryStatusRunStarted,
	}); err != nil {
		t.Fatalf("upsert pre-v29 delivery: %v", err)
	}

	if err := controller.RecoverInterruptedRuns(ctx, time.Now().UTC()); err != nil {
		t.Fatalf("RecoverInterruptedRuns: %v", err)
	}
	recovered, err := store.GetSchedulerRun(ctx, scheduler.Summary.ID, "run-pre-interrupted")
	if err != nil {
		t.Fatalf("GetSchedulerRun recovered: %v", err)
	}
	if recovered.Status != domain.SchedulerRunStatusFailed || recovered.CorrelationID != "corr-pre" {
		t.Fatalf("recovered run = %+v, want failed with preserved correlation_id", recovered)
	}
	realDelivery, found, err := store.GetEventDelivery(ctx, preEvent.ID, scheduler.Summary.ID, "trig-1")
	if err != nil || !found || realDelivery.Status != domain.EventDeliveryStatusRunFailed {
		t.Fatalf("real delivery after recovery = %+v/%v/%v, want run_failed", realDelivery, found, err)
	}
	forgedDeliveries, err := store.ListEventDeliveries(ctx, []string{"evt-forged-recovery"})
	if err != nil {
		t.Fatalf("ListEventDeliveries forged: %v", err)
	}
	if len(forgedDeliveries) != 0 {
		t.Fatalf("recovery forged delivery from PayloadJSON: %+v", forgedDeliveries)
	}
}

type traceScriptEngine struct {
	onExecute func(context.Context, schedulers.SchedulerExecutionRequest, schedulers.SchedulerHost) (schedulers.SchedulerExecutionResult, error)
}

func (e *traceScriptEngine) Validate(context.Context, string, string) (schedulers.SchedulerValidationResult, error) {
	return schedulers.SchedulerValidationResult{}, nil
}

func (e *traceScriptEngine) Execute(ctx context.Context, req schedulers.SchedulerExecutionRequest, host schedulers.SchedulerHost) (schedulers.SchedulerExecutionResult, error) {
	return e.onExecute(ctx, req, host)
}

func waitForSchedulerRunTerminal(t *testing.T, ctx context.Context, store *configstore.ConfigStore, schedulerID, runID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		run, err := store.GetSchedulerRun(ctx, schedulerID, runID)
		if err != nil {
			t.Fatalf("GetSchedulerRun(%s, %s): %v", schedulerID, runID, err)
		}
		if run.Status != domain.SchedulerRunStatusRunning {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for scheduler run %s/%s to reach terminal state", schedulerID, runID)
}

func waitForSchedulerRunsCountTerminal(t *testing.T, ctx context.Context, store *configstore.ConfigStore, schedulerID string, wantCount int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := store.ListSchedulerRuns(ctx, schedulerID, wantCount+5)
		if err != nil {
			t.Fatalf("ListSchedulerRuns(%s): %v", schedulerID, err)
		}
		terminal := 0
		for _, r := range runs {
			if r.Status != domain.SchedulerRunStatusRunning {
				terminal++
			}
		}
		if terminal >= wantCount {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d terminal runs on scheduler %s", wantCount, schedulerID)
}
