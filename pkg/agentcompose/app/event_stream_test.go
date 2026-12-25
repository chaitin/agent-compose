package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/pkg/agentcompose/api"
	"github.com/chaitin/agent-compose/pkg/events"
	"github.com/chaitin/agent-compose/pkg/eventstream"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runlog"
	"github.com/chaitin/agent-compose/pkg/runs"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	"github.com/chaitin/agent-compose/pkg/storage/configstore"
	"github.com/chaitin/agent-compose/pkg/storage/sqlite"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

func testEventStreamBridge(t *testing.T) (*eventStreamBridge, *eventstream.Subscription) {
	t.Helper()
	cfg := eventstream.DefaultConfig()
	cfg.Enabled = true
	cfg.Heartbeat = time.Hour
	broker := eventstream.NewBroker(cfg)
	t.Cleanup(broker.Close)
	bridge := &eventStreamBridge{
		broker:          broker,
		sandboxProjects: make(map[string]string),
		sandboxVMStatus: make(map[string]string),
	}
	filter, err := eventstream.NewFilter(nil, nil, eventstream.SeverityInfo, true)
	if err != nil {
		t.Fatalf("NewFilter: %v", err)
	}
	sub, _, err := broker.Subscribe(filter, "")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(sub.Close)
	return bridge, sub
}

func receiveBridgeEvent(t *testing.T, sub *eventstream.Subscription) *eventstream.Event {
	t.Helper()
	select {
	case event, ok := <-sub.Events():
		if !ok {
			t.Fatal("subscription closed")
		}
		return event
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for event")
		return nil
	}
}

func TestEventStreamBridgeRunStatusAndLog(t *testing.T) {
	bridge, sub := testEventStreamBridge(t)
	occurred := time.Unix(1700000000, 0).UTC()
	before := domain.ProjectRunRecord{RunID: "run-1", ProjectID: "p1", SandboxID: "s1", Status: domain.ProjectRunStatusRunning}
	after := before
	after.Status = domain.ProjectRunStatusFailed
	after.Error = "boom"
	after.ErrorStack = "stack"
	after.UpdatedAt = occurred
	bridge.RunStatusChanged(context.Background(), before, after)

	event := receiveBridgeEvent(t, sub)
	if event.Type != eventstream.TypeRunStatus || event.ProjectID != "p1" || event.Severity != eventstream.SeverityError {
		t.Fatalf("run status event = %+v", event)
	}
	if event.RunStatus == nil || event.RunStatus.Run.RunID != "run-1" ||
		event.RunStatus.PreviousStatus != domain.ProjectRunStatusRunning || event.RunStatus.ErrorStack != "stack" {
		t.Fatalf("run status payload = %+v", event.RunStatus)
	}
	if got := bridge.sandboxProject("s1"); got != "p1" {
		t.Fatalf("cached sandbox project = %q", got)
	}

	bridge.PublishRunLog(runs.RunLogEvent{
		RunID: "run-1", ProjectID: "p1", SandboxID: "s1", Stream: "stdout",
		EntryType: "output", Entry: &runlog.Entry{Type: runlog.EntryOutput, Stream: "stdout", Data: "hello\n", Seq: 1},
		Data: "hello\n", Offset: 6, CreatedAt: occurred,
	})
	logEvent := receiveBridgeEvent(t, sub)
	// A structured entry carries its payload in Entry; Data stays empty so the
	// entry's bytes are not duplicated on the wire.
	if logEvent.Type != eventstream.TypeRunLog || logEvent.RunLog == nil || logEvent.RunLog.Data != "" ||
		logEvent.RunLog.Offset != 6 || logEvent.RunLog.Format != "text" || logEvent.RunLog.EntryType != "output" ||
		logEvent.RunLog.Entry == nil || logEvent.RunLog.Entry.Type != runlog.EntryOutput {
		t.Fatalf("run log event = %+v", logEvent)
	}
}

func TestEventStreamBridgeLegacyRunLogKeepsData(t *testing.T) {
	bridge, sub := testEventStreamBridge(t)
	bridge.PublishRunLog(runs.RunLogEvent{
		RunID: "run-1", ProjectID: "p1", Stream: "stdout", EntryType: "output", Data: "legacy\n",
	})
	event := receiveBridgeEvent(t, sub)
	if event.RunLog == nil || event.RunLog.Data != "legacy\n" || event.RunLog.Entry != nil {
		t.Fatalf("legacy run log event = %+v", event)
	}
}

func TestEventStreamBridgePublishesEmptyStructuredRunLogEntry(t *testing.T) {
	bridge, sub := testEventStreamBridge(t)
	entry := &runlog.Entry{Type: runlog.EntryTurnEnd, Seq: 4, StopReason: "end_turn"}
	bridge.PublishRunLog(runs.RunLogEvent{
		RunID: "run-1", ProjectID: "p1", Seq: 4, EntryType: "turn_end", Entry: entry,
	})
	event := receiveBridgeEvent(t, sub)
	if event.Type != eventstream.TypeRunLog || event.RunLog == nil || event.RunLog.Data != "" ||
		event.RunLog.EntryType != "turn_end" || event.RunLog.Entry != entry {
		t.Fatalf("empty structured run log event = %+v", event)
	}

	// An event with neither text nor a log sequence number has nothing to
	// report; it must not precede the next real event.
	bridge.PublishRunLog(runs.RunLogEvent{RunID: "run-1", ProjectID: "p1"})
	bridge.PublishRunLog(runs.RunLogEvent{
		RunID: "run-1", ProjectID: "p1", Seq: 5, EntryType: "output", Data: "after\n",
	})
	next := receiveBridgeEvent(t, sub)
	if next.RunLog == nil || next.RunLog.Data != "after\n" {
		t.Fatalf("zero-value run log event was published: %+v", next)
	}
}

func TestEventStreamBridgePublishesRunLogBeforeTerminalStatus(t *testing.T) {
	bridge, sub := testEventStreamBridge(t)
	hub := runs.NewRunLogHub()
	hub.SetObserver(bridge.PublishRunLog)
	hub.Publish(runs.RunLogEvent{RunID: "run-1", ProjectID: "p1", Seq: 9, EntryType: "turn_end"})
	bridge.RunStatusChanged(context.Background(),
		domain.ProjectRunRecord{RunID: "run-1", ProjectID: "p1", Status: domain.ProjectRunStatusRunning},
		domain.ProjectRunRecord{RunID: "run-1", ProjectID: "p1", Status: domain.ProjectRunStatusSucceeded},
	)

	first := receiveBridgeEvent(t, sub)
	if first.Type != eventstream.TypeRunLog || first.RunLog == nil || first.RunLog.EntryType != "turn_end" {
		t.Fatalf("first event = %+v, want the final run log chunk", first)
	}
	second := receiveBridgeEvent(t, sub)
	if second.Type != eventstream.TypeRunStatus || second.RunStatus == nil || second.RunStatus.Run.Status != domain.ProjectRunStatusSucceeded {
		t.Fatalf("second event = %+v, want the terminal run status", second)
	}
}

func TestEventStreamBridgeSchedulerEvents(t *testing.T) {
	bridge, sub := testEventStreamBridge(t)
	created := time.Unix(1700000001, 0).UTC()
	bridge.SchedulerEventAdded(context.Background(), domain.SchedulerEvent{
		ID: "event-1", SchedulerID: "sch-1", Type: "scheduler.log", Level: "warn", Message: "careful", CreatedAt: created,
	}, "p1", "worker")
	event := receiveBridgeEvent(t, sub)
	if event.Type != eventstream.TypeSchedulerEvent || event.ProjectID != "p1" || event.Severity != eventstream.SeverityWarning {
		t.Fatalf("scheduler event = %+v", event)
	}
	if event.SchedulerEvent == nil || event.SchedulerEvent.Event.ID != "event-1" || event.SchedulerEvent.AgentName != "worker" {
		t.Fatalf("scheduler payload = %+v", event.SchedulerEvent)
	}

	bridge.SchedulerRunStatusChanged(context.Background(), domain.SchedulerRunStatusRunning, domain.SchedulerRunSummary{
		ID: "srun-1", SchedulerID: "sch-1", Status: domain.SchedulerRunStatusFailed, Error: "boom",
		StartedAt: created, CompletedAt: created.Add(time.Second),
	}, "p1", "worker")
	runEvent := receiveBridgeEvent(t, sub)
	if runEvent.Type != eventstream.TypeSchedulerRunStatus || runEvent.Severity != eventstream.SeverityError ||
		runEvent.SchedulerRunStatus == nil || runEvent.SchedulerRunStatus.PreviousStatus != domain.SchedulerRunStatusRunning {
		t.Fatalf("scheduler run event = %+v", runEvent)
	}
}

func TestEventStreamBridgeSandboxAttributionAndCellOutput(t *testing.T) {
	bridge, sub := testEventStreamBridge(t)
	// Run status populates the sandbox-to-project cache used by sandbox events.
	bridge.RunStatusChanged(context.Background(), domain.ProjectRunRecord{}, domain.ProjectRunRecord{
		RunID: "run-1", ProjectID: "p1", SandboxID: "s1", Status: domain.ProjectRunStatusRunning,
	})
	receiveBridgeEvent(t, sub)

	summary := domain.SandboxSummary{ID: "s1", Title: "worker", Driver: "docker", VMStatus: domain.VMStatusRunning}
	bridge.PublishSandboxWatch(sandboxes.WatchEvent{
		SandboxID: "s1", EventType: sandboxes.WatchEventTypeSandboxUpdated, Sandbox: &summary,
	})
	statusEvent := receiveBridgeEvent(t, sub)
	if statusEvent.Type != eventstream.TypeSandboxStatus || statusEvent.ProjectID != "p1" ||
		statusEvent.SandboxStatus == nil || statusEvent.SandboxStatus.Summary.ID != "s1" {
		t.Fatalf("sandbox status event = %+v", statusEvent)
	}

	summary.VMStatus = domain.VMStatusFailed
	bridge.PublishSandboxWatch(sandboxes.WatchEvent{
		SandboxID: "s1", EventType: sandboxes.WatchEventTypeSandboxUpdated, Sandbox: &summary,
	})
	failedEvent := receiveBridgeEvent(t, sub)
	if failedEvent.Severity != eventstream.SeverityError || failedEvent.SandboxStatus.PreviousVMStatus != domain.VMStatusRunning {
		t.Fatalf("sandbox failure event = %+v", failedEvent)
	}

	bridge.PublishSandboxWatch(sandboxes.WatchEvent{
		SandboxID: "s1", EventType: sandboxes.WatchEventTypeEventAdded,
		Event: &domain.SandboxEvent{ID: "se-1", Type: "sandbox.test", Level: "info", Message: "hello"},
	})
	eventAdded := receiveBridgeEvent(t, sub)
	if eventAdded.Type != eventstream.TypeSandboxEvent || eventAdded.SandboxEvent == nil ||
		eventAdded.SandboxEvent.Event.ID != "se-1" || eventAdded.ProjectID != "p1" {
		t.Fatalf("sandbox event = %+v", eventAdded)
	}

	bridge.PublishSandboxWatch(sandboxes.WatchEvent{
		SandboxID: "s1", EventType: sandboxes.WatchEventTypeCellOutput, CellID: "cell-1",
		Chunk: "output", Stream: domain.StdioStdout,
	})
	cellEvent := receiveBridgeEvent(t, sub)
	if cellEvent.Type != eventstream.TypeSandboxCellOutput || cellEvent.ProjectID != "p1" ||
		cellEvent.SandboxCellOutput == nil || cellEvent.SandboxCellOutput.CellID != "cell-1" ||
		cellEvent.SandboxCellOutput.Data != "output" {
		t.Fatalf("cell output event = %+v", cellEvent)
	}
}

func TestEventStreamBridgeAttributionsFromSandboxTags(t *testing.T) {
	bridge, sub := testEventStreamBridge(t)
	summary := domain.SandboxSummary{
		ID: "s2", VMStatus: domain.VMStatusRunning,
		Tags: []domain.SandboxTag{{Name: "project", Value: "p2"}, {Name: "agent", Value: "worker"}},
	}
	bridge.PublishSandboxWatch(sandboxes.WatchEvent{
		SandboxID: "s2", EventType: sandboxes.WatchEventTypeSandboxUpdated, Sandbox: &summary,
	})
	event := receiveBridgeEvent(t, sub)
	if event.ProjectID != "p2" {
		t.Fatalf("sandbox event project = %q, want p2", event.ProjectID)
	}
}

func TestEventStreamBridgeStructuredRunAndSchedulerUpdates(t *testing.T) {
	bridge, sub := testEventStreamBridge(t)
	run := domain.ProjectRunRecord{RunID: "run-1", ProjectID: "p1", SandboxID: "s1"}
	bridge.RunEventsAppended(context.Background(), run, []domain.ProjectRunEventRecord{{
		ID: "event-1", RunID: "run-1", Sequence: 3, Kind: domain.ProjectRunEventKindAgentMessage, Text: "done",
	}})
	runEvent := receiveBridgeEvent(t, sub)
	if runEvent.Type != eventstream.TypeRunEvent || runEvent.ProjectID != "p1" ||
		runEvent.RunEvent == nil || runEvent.RunEvent.Event.Sequence != 3 || runEvent.RunEvent.Event.Text != "done" {
		t.Fatalf("structured run event = %+v", runEvent)
	}

	scheduler := domain.Scheduler{Summary: domain.SchedulerSummary{
		ID: "scheduler-1", ProjectID: "p1", AgentName: "worker", Enabled: false,
	}}
	bridge.SchedulerUpdated(context.Background(), scheduler, schedulers.SchedulerChange{Reason: schedulers.SchedulerChangeDisabled})
	schedulerEvent := receiveBridgeEvent(t, sub)
	if schedulerEvent.Type != eventstream.TypeSchedulerUpdate || schedulerEvent.SchedulerUpdate == nil ||
		schedulerEvent.SchedulerUpdate.SchedulerID != "scheduler-1" || schedulerEvent.SchedulerUpdate.Reason != schedulers.SchedulerChangeDisabled ||
		schedulerEvent.SchedulerUpdate.Enabled {
		t.Fatalf("scheduler update = %+v", schedulerEvent)
	}
}

func TestEventStreamBridgePublishesSandboxRemovedTombstone(t *testing.T) {
	bridge, sub := testEventStreamBridge(t)
	bridge.PublishSandboxWatch(sandboxes.WatchEvent{
		SandboxID: "sandbox-removed",
		EventType: sandboxes.WatchEventTypeSandboxRemoved,
		Sandbox:   &domain.SandboxSummary{ID: "sandbox-removed", VMStatus: domain.VMStatusDeleting, Tags: []domain.SandboxTag{{Name: "project", Value: "p1"}}},
	})
	event := receiveBridgeEvent(t, sub)
	if event.Type != eventstream.TypeSandboxRemoved || event.ProjectID != "p1" ||
		event.SandboxRemoved == nil || event.SandboxRemoved.SandboxID != "sandbox-removed" {
		t.Fatalf("sandbox removed event = %+v", event)
	}
}

func expectNoBridgeEvent(t *testing.T, sub *eventstream.Subscription) {
	t.Helper()
	select {
	case event := <-sub.Events():
		t.Fatalf("unexpected bridge event: %+v", event)
	case <-time.After(25 * time.Millisecond):
	}
}

func TestEventStreamBridgeTopicEventChangedRoutingAndRedaction(t *testing.T) {
	bridge, sub := testEventStreamBridge(t)

	// Unowned webhook with no confirmed projects must never broadcast.
	bridge.TopicEventChanged(configstore.TopicEventChange{
		EventID:        "evt-unowned",
		PublisherType:  domain.TopicEventSourceWebhook,
		DispatchStatus: domain.TopicEventDispatchPending,
	})
	bridge.TopicEventChanged(configstore.TopicEventChange{
		EventID:        "evt-blank-projects",
		PublisherType:  domain.TopicEventSourceWebhook,
		DispatchStatus: domain.TopicEventDispatchNoSubscriber,
		ProjectIDs:     []string{"", "   "},
	})
	expectNoBridgeEvent(t, sub)

	// Multi-project fan-out: publisher project keeps publisher_*; cross-project target redacts publisher_*.
	bridge.TopicEventChanged(configstore.TopicEventChange{
		EventID:            "evt-fanout",
		PublisherType:      domain.TopicEventSourceScheduler,
		PublisherProjectID: "p1",
		PublisherRunID:     "srun-p1",
		DispatchStatus:     domain.TopicEventDispatchDeadLetter,
		ProjectIDs:         []string{"p1", "p2"},
	})

	first := receiveBridgeEvent(t, sub)
	second := receiveBridgeEvent(t, sub)
	expectNoBridgeEvent(t, sub)

	if first.Type != eventstream.TypeExecutionEventChanged || second.Type != eventstream.TypeExecutionEventChanged {
		t.Fatalf("types = %q, %q", first.Type, second.Type)
	}
	if first.ID == second.ID || first.Cursor == second.Cursor {
		t.Fatalf("fan-out copies reused identity: first=%q second=%q", first.ID, second.ID)
	}
	if first.ProjectID != "p1" || second.ProjectID != "p2" {
		t.Fatalf("projects = %q, %q; want sorted p1, p2", first.ProjectID, second.ProjectID)
	}
	if first.Severity != eventstream.SeverityError || second.Severity != eventstream.SeverityError {
		t.Fatalf("severities = %v, %v; want Error", first.Severity, second.Severity)
	}
	if first.ExecutionEventChanged == nil || first.ExecutionEventChanged.EventID != "evt-fanout" ||
		first.ExecutionEventChanged.PublisherType != domain.TopicEventSourceScheduler ||
		first.ExecutionEventChanged.PublisherProjectID != "p1" ||
		first.ExecutionEventChanged.PublisherRunID != "srun-p1" {
		t.Fatalf("publisher project payload = %+v", first.ExecutionEventChanged)
	}
	if second.ExecutionEventChanged == nil || second.ExecutionEventChanged.EventID != "evt-fanout" ||
		second.ExecutionEventChanged.PublisherType != "" ||
		second.ExecutionEventChanged.PublisherProjectID != "" ||
		second.ExecutionEventChanged.PublisherRunID != "" {
		t.Fatalf("cross-project payload must redact publisher_*: %+v", second.ExecutionEventChanged)
	}

	// Webhook delivered to p2 emits only to p2 with empty publisher_*.
	bridge.TopicEventChanged(configstore.TopicEventChange{
		EventID:        "evt-webhook-delivered",
		PublisherType:  domain.TopicEventSourceWebhook,
		DispatchStatus: domain.TopicEventDispatchRetrying,
		ProjectIDs:     []string{"p2"},
	})
	webhookEvt := receiveBridgeEvent(t, sub)
	if webhookEvt.ProjectID != "p2" || webhookEvt.Severity != eventstream.SeverityWarning ||
		webhookEvt.ExecutionEventChanged == nil || webhookEvt.ExecutionEventChanged.EventID != "evt-webhook-delivered" ||
		webhookEvt.ExecutionEventChanged.PublisherType != "" ||
		webhookEvt.ExecutionEventChanged.PublisherProjectID != "" ||
		webhookEvt.ExecutionEventChanged.PublisherRunID != "" {
		t.Fatalf("webhook delivered event = %+v", webhookEvt)
	}
}

func TestEventStreamBridgeTopicEventObserverPostCommitIntegration(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "state.db"), time.Second)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	store := configstore.FromDB(database.DB())

	cfg := eventstream.DefaultConfig()
	cfg.Enabled = true
	cfg.Heartbeat = time.Hour
	broker := eventstream.NewBroker(cfg)
	t.Cleanup(broker.Close)
	bridge := &eventStreamBridge{
		broker:          broker,
		sandboxProjects: make(map[string]string),
		sandboxVMStatus: make(map[string]string),
	}
	store.SetTopicEventObserver(bridge.TopicEventChanged, bridge.ActiveForTopicEvents)

	allFilter, err := eventstream.NewFilter(nil, []string{eventstream.TypeExecutionEventChanged}, eventstream.SeverityInfo, false)
	if err != nil {
		t.Fatalf("NewFilter all: %v", err)
	}
	allSub, _, err := broker.Subscribe(allFilter, "")
	if err != nil {
		t.Fatalf("Subscribe all: %v", err)
	}
	t.Cleanup(allSub.Close)

	p2Filter, err := eventstream.NewFilter([]string{"p2"}, []string{eventstream.TypeExecutionEventChanged}, eventstream.SeverityInfo, false)
	if err != nil {
		t.Fatalf("NewFilter p2: %v", err)
	}
	p2Sub, _, err := broker.Subscribe(p2Filter, "")
	if err != nil {
		t.Fatalf("Subscribe p2: %v", err)
	}
	t.Cleanup(p2Sub.Close)

	// Seed a project and scheduler in p2 so event_delivery resolves to p2.
	p2Project, err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID:         "p2",
		Name:       "project-2",
		SourcePath: filepath.Join(t.TempDir(), "p2.yaml"),
		CreatedAt:  time.Now().UTC(),
		UpdatedAt:  time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	p2Rev, _, err := store.SaveProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: p2Project.ID,
		SpecHash:  "p2-spec",
		SpecJSON:  "{}",
	})
	if err != nil {
		t.Fatalf("SaveProjectRevision: %v", err)
	}
	if _, err := store.UpsertProjectAgent(ctx, domain.ProjectAgentRecord{
		ID:               "agent-p2",
		ProjectID:        p2Project.ID,
		AgentName:        "receiver",
		Revision:         p2Rev.Revision,
		SchedulerEnabled: true,
		SpecJSON:         "{}",
	}); err != nil {
		t.Fatalf("UpsertProjectAgent: %v", err)
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID:          "sched-p2",
		ProjectID:   p2Project.ID,
		SchedulerID: "sched-p2",
		AgentName:   "receiver",
		Revision:    p2Rev.Revision,
		Enabled:     true,
		SpecJSON:    "{}",
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("UpsertProjectScheduler: %v", err)
	}

	// 1. Unowned webhook creation emits nothing.
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID:             "evt-webhook-1",
		Topic:          "webhook.test.ping",
		Source:         domain.TopicEventSourceWebhook,
		CorrelationID:  "corr-wh",
		PayloadJSON:    `{"eventId":"evt-webhook-1","sequence":0}`,
		DispatchStatus: domain.TopicEventDispatchPending,
		PublisherType:  domain.TopicEventSourceWebhook,
	}); err != nil {
		t.Fatalf("CreateEvent webhook: %v", err)
	}
	expectNoBridgeEvent(t, allSub)

	// 2. Scheduler-published event emits once on CreateEvent (to p1 only).
	created, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID:                 "evt-sched-1",
		Topic:              "runtime.job.created",
		Source:             domain.TopicEventSourceScheduler,
		CorrelationID:      "corr-1",
		IdempotencyKey:     "idem-1",
		PayloadJSON:        `{"eventId":"evt-sched-1","sequence":0}`,
		DispatchStatus:     domain.TopicEventDispatchPending,
		PublisherType:      domain.TopicEventSourceScheduler,
		PublisherProjectID: "p1",
		PublisherRunID:     "srun-p1",
	})
	if err != nil {
		t.Fatalf("CreateEvent scheduler: %v", err)
	}
	createdEvt := receiveBridgeEvent(t, allSub)
	expectNoBridgeEvent(t, p2Sub)
	if createdEvt.ProjectID != "p1" || createdEvt.ExecutionEventChanged.EventID != created.ID ||
		createdEvt.ExecutionEventChanged.PublisherRunID != "srun-p1" {
		t.Fatalf("createdEvt = %+v", createdEvt)
	}

	// Idempotent duplicate CreateEvent must NOT re-emit.
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID:                 "evt-sched-dup",
		Topic:              "runtime.job.created",
		Source:             domain.TopicEventSourceScheduler,
		CorrelationID:      "corr-1",
		IdempotencyKey:     "idem-1",
		PayloadJSON:        `{"eventId":"evt-sched-1","sequence":0}`,
		DispatchStatus:     domain.TopicEventDispatchPending,
		PublisherType:      domain.TopicEventSourceScheduler,
		PublisherProjectID: "p1",
		PublisherRunID:     "srun-p1",
	}); err != nil {
		t.Fatalf("CreateEvent duplicate: %v", err)
	}
	expectNoBridgeEvent(t, allSub)

	// 3. Claim -> delivery in p2 -> MarkEventPublished fans out to p1 (with publisher_*) and p2 (redacted).
	now := time.Now().UTC()
	claimed, err := store.ClaimEvent(ctx, created.ID, "claim-1", now, now.Add(time.Minute))
	if err != nil || !claimed {
		t.Fatalf("ClaimEvent = %v, %v", claimed, err)
	}
	claimedEvt := receiveBridgeEvent(t, allSub)
	if claimedEvt.ID == createdEvt.ID {
		t.Fatalf("claim reused StreamEvent.ID %q", claimedEvt.ID)
	}

	if err := store.UpsertEventDelivery(ctx, domain.EventDelivery{
		EventID:     created.ID,
		SchedulerID: "sched-p2",
		TriggerID:   "trig-1",
		RunID:       "srun-p2",
		Status:      domain.EventDeliveryStatusRunStarted,
	}); err != nil {
		t.Fatalf("UpsertEventDelivery: %v", err)
	}
	if err := store.MarkEventPublished(ctx, created.ID, "claim-1", time.Now().UTC()); err != nil {
		t.Fatalf("MarkEventPublished: %v", err)
	}
	pubFirst := receiveBridgeEvent(t, allSub)
	pubSecond := receiveBridgeEvent(t, allSub)
	p2Got := receiveBridgeEvent(t, p2Sub)
	if pubFirst.ProjectID != "p1" || pubSecond.ProjectID != "p2" || p2Got.ProjectID != "p2" {
		t.Fatalf("published projects = %q, %q, p2Sub=%q", pubFirst.ProjectID, pubSecond.ProjectID, p2Got.ProjectID)
	}
	if p2Got.ExecutionEventChanged.PublisherRunID != "" || p2Got.ExecutionEventChanged.PublisherProjectID != "" {
		t.Fatalf("p2 subscriber saw redacted publisher fields: %+v", p2Got.ExecutionEventChanged)
	}

	// 4. Dead-letter transition emits Error severity and is queryable via ListCorrelationEvents even with disabled broker.
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID:                   "evt-dl-1",
		Topic:                "runtime.job.failed",
		Source:               domain.TopicEventSourceScheduler,
		CorrelationID:        "corr-1",
		RuntimeParentEventID: created.ID,
		PayloadJSON:          `{"eventId":"evt-dl-1","sequence":0}`,
		DispatchStatus:       domain.TopicEventDispatchPending,
		PublisherType:        domain.TopicEventSourceScheduler,
		PublisherProjectID:   "p1",
		PublisherRunID:       "srun-p1",
	}); err != nil {
		t.Fatalf("CreateEvent dead-letter target: %v", err)
	}
	_ = receiveBridgeEvent(t, allSub) // pending
	if _, err := store.ClaimEvent(ctx, "evt-dl-1", "claim-dl", now, now.Add(time.Minute)); err != nil {
		t.Fatalf("ClaimEvent dl: %v", err)
	}
	_ = receiveBridgeEvent(t, allSub) // publishing_to_bus
	if err := store.ReleaseEventClaim(ctx, events.ReleaseEventClaimRequest{
		EventID:        "evt-dl-1",
		ClaimID:        "claim-dl",
		Status:         domain.TopicEventDispatchDeadLetter,
		DispatchReason: domain.EventDispatchReasonMaxHopDepthExceeded,
		LastError:      "secret internal error must not leak",
	}); err != nil {
		t.Fatalf("ReleaseEventClaim dl: %v", err)
	}
	dlEvt := receiveBridgeEvent(t, allSub)
	if dlEvt.Severity != eventstream.SeverityError || dlEvt.ExecutionEventChanged.EventID != "evt-dl-1" {
		t.Fatalf("dead-letter stream event = %+v", dlEvt)
	}

	// Verify ListCorrelationEvents serves real SQLite store when EventStream is disabled.
	disabledHandler := api.NewEventStreamHandler(eventstream.NewBroker(eventstream.Config{Enabled: false})).
		WithCorrelationEventStore(store)
	resp, err := disabledHandler.ListCorrelationEvents(ctx, connect.NewRequest(&agentcomposev2.ListCorrelationEventsRequest{
		CorrelationId: "corr-1",
	}))
	if err != nil {
		t.Fatalf("ListCorrelationEvents: %v", err)
	}
	if resp.Msg.GetTruncated() || len(resp.Msg.GetEvents()) != 2 {
		t.Fatalf("ListCorrelationEvents = %+v", resp.Msg)
	}
	if got := resp.Msg.GetEvents()[1]; got.GetEventId() != "evt-dl-1" ||
		got.GetParentEventId() != created.ID ||
		got.GetDispatchStatus() != agentcomposev2.ExecutionEventDispatchStatus_EXECUTION_EVENT_DISPATCH_STATUS_DEAD_LETTER ||
		got.GetDispatchReason() != agentcomposev2.ExecutionEventDispatchReason_EXECUTION_EVENT_DISPATCH_REASON_MAX_HOP_DEPTH_EXCEEDED {
		t.Fatalf("ListCorrelationEvents[1] = %+v", got)
	}
}

func TestTopicEventReplayDuringDisconnect(t *testing.T) {
	ctx := t.Context()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "state.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	store := configstore.FromDB(database.DB())
	bridge, sub := testEventStreamBridge(t)
	store.SetTopicEventObserver(bridge.TopicEventChanged, bridge.ActiveForTopicEvents)
	item, err := store.CreateEvent(ctx, domain.TopicEventRecord{Topic: "runtime.job", Source: domain.TopicEventSourceScheduler, PublisherProjectID: "project"})
	if err != nil {
		t.Fatal(err)
	}
	cursor := receiveBridgeEvent(t, sub).Cursor
	sub.Close()
	now := time.Now().UTC()
	if ok, err := store.ClaimEvent(ctx, item.ID, "claim", now, now.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := store.MarkEventNoSubscriber(ctx, item.ID, "claim", now); err != nil {
		t.Fatal(err)
	}
	filter, err := eventstream.NewFilter(nil, []string{eventstream.TypeExecutionEventChanged}, eventstream.SeverityInfo, false)
	if err != nil {
		t.Fatal(err)
	}
	resumed, result, err := bridge.broker.Subscribe(filter, cursor)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if result.SyncRequired || len(result.Replay) != 2 || result.Replay[1].ExecutionEventChanged.EventID != item.ID || result.Replay[1].Severity != eventstream.SeverityWarning {
		t.Fatalf("missing claim or settlement replay: %+v", result)
	}
}

func TestEventStreamBridgeActiveForTopicEvents(t *testing.T) {
	cfg := eventstream.DefaultConfig()
	cfg.Enabled = true
	cfg.Heartbeat = time.Hour
	broker := eventstream.NewBroker(cfg)
	t.Cleanup(broker.Close)
	bridge := &eventStreamBridge{
		broker:          broker,
		sandboxProjects: make(map[string]string),
		sandboxVMStatus: make(map[string]string),
	}

	if bridge.ActiveForTopicEvents() {
		t.Fatal("inactive broker reported ActiveForTopicEvents=true")
	}

	// A run.log-only subscriber activates the broker overall, but must NOT
	// activate topic-event observer queries.
	logFilter, err := eventstream.NewFilter(nil, []string{eventstream.TypeRunLog}, eventstream.SeverityInfo, false)
	if err != nil {
		t.Fatalf("NewFilter log: %v", err)
	}
	logSub, _, err := broker.Subscribe(logFilter, "")
	if err != nil {
		t.Fatalf("Subscribe log: %v", err)
	}
	defer logSub.Close()
	if !bridge.Active() {
		t.Fatal("expected bridge.Active()=true with run.log subscriber")
	}
	if bridge.ActiveForTopicEvents() {
		t.Fatal("run.log-only subscriber must not activate topic-event observer")
	}

	// Explicit execution.event.changed subscriber activates topic-event observer.
	execFilter, err := eventstream.NewFilter(nil, []string{eventstream.TypeExecutionEventChanged}, eventstream.SeverityInfo, false)
	if err != nil {
		t.Fatalf("NewFilter execution: %v", err)
	}
	execSub, _, err := broker.Subscribe(execFilter, "")
	if err != nil {
		t.Fatalf("Subscribe execution: %v", err)
	}
	if !bridge.ActiveForTopicEvents() {
		t.Fatal("execution.event.changed subscriber must activate topic-event observer")
	}
	execSub.Close()
	if !bridge.ActiveForTopicEvents() {
		t.Fatal("closing execution.event.changed subscriber must retain replay while a log subscriber remains")
	}

	// Unfiltered (empty type list) subscriber also activates topic-event observer.
	allFilter, err := eventstream.NewFilter(nil, nil, eventstream.SeverityInfo, false)
	if err != nil {
		t.Fatalf("NewFilter all: %v", err)
	}
	allSub, _, err := broker.Subscribe(allFilter, "")
	if err != nil {
		t.Fatalf("Subscribe all: %v", err)
	}
	if !bridge.ActiveForTopicEvents() {
		t.Fatal("unfiltered subscriber must activate topic-event observer")
	}
	allSub.Close()
	if !bridge.ActiveForTopicEvents() {
		t.Fatal("closing unfiltered subscriber must retain replay")
	}
}
