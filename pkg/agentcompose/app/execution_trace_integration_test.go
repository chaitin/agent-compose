package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/labstack/echo/v4"
	"github.com/samber/do/v2"

	"github.com/chaitin/agent-compose/pkg/agentcompose/api"
	"github.com/chaitin/agent-compose/pkg/compose"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/events"
	"github.com/chaitin/agent-compose/pkg/events/webhooks"
	"github.com/chaitin/agent-compose/pkg/eventstream"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	"github.com/chaitin/agent-compose/pkg/storage/configstore"
	storagedb "github.com/chaitin/agent-compose/pkg/storage/database"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

func TestIntegrationEventMaxHopDepthWiring(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DATA_ROOT", root)
	t.Setenv("SANDBOX_ROOT", filepath.Join(root, "sandboxes"))
	t.Setenv("RUNTIME_DRIVER", driverpkg.RuntimeDriverDocker)
	t.Setenv("DOCKER_IMAGE", "guest:latest")
	t.Setenv("LLM_API_ENDPOINT", "")
	t.Setenv("EVENT_DISPATCH_MAX_HOP_DEPTH", "2")

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	di := do.New()
	appconfig.Setup(di)
	do.ProvideValue(di, ctx)
	do.ProvideValue(di, slog.Default())
	RegisterDependencies(di)

	db := do.MustInvoke[*storagedb.Database](di)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})

	cfg := do.MustInvoke[*appconfig.Config](di)
	if cfg.EventMaxHopDepth != 2 {
		t.Fatalf("cfg.EventMaxHopDepth = %d, want 2", cfg.EventMaxHopDepth)
	}

	store := do.MustInvoke[*configstore.ConfigStore](di)
	bus := do.MustInvoke[*schedulers.Bus](di)
	dispatcher := do.MustInvoke[*events.Dispatcher](di)
	controller := do.MustInvoke[*schedulers.Controller](di)

	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID:             "evt-within-hop",
		Topic:          "runtime.trace.ok",
		Source:         domain.TopicEventSourceScheduler,
		CorrelationID:  "corr-hop-wiring",
		PayloadHash:    events.PayloadSHA256(`{}`),
		PayloadJSON:    `{}`,
		DispatchStatus: domain.TopicEventDispatchPending,
		HopDepth:       2,
		PublisherType:  domain.TopicEventSourceScheduler,
		CreatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create within-hop event: %v", err)
	}
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID:             "evt-over-hop",
		Topic:          "runtime.trace.over",
		Source:         domain.TopicEventSourceScheduler,
		CorrelationID:  "corr-hop-wiring",
		PayloadHash:    events.PayloadSHA256(`{}`),
		PayloadJSON:    `{}`,
		DispatchStatus: domain.TopicEventDispatchPending,
		HopDepth:       3,
		PublisherType:  domain.TopicEventSourceScheduler,
		CreatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create over-hop event: %v", err)
	}

	dispatcher.DispatchOnce(ctx, 10)

	// Only the depth-2 event should be published onto the bus.
	select {
	case got := <-bus.Events():
		if got.EventID != "evt-within-hop" {
			t.Fatalf("bus event = %q, want evt-within-hop", got.EventID)
		}
		if got.Release != nil {
			got.Release()
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected depth-2 event to reach scheduler bus")
	}
	select {
	case extra := <-bus.Events():
		t.Fatalf("unexpected extra bus event for over-depth record: %+v", extra)
	case <-time.After(50 * time.Millisecond):
	}

	overStored, err := store.GetEvent(ctx, "evt-over-hop")
	if err != nil {
		t.Fatalf("GetEvent evt-over-hop: %v", err)
	}
	if overStored.DispatchStatus != domain.TopicEventDispatchDeadLetter ||
		overStored.DispatchReason != domain.EventDispatchReasonMaxHopDepthExceeded {
		t.Fatalf("evt-over-hop = status:%q reason:%q, want dead_letter / max_hop_depth_exceeded",
			overStored.DispatchStatus, overStored.DispatchReason)
	}

	// Defense-in-depth: NewSchedulerController also enforces cfg.EventMaxHopDepth
	// when an over-depth event is dispatched directly.
	var deadLetterReason string
	controller.DispatchEvent(domain.SchedulerTopicEvent{
		EventID:   "evt-direct-over-hop",
		Topic:     "runtime.trace.over",
		Source:    domain.TopicEventSourceScheduler,
		HopDepth:  3,
		CreatedAt: time.Now().UTC(),
		DeadLetter: func(_ context.Context, dispatchReason, _ string) error {
			deadLetterReason = dispatchReason
			return nil
		},
	})
	if deadLetterReason != domain.EventDispatchReasonMaxHopDepthExceeded {
		t.Fatalf("controller direct dead-letter reason = %q, want %q",
			deadLetterReason, domain.EventDispatchReasonMaxHopDepthExceeded)
	}
}

type traceChainSchedulerEngine struct {
	ran chan string
}

func (*traceChainSchedulerEngine) Validate(context.Context, string, string) (schedulers.SchedulerValidationResult, error) {
	return schedulers.SchedulerValidationResult{}, nil
}

func (e *traceChainSchedulerEngine) Execute(ctx context.Context, req schedulers.SchedulerExecutionRequest, host schedulers.SchedulerHost) (schedulers.SchedulerExecutionResult, error) {
	if req.Trigger != nil && req.Trigger.Topic == "webhook.trace.start" {
		// Deliberately attempt to spoof correlationId/parentEventId/hopDepth in the
		// child payload; runtime context must win over payload fields.
		if _, err := host.PublishEvent(ctx, "runtime.trace.next", `{"correlationId":"corr-spoofed","parentEventId":"evt-spoofed","hopDepth":0,"step":"child"}`); err != nil {
			return schedulers.SchedulerExecutionResult{}, err
		}
	}
	if req.Trigger != nil {
		e.ran <- req.Trigger.ID
	}
	return schedulers.SchedulerExecutionResult{ResultJSON: `{"ok":true}`}, nil
}

func seedExecutionTraceScheduler(
	t *testing.T,
	ctx context.Context,
	store *configstore.ConfigStore,
	projectID string,
	agentID string,
	agentName string,
	schedulerID string,
	topic string,
) domain.Scheduler {
	t.Helper()
	specJSON, err := (&compose.NormalizedProjectSpec{
		Name: projectID,
		Agents: []compose.NormalizedAgentSpec{{
			Name: agentName, Enabled: true,
			Scheduler: &compose.NormalizedSchedulerSpec{
				Enabled: true, SandboxPolicy: domain.SchedulerSandboxPolicyNew,
				ConcurrencyPolicy: domain.SchedulerConcurrencyPolicyParallel,
				Script:            fmt.Sprintf("scheduler.on(%q, async function () {});", topic),
			},
		}},
	}).MarshalCanonicalJSON(false)
	if err != nil {
		t.Fatalf("marshal project spec: %v", err)
	}
	project, err := store.UpsertProject(ctx, domain.ProjectRecord{ID: projectID, Name: projectID})
	if err != nil {
		t.Fatalf("upsert project: %v", err)
	}
	revision, _, err := store.SaveProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID,
		SpecHash:  schedulerID + "-spec",
		SpecJSON:  string(specJSON),
	})
	if err != nil {
		t.Fatalf("save project revision: %v", err)
	}
	if _, err := store.UpsertProjectAgent(ctx, domain.ProjectAgentRecord{
		ID: agentID, ProjectID: project.ID, AgentName: agentName, Revision: revision.Revision,
		SchedulerEnabled: true, SpecJSON: "{}",
	}); err != nil {
		t.Fatalf("upsert project agent: %v", err)
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: schedulerID, ProjectID: project.ID, SchedulerID: schedulerID, AgentName: agentName,
		Revision: revision.Revision, Enabled: true, TriggerCount: 1, SpecJSON: "{}",
	}); err != nil {
		t.Fatalf("upsert project scheduler: %v", err)
	}
	if _, err := store.ReplaceSchedulerTriggers(ctx, schedulerID, []domain.SchedulerTrigger{{
		ID: schedulerID + "-trigger", Kind: domain.SchedulerTriggerKindEvent,
		Topic: topic, Enabled: true,
	}}); err != nil {
		t.Fatalf("replace scheduler triggers: %v", err)
	}
	scheduler, err := store.GetScheduler(ctx, schedulerID)
	if err != nil {
		t.Fatalf("load scheduler %s: %v", schedulerID, err)
	}
	return scheduler
}

func TestIntegrationExecutionTraceWebhookToChildRunAndStream(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DATA_ROOT", root)
	t.Setenv("SANDBOX_ROOT", filepath.Join(root, "sandboxes"))
	t.Setenv("RUNTIME_DRIVER", driverpkg.RuntimeDriverDocker)
	t.Setenv("DOCKER_IMAGE", "guest:latest")
	t.Setenv("LLM_API_ENDPOINT", "")
	t.Setenv("EVENT_STREAM_ENABLED", "true")
	t.Setenv("EVENT_DISPATCH_MAX_HOP_DEPTH", "4")

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	engine := &traceChainSchedulerEngine{ran: make(chan string, 4)}
	di := do.New()
	appconfig.Setup(di)
	do.ProvideValue(di, ctx)
	do.ProvideValue(di, slog.Default())
	do.ProvideValue(di, echo.New())
	RegisterDependencies(di)
	do.Override(di, func(do.Injector) (schedulers.SchedulerEngine, error) {
		return engine, nil
	})

	db := do.MustInvoke[*storagedb.Database](di)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	RegisterRoutes(di)

	echoApp := do.MustInvoke[*echo.Echo](di)
	store := do.MustInvoke[*configstore.ConfigStore](di)
	bus := do.MustInvoke[*schedulers.Bus](di)
	dispatcher := do.MustInvoke[*events.Dispatcher](di)
	controller := do.MustInvoke[*schedulers.Controller](di)
	broker := do.MustInvoke[*eventstream.Broker](di)
	t.Cleanup(broker.Close)

	const projectID = "trace-e2e-project"
	schedA := seedExecutionTraceScheduler(t, ctx, store, projectID, "agent-a", "worker-a", "sched-a", "webhook.trace.start")
	schedB := seedExecutionTraceScheduler(t, ctx, store, projectID, "agent-b", "worker-b", "sched-b", "runtime.trace.next")
	if err := controller.Refresh(ctx); err != nil {
		t.Fatalf("controller.Refresh: %v", err)
	}
	t.Cleanup(func() {
		waitCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for _, id := range []string{schedA.Summary.ID, schedB.Summary.ID} {
			for controller.WithIdleScheduler(waitCtx, id, func(context.Context) error { return nil }) != nil {
				select {
				case <-tick.C:
				case <-waitCtx.Done():
					t.Errorf("waiting for scheduler %q to become idle: %v", id, waitCtx.Err())
					return
				}
			}
		}
	})

	const token = "trace-e2e-token"
	if _, err := store.UpsertWebhookSource(ctx, domain.WebhookSource{
		ID: "trace-source", Name: "Trace source", Enabled: true, Provider: "generic",
		TopicPrefix: "webhook.trace.", TokenHash: webhooks.TokenHash(token),
	}); err != nil {
		t.Fatalf("UpsertWebhookSource: %v", err)
	}

	filter, err := eventstream.NewFilter([]string{projectID}, []string{eventstream.TypeExecutionEventChanged}, eventstream.SeverityInfo, false)
	if err != nil {
		t.Fatalf("NewFilter: %v", err)
	}
	sub, _, err := broker.Subscribe(filter, "")
	if err != nil {
		t.Fatalf("broker.Subscribe: %v", err)
	}
	t.Cleanup(sub.Close)

	// 1. Invalid X-Correlation-ID header must be rejected with 400.
	badReq := httptest.NewRequest(http.MethodPost, "/api/webhooks/webhook.trace.start", strings.NewReader(`{"hello":"world"}`))
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("Authorization", "Bearer "+token)
	badReq.Header.Set("X-Correlation-ID", "bad correlation id with spaces")
	badRec := httptest.NewRecorder()
	echoApp.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid X-Correlation-ID status = %d, want 400; body=%s", badRec.Code, badRec.Body.String())
	}

	// 2. Valid webhook with X-Correlation-ID header takes precedence over body correlation_id.
	const correlationID = "corr-e2e-001"
	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/webhook.trace.start", strings.NewReader(`{"correlation_id":"corr-body-ignored","action":"go"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Correlation-ID", correlationID)
	rec := httptest.NewRecorder()
	echoApp.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("webhook status = %d, want 202; body=%s", rec.Code, rec.Body.String())
	}
	var accepted webhooks.AcceptedResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil {
		t.Fatalf("decode accepted response: %v", err)
	}
	if accepted.CorrelationID != correlationID || accepted.EventID == "" {
		t.Fatalf("accepted response = %+v, want correlation_id=%q and non-empty event_id", accepted, correlationID)
	}

	// Unowned webhook creation must not emit execution.event.changed before any run is linked.
	expectNoBridgeEvent(t, sub)

	// 3. Drive dispatch pass 1: webhook -> sched-a -> publishes runtime.trace.next.
	dispatcher.DispatchOnce(ctx, 10)
	select {
	case evt := <-bus.Events():
		controller.DispatchEvent(evt)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for webhook event on bus")
	}
	select {
	case trigID := <-engine.ran:
		if trigID != schedA.Summary.ID+"-trigger" {
			t.Fatalf("first trigger = %q, want %s-trigger", trigID, schedA.Summary.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sched-a to run")
	}

	// Wait for sched-a run to finish and persist child event before pass 2.
	waitForSchedulerRunSucceeded := func(schedulerID string) domain.SchedulerRunSummary {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			runs, err := store.ListSchedulerRuns(ctx, schedulerID, 10)
			if err != nil {
				t.Fatalf("ListSchedulerRuns(%s): %v", schedulerID, err)
			}
			for _, r := range runs {
				if r.Status == domain.SchedulerRunStatusSucceeded {
					return r
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s run to succeed", schedulerID)
		return domain.SchedulerRunSummary{}
	}
	runA := waitForSchedulerRunSucceeded(schedA.Summary.ID)

	// 4. Drive dispatch pass 2: runtime.trace.next -> sched-b.
	dispatcher.DispatchOnce(ctx, 10)
	select {
	case evt := <-bus.Events():
		controller.DispatchEvent(evt)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for child event on bus")
	}
	select {
	case trigID := <-engine.ran:
		if trigID != schedB.Summary.ID+"-trigger" {
			t.Fatalf("second trigger = %q, want %s-trigger", trigID, schedB.Summary.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sched-b to run")
	}
	runB := waitForSchedulerRunSucceeded(schedB.Summary.ID)

	// 5. Verify ListCorrelationEvents RPC returns the ordered 2-event chain with trusted parent/provenance.
	eventHandler := api.NewEventStreamHandler(broker).WithCorrelationEventStore(store)
	resp, err := eventHandler.ListCorrelationEvents(ctx, connect.NewRequest(&agentcomposev2.ListCorrelationEventsRequest{
		CorrelationId: correlationID,
	}))
	if err != nil {
		t.Fatalf("ListCorrelationEvents: %v", err)
	}
	if resp.Msg.GetTruncated() || len(resp.Msg.GetEvents()) != 2 {
		t.Fatalf("ListCorrelationEvents = truncated:%v len:%d, want false / 2", resp.Msg.GetTruncated(), len(resp.Msg.GetEvents()))
	}
	rootEvt := resp.Msg.GetEvents()[0]
	childEvt := resp.Msg.GetEvents()[1]
	if rootEvt.GetEventId() != accepted.EventID ||
		rootEvt.GetCorrelationId() != correlationID ||
		rootEvt.GetParentEventId() != "" ||
		rootEvt.GetPublisherType() != domain.TopicEventSourceWebhook ||
		rootEvt.GetTopic() != "webhook.trace.start" ||
		rootEvt.GetDispatchStatus() != agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_PUBLISHED_TO_BUS {
		t.Fatalf("root ExecutionEvent = %+v", rootEvt)
	}
	if childEvt.GetCorrelationId() != correlationID ||
		childEvt.GetParentEventId() != accepted.EventID ||
		childEvt.GetPublisherType() != domain.TopicEventSourceScheduler ||
		childEvt.GetPublisherProjectId() != projectID ||
		childEvt.GetPublisherRunId() != runA.ID ||
		childEvt.GetTopic() != "runtime.trace.next" ||
		childEvt.GetDispatchStatus() != agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_PUBLISHED_TO_BUS {
		t.Fatalf("child ExecutionEvent = %+v", childEvt)
	}

	// 6. Verify persisted scheduler run provenance.
	if runA.CorrelationID != correlationID ||
		runA.TriggerEventID != accepted.EventID ||
		runA.TriggerSource != "webhook.trace.start" ||
		runA.TriggerPublisherType != domain.TopicEventSourceWebhook ||
		runA.TriggerPublisherRunID != "" {
		t.Fatalf("runA provenance = %+v", runA)
	}
	if runB.CorrelationID != correlationID ||
		runB.TriggerEventID != childEvt.GetEventId() ||
		runB.TriggerSource != "runtime.trace.next" ||
		runB.TriggerPublisherType != domain.TopicEventSourceScheduler ||
		runB.TriggerPublisherRunID != runA.ID {
		t.Fatalf("runB provenance = %+v", runB)
	}

	// 7. Verify WatchEvents stream delivered post-commit execution.event.changed
	//    notifications for both the confirmed webhook delivery and the child event.
	seenEventIDs := map[string]bool{}
	drainDeadline := time.After(2 * time.Second)
	for !seenEventIDs[accepted.EventID] || !seenEventIDs[childEvt.GetEventId()] {
		select {
		case streamEvt := <-sub.Events():
			if streamEvt.Type != eventstream.TypeExecutionEventChanged || streamEvt.ProjectID != projectID {
				t.Fatalf("unexpected stream event: %+v", streamEvt)
			}
			if streamEvt.ExecutionEventChanged == nil {
				t.Fatalf("stream event missing ExecutionEventChanged payload: %+v", streamEvt)
			}
			seenEventIDs[streamEvt.ExecutionEventChanged.EventID] = true
		case <-drainDeadline:
			t.Fatalf("timed out waiting for execution.event.changed notifications; seen=%v, want %q and %q",
				seenEventIDs, accepted.EventID, childEvt.GetEventId())
		}
	}
}
