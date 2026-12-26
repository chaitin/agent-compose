package configstore

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func seedExecutionTraceProjectScheduler(t *testing.T, ctx context.Context, store *ConfigStore, projectID, agentID, schedulerID string) {
	t.Helper()
	if _, err := store.UpsertProject(ctx, domain.ProjectRecord{ID: projectID, Name: projectID}); err != nil {
		t.Fatalf("upsert project %s: %v", projectID, err)
	}
	if _, err := store.UpsertProjectAgent(ctx, domain.ProjectAgentRecord{
		ID: agentID, ProjectID: projectID, AgentName: "worker", Revision: 1, SpecJSON: `{}`,
	}); err != nil {
		t.Fatalf("upsert agent %s: %v", agentID, err)
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: schedulerID, ProjectID: projectID, SchedulerID: schedulerID, AgentName: "worker", Revision: 1, Enabled: true, SpecJSON: `{}`,
	}); err != nil {
		t.Fatalf("upsert scheduler %s: %v", schedulerID, err)
	}
}

func TestSchedulerRunTraceFieldsPersistenceAndImmutability(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatal(err)
	}
	seedExecutionTraceProjectScheduler(t, ctx, store, "proj-1", "agent-1", "sched-1")

	startedAt := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	created := domain.SchedulerRunSummary{
		ID:                    "srun-1",
		SchedulerID:           "sched-1",
		TriggerID:             "trig-1",
		TriggerKind:           domain.SchedulerTriggerKindEvent,
		TriggerSource:         "workflow.step",
		CorrelationID:         "corr-1",
		TriggerEventID:        "evt-1",
		TriggerPublisherRunID: "srun-parent",
		TriggerPublisherType:  domain.TopicEventSourceScheduler,
		Status:                domain.SchedulerRunStatusRunning,
		StartedAt:             startedAt,
		PayloadJSON:           `{}`,
	}
	if err := store.CreateSchedulerRun(ctx, created); err != nil {
		t.Fatalf("CreateSchedulerRun: %v", err)
	}
	if err := store.AddSchedulerEvent(ctx, domain.SchedulerEvent{
		ID: "sevt-1", SchedulerID: "sched-1", RunID: "srun-1", TriggerID: "trig-1",
		Type: "scheduler.sandbox.ready", Level: "info", LinkedSandboxID: "sb-1", CreatedAt: startedAt,
	}); err != nil {
		t.Fatalf("AddSchedulerEvent: %v", err)
	}

	// UpdateSchedulerRun with blank/mutated immutable fields must preserve the original creation facts.
	if err := store.UpdateSchedulerRun(ctx, domain.SchedulerRunSummary{
		ID:                    "srun-1",
		SchedulerID:           "sched-1",
		TriggerID:             "trig-1",
		TriggerKind:           domain.SchedulerTriggerKindEvent,
		TriggerSource:         "tampered.source",
		CorrelationID:         "tampered-corr",
		TriggerEventID:        "tampered-evt",
		TriggerPublisherRunID: "tampered-pub",
		TriggerPublisherType:  "webhook",
		Status:                domain.SchedulerRunStatusSucceeded,
		StartedAt:             startedAt,
		CompletedAt:           startedAt.Add(time.Second),
		DurationMs:            1000,
	}); err != nil {
		t.Fatalf("UpdateSchedulerRun: %v", err)
	}

	got, err := store.GetSchedulerRun(ctx, "sched-1", "srun-1")
	if err != nil {
		t.Fatalf("GetSchedulerRun: %v", err)
	}
	assertSchedulerRunTrace := func(label string, run domain.SchedulerRunSummary) {
		t.Helper()
		if run.TriggerSource != "workflow.step" || run.CorrelationID != "corr-1" ||
			run.TriggerEventID != "evt-1" || run.TriggerPublisherRunID != "srun-parent" ||
			run.TriggerPublisherType != domain.TopicEventSourceScheduler || run.Status != domain.SchedulerRunStatusSucceeded {
			t.Fatalf("%s = %+v", label, run)
		}
	}
	assertSchedulerRunTrace("GetSchedulerRun", got)

	latestBySandbox, err := store.BatchGetLatestSchedulerRunsBySandboxIDs(ctx, []string{"sched-1"}, []string{"sb-1"})
	if err != nil {
		t.Fatalf("BatchGetLatestSchedulerRunsBySandboxIDs: %v", err)
	}
	assertSchedulerRunTrace("BatchGetLatestSchedulerRunsBySandboxIDs", latestBySandbox["sb-1"])
}

func TestProjectRunCorrelationIDPersistenceImmutabilityAndReplay(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatal(err)
	}
	seedExecutionTraceProjectScheduler(t, ctx, store, "proj-1", "agent-1", "sched-1")

	created, err := store.CreateProjectRunWithEvents(ctx, domain.ProjectRunRecord{
		RunID:         "prun-1",
		ProjectID:     "proj-1",
		AgentName:     "worker",
		AgentID:       "agent-1",
		CorrelationID: "  corr-proj-1  ",
		Status:        domain.ProjectRunStatusRunning,
	}, nil)
	if err != nil {
		t.Fatalf("CreateProjectRunWithEvents: %v", err)
	}
	if created.CorrelationID != "corr-proj-1" {
		t.Fatalf("created.CorrelationID = %q, want corr-proj-1", created.CorrelationID)
	}

	// Idempotent replay with a different correlation_id must preserve the existing value.
	replayed, err := store.CreateProjectRunWithEvents(ctx, domain.ProjectRunRecord{
		RunID:         "prun-1",
		ProjectID:     "proj-1",
		AgentName:     "worker",
		AgentID:       "agent-1",
		CorrelationID: "corr-other",
		Status:        domain.ProjectRunStatusRunning,
	}, nil)
	if err != nil {
		t.Fatalf("replay CreateProjectRunWithEvents: %v", err)
	}
	if replayed.CorrelationID != "corr-proj-1" {
		t.Fatalf("replayed.CorrelationID = %q, want corr-proj-1", replayed.CorrelationID)
	}

	// UpdateProjectRun must keep correlation_id immutable.
	updated, err := store.UpdateProjectRun(ctx, domain.ProjectRunRecord{
		RunID:         "prun-1",
		ProjectID:     "proj-1",
		AgentName:     "worker",
		AgentID:       "agent-1",
		CorrelationID: "corr-tampered",
		Status:        domain.ProjectRunStatusSucceeded,
	})
	if err != nil {
		t.Fatalf("UpdateProjectRun: %v", err)
	}
	if updated.CorrelationID != "corr-proj-1" {
		t.Fatalf("updated.CorrelationID = %q, want corr-proj-1", updated.CorrelationID)
	}

	listed, err := store.ListProjectRunsByOptions(ctx, domain.ProjectRunListOptions{ProjectID: "proj-1"})
	if err != nil {
		t.Fatalf("ListProjectRunsByOptions: %v", err)
	}
	if len(listed.Runs) != 1 || listed.Runs[0].CorrelationID != "corr-proj-1" {
		t.Fatalf("listed.Runs = %+v", listed.Runs)
	}
}

func TestListCorrelationEventsAndSummaryProjection(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.ListCorrelationEvents(ctx, "   ", 10); err == nil {
		t.Fatal("expected error for blank correlation id")
	}

	// Empty result for unknown correlation_id.
	empty, truncated, err := store.ListCorrelationEvents(ctx, "unknown", 10)
	if err != nil || truncated || len(empty) != 0 {
		t.Fatalf("unknown correlation = (%v, %v, %v)", empty, truncated, err)
	}

	// Seed 3 events in one correlation group plus 1 event in another group.
	e1, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID: "evt-1", Topic: "webhook.github.push", Source: domain.TopicEventSourceWebhook,
		CorrelationID: "corr-a", PayloadJSON: `{"secret":"do-not-leak"}`,
		DispatchStatus: domain.TopicEventDispatchNoSubscriber,
		ParentEventID:  "untrusted-payload-parent",
		PublisherType:  domain.TopicEventSourceWebhook,
		LastError:      "raw internal error",
	})
	if err != nil {
		t.Fatalf("CreateEvent e1: %v", err)
	}
	e2, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID: "evt-2", Topic: "workflow.child", Source: domain.TopicEventSourceScheduler,
		CorrelationID: "corr-a", PayloadJSON: `{"step":2}`,
		DispatchStatus:       domain.TopicEventDispatchDeadLetter,
		DispatchReason:       domain.EventDispatchReasonMaxHopDepthExceeded,
		ParentEventID:        "evt-1",
		RuntimeParentEventID: "evt-1",
		HopDepth:             33,
		PublisherType:        domain.TopicEventSourceScheduler,
		PublisherProjectID:   "proj-1",
		PublisherRunID:       "srun-1",
	})
	if err != nil {
		t.Fatalf("CreateEvent e2: %v", err)
	}
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID: "evt-3", Topic: "workflow.legacy", Source: domain.TopicEventSourceScheduler,
		CorrelationID: "corr-a", PayloadJSON: `{}`,
		DispatchStatus: domain.TopicEventDispatchCanceled,
		PublisherType:  domain.TopicEventSourceScheduler,
	}); err != nil {
		t.Fatalf("CreateEvent e3: %v", err)
	}
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID: "evt-other", Topic: "workflow.other", Source: domain.TopicEventSourceScheduler,
		CorrelationID: "corr-b", PayloadJSON: `{}`,
		DispatchStatus: domain.TopicEventDispatchPending,
	}); err != nil {
		t.Fatalf("CreateEvent evt-other: %v", err)
	}

	// Truncation check with limit=2.
	page, truncated, err := store.ListCorrelationEvents(ctx, "corr-a", 2)
	if err != nil {
		t.Fatalf("ListCorrelationEvents(limit=2): %v", err)
	}
	if !truncated || len(page) != 2 {
		t.Fatalf("page len=%d truncated=%v, want 2, true", len(page), truncated)
	}
	if page[0].EventID != e1.ID || page[0].Sequence != e1.Sequence ||
		page[0].ParentEventID != "" || // ignores untrusted legacy parent_event_id
		page[0].DispatchReason != domain.EventDispatchReasonNoSubscriber {
		t.Fatalf("page[0] = %+v", page[0])
	}
	if page[1].EventID != e2.ID || page[1].Sequence != e2.Sequence ||
		page[1].ParentEventID != "evt-1" ||
		page[1].PublisherProjectID != "proj-1" || page[1].PublisherRunID != "srun-1" ||
		page[1].DispatchReason != domain.EventDispatchReasonMaxHopDepthExceeded {
		t.Fatalf("page[1] = %+v", page[1])
	}

	all, truncated, err := store.ListCorrelationEvents(ctx, "corr-a", 0)
	if err != nil || truncated || len(all) != 3 {
		t.Fatalf("ListCorrelationEvents(limit=0) = len %d, truncated=%v, err=%v", len(all), truncated, err)
	}
	if all[2].DispatchReason != domain.EventDispatchReasonCanceledByCaller {
		t.Fatalf("all[2].DispatchReason = %q, want canceled_by_caller", all[2].DispatchReason)
	}

	// EventSummary also surfaces publisher_project_id and effective dispatch_reason.
	summaries, total, err := store.ListEventSummaries(ctx, domain.TopicEventFilter{CorrelationID: "corr-a", SequenceAsc: true})
	if err != nil || total != 3 || len(summaries) != 3 {
		t.Fatalf("ListEventSummaries = (%d, %d, %v)", len(summaries), total, err)
	}
	if summaries[1].PublisherProjectID != "proj-1" || summaries[1].DispatchReason != domain.EventDispatchReasonMaxHopDepthExceeded {
		t.Fatalf("summaries[1] = %+v", summaries[1])
	}
}

func TestEventClaimRejectsConflictingSettlement(t *testing.T) {
	ctx := t.Context()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, status := range []string{domain.TopicEventDispatchNoSubscriber, domain.TopicEventDispatchPublishedToBus, domain.TopicEventDispatchDeadLetter} {
		t.Run(status, func(t *testing.T) {
			item, err := store.CreateEvent(ctx, domain.TopicEventRecord{Topic: "runtime.job", Source: domain.TopicEventSourceScheduler})
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := store.ClaimEvent(ctx, item.ID, "c", now, now.Add(time.Minute)); err != nil || !ok {
				t.Fatalf("claim: %v, %v", ok, err)
			}
			settle := map[string]func() error{
				domain.TopicEventDispatchPublishedToBus: func() error { return store.MarkEventPublished(ctx, item.ID, "c", now) },
				domain.TopicEventDispatchNoSubscriber:   func() error { return store.MarkEventNoSubscriber(ctx, item.ID, "c", now) },
				domain.TopicEventDispatchDeadLetter: func() error {
					return store.ReleaseEventClaim(ctx, events.ReleaseEventClaimRequest{EventID: item.ID, ClaimID: "c", Status: domain.TopicEventDispatchDeadLetter, DispatchReason: domain.EventDispatchReasonInvalidPayload})
				},
			}
			if err := settle[status](); err != nil {
				t.Fatal(err)
			}
			if err := settle[status](); err != nil {
				t.Fatalf("identical replay: %v", err)
			}
			for target, apply := range settle {
				if target != status {
					if err := apply(); !errors.Is(err, events.ErrEventClaimLost) {
						t.Errorf("%s -> %s: %v", status, target, err)
					}
				}
			}
			got, err := store.GetEvent(ctx, item.ID)
			if err != nil || got.DispatchStatus != status {
				t.Fatalf("stored status=%s, err=%v", got.DispatchStatus, err)
			}
		})
	}
}

func TestTopicEventObserverTransitionsAndRouting(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatal(err)
	}
	store.SetEventRetryPolicy(events.EventRetryPolicy{MaxAttempts: 2, Jitter: func() float64 { return 0 }})
	seedExecutionTraceProjectScheduler(t, ctx, store, "proj-pub", "agent-pub", "sched-pub")
	seedExecutionTraceProjectScheduler(t, ctx, store, "proj-a", "agent-a", "sched-a")
	seedExecutionTraceProjectScheduler(t, ctx, store, "proj-b", "agent-b", "sched-b")

	var (
		mu       sync.Mutex
		observed []TopicEventChange
		active   = true
	)
	store.SetTopicEventObserver(func(change TopicEventChange) {
		mu.Lock()
		observed = append(observed, change)
		mu.Unlock()
	}, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return active
	})
	takeObserved := func() []TopicEventChange {
		mu.Lock()
		defer mu.Unlock()
		out := append([]TopicEventChange(nil), observed...)
		observed = nil
		return out
	}

	// 1. Scheduler-published event notifies on CreateEvent; idempotent replay does not.
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID: "evt-sched", Topic: "workflow.run", Source: domain.TopicEventSourceScheduler,
		CorrelationID: "corr-obs", IdempotencyKey: "idem-1", PayloadJSON: `{}`,
		DispatchStatus: domain.TopicEventDispatchPending,
		PublisherType:  domain.TopicEventSourceScheduler, PublisherProjectID: "proj-pub", PublisherRunID: "srun-pub",
	}); err != nil {
		t.Fatalf("CreateEvent evt-sched: %v", err)
	}
	got := takeObserved()
	if len(got) != 1 || got[0].EventID != "evt-sched" || !slices.Equal(got[0].ProjectIDs, []string{"proj-pub"}) {
		t.Fatalf("after create = %+v", got)
	}
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID: "evt-sched-dup", Topic: "workflow.run", Source: domain.TopicEventSourceScheduler,
		CorrelationID: "corr-obs", IdempotencyKey: "idem-1", PayloadJSON: `{}`,
		DispatchStatus: domain.TopicEventDispatchPending,
		PublisherType:  domain.TopicEventSourceScheduler, PublisherProjectID: "proj-pub",
	}); err != nil {
		t.Fatalf("idempotent CreateEvent: %v", err)
	}
	if dup := takeObserved(); len(dup) != 0 {
		t.Fatalf("idempotent create unexpectedly notified: %+v", dup)
	}

	// 2. ClaimEvent hot path notifies; stale publishing_to_bus reclaim does NOT notify.
	now := time.Now().UTC()
	claimed, err := store.ClaimEvent(ctx, "evt-sched", "claim-1", now, now.Add(time.Second))
	if err != nil || !claimed {
		t.Fatalf("ClaimEvent 1 = %v, %v", claimed, err)
	}
	got = takeObserved()
	if len(got) != 1 || got[0].DispatchStatus != domain.TopicEventDispatchPublishing {
		t.Fatalf("after claim 1 = %+v", got)
	}

	// Reclaim expired publishing_to_bus -> same status, no notification.
	claimed, err = store.ClaimEvent(ctx, "evt-sched", "claim-2", now.Add(2*time.Second), now.Add(3*time.Second))
	if err != nil || !claimed {
		t.Fatalf("stale ClaimEvent = %v, %v", claimed, err)
	}
	if stale := takeObserved(); len(stale) != 0 {
		t.Fatalf("stale reclaim unexpectedly notified: %+v", stale)
	}

	// 3. Capacity retry preserves attempt budget, persists reason, and notifies.
	if err := store.ReleaseEventClaim(ctx, events.ReleaseEventClaimRequest{
		EventID: "evt-sched", ClaimID: "claim-2", Status: domain.TopicEventDispatchRetrying,
		DispatchReason: domain.EventDispatchReasonSchedulerBusy, LastError: "busy", Capacity: true,
	}); err != nil {
		t.Fatalf("ReleaseEventClaim capacity: %v", err)
	}
	got = takeObserved()
	if len(got) != 1 || got[0].DispatchStatus != domain.TopicEventDispatchRetrying {
		t.Fatalf("after capacity retry = %+v", got)
	}
	storedAfterCap, err := store.GetEvent(ctx, "evt-sched")
	if err != nil || storedAfterCap.DispatchReason != domain.EventDispatchReasonSchedulerBusy {
		t.Fatalf("persisted after capacity retry = %+v, err=%v", storedAfterCap, err)
	}

	// 4. Reclaim retrying -> publishing_to_bus notifies, then exhausting retry dead-letters with attempts_exhausted.
	claimed, err = store.ClaimEvent(ctx, "evt-sched", "claim-3", now.Add(10*time.Second), now.Add(20*time.Second))
	if err != nil || !claimed {
		t.Fatalf("ClaimEvent 3 = %v, %v", claimed, err)
	}
	_ = takeObserved()
	if err := store.ReleaseEventClaim(ctx, events.ReleaseEventClaimRequest{
		EventID: "evt-sched", ClaimID: "claim-3", Status: domain.TopicEventDispatchRetrying,
		DispatchReason: domain.EventDispatchReasonDeliveryError, LastError: "boom",
	}); err != nil {
		t.Fatalf("ReleaseEventClaim exhaust: %v", err)
	}
	got = takeObserved()
	if len(got) != 1 || got[0].DispatchStatus != domain.TopicEventDispatchDeadLetter {
		t.Fatalf("after exhaust dead-letter = %+v", got)
	}
	storedAfterDL, err := store.GetEvent(ctx, "evt-sched")
	if err != nil || storedAfterDL.DispatchReason != domain.EventDispatchReasonAttemptsExhausted {
		t.Fatalf("persisted after exhaust dead-letter = %+v, err=%v", storedAfterDL, err)
	}

	// 5. MarkEventPublished / MarkEventNoSubscriber idempotent replay emits once, lost claim errors.
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID: "evt-ack", Topic: "workflow.ack", Source: domain.TopicEventSourceScheduler,
		CorrelationID: "corr-ack", PayloadJSON: `{}`, DispatchStatus: domain.TopicEventDispatchPending,
		PublisherType: domain.TopicEventSourceScheduler, PublisherProjectID: "proj-pub",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimEvent(ctx, "evt-ack", "claim-ack", now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	_ = takeObserved()
	if err := store.MarkEventPublished(ctx, "evt-ack", "claim-ack", now); err != nil {
		t.Fatalf("MarkEventPublished 1: %v", err)
	}
	if got = takeObserved(); len(got) != 1 || got[0].DispatchStatus != domain.TopicEventDispatchPublishedToBus {
		t.Fatalf("after MarkEventPublished 1 = %+v", got)
	}
	if err := store.MarkEventPublished(ctx, "evt-ack", "claim-ack", now); err != nil {
		t.Fatalf("MarkEventPublished replay: %v", err)
	}
	if replay := takeObserved(); len(replay) != 0 {
		t.Fatalf("MarkEventPublished replay unexpectedly notified: %+v", replay)
	}
	if err := store.MarkEventPublished(ctx, "evt-ack", "wrong-claim", now); !errors.Is(err, events.ErrEventClaimLost) {
		t.Fatalf("MarkEventPublished wrong claim err = %v, want ErrEventClaimLost", err)
	}

	// 6. Unowned webhook suppresses emission until an actual associated run delivery exists;
	// matched delivery without scheduler_run_id does NOT route.
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID: "evt-wh", Topic: "webhook.test.ping", Source: domain.TopicEventSourceWebhook,
		CorrelationID: "corr-wh", PayloadJSON: `{}`, DispatchStatus: domain.TopicEventDispatchPending,
		PublisherType: domain.TopicEventSourceWebhook,
	}); err != nil {
		t.Fatal(err)
	}
	if wh := takeObserved(); len(wh) != 0 {
		t.Fatalf("unowned webhook create unexpectedly notified: %+v", wh)
	}
	// Pre-run matched delivery (scheduler_run_id == "") must not trigger routing.
	if err := store.UpsertEventDelivery(ctx, domain.EventDelivery{
		EventID: "evt-wh", SchedulerID: "sched-a", TriggerID: "t1", Status: domain.EventDeliveryStatusMatched,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimEvent(ctx, "evt-wh", "claim-wh", now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if wh := takeObserved(); len(wh) != 0 {
		t.Fatalf("unowned webhook with only matched delivery notified: %+v", wh)
	}
	// Once an actual run is linked in proj-a and proj-b, MarkEventPublished routes to both sorted.
	for _, delivery := range []domain.EventDelivery{
		{EventID: "evt-wh", SchedulerID: "sched-b", TriggerID: "t1", RunID: "srun-b", Status: domain.EventDeliveryStatusRunStarted},
		{EventID: "evt-wh", SchedulerID: "sched-a", TriggerID: "t1", RunID: "srun-a", Status: domain.EventDeliveryStatusRunStarted},
	} {
		if err := store.UpsertEventDelivery(ctx, delivery); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.MarkEventPublished(ctx, "evt-wh", "claim-wh", now); err != nil {
		t.Fatal(err)
	}
	got = takeObserved()
	if len(got) != 1 || !slices.Equal(got[0].ProjectIDs, []string{"proj-a", "proj-b"}) {
		t.Fatalf("webhook published routing = %+v, want [proj-a proj-b]", got)
	}

	// 7. CancelEventDispatch sets canceled_by_caller, keeps raw caller text only in last_error,
	// and notifies only transitioned events (not active in-flight claims).
	for _, ev := range []domain.TopicEventRecord{
		{ID: "evt-c-wait", Topic: "workflow.c1", Source: domain.TopicEventSourceScheduler, CorrelationID: "corr-c", PayloadJSON: `{}`, DispatchStatus: domain.TopicEventDispatchPending, PublisherProjectID: "proj-pub"},
		{ID: "evt-c-stale", Topic: "workflow.c2", Source: domain.TopicEventSourceScheduler, CorrelationID: "corr-c", PayloadJSON: `{}`, DispatchStatus: domain.TopicEventDispatchPublishing, ClaimID: "c-stale", ClaimUntil: now.Add(-time.Minute), PublisherProjectID: "proj-a"},
		{ID: "evt-c-live", Topic: "workflow.c3", Source: domain.TopicEventSourceScheduler, CorrelationID: "corr-c", PayloadJSON: `{}`, DispatchStatus: domain.TopicEventDispatchPublishing, ClaimID: "c-live", ClaimUntil: now.Add(time.Hour), PublisherProjectID: "proj-b"},
	} {
		if _, err := store.CreateEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	_ = takeObserved()
	cancelRes, err := store.CancelEventDispatch(ctx, []string{"evt-c-wait", "evt-c-stale", "evt-c-live"}, "operator stop detail")
	if err != nil {
		t.Fatalf("CancelEventDispatch: %v", err)
	}
	if cancelRes.Canceled != 2 || cancelRes.InFlight != 1 || cancelRes.Stale != 0 {
		t.Fatalf("CancelEventDispatch result = %+v", cancelRes)
	}
	got = takeObserved()
	if len(got) != 2 || got[0].EventID != "evt-c-wait" || got[1].EventID != "evt-c-stale" ||
		got[0].DispatchStatus != domain.TopicEventDispatchCanceled || got[1].DispatchStatus != domain.TopicEventDispatchCanceled {
		t.Fatalf("after CancelEventDispatch observed = %+v", got)
	}
	storedWait, err := store.GetEvent(ctx, "evt-c-wait")
	if err != nil {
		t.Fatal(err)
	}
	if storedWait.DispatchReason != domain.EventDispatchReasonCanceledByCaller || storedWait.LastError != "operator stop detail" {
		t.Fatalf("canceled event = %+v", storedWait)
	}

	// 8. Inactive observer skips notification.
	mu.Lock()
	active = false
	mu.Unlock()
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID: "evt-quiet", Topic: "workflow.quiet", Source: domain.TopicEventSourceScheduler,
		CorrelationID: "corr-q", PayloadJSON: `{}`, DispatchStatus: domain.TopicEventDispatchPending,
		PublisherProjectID: "proj-pub",
	}); err != nil {
		t.Fatal(err)
	}
	if quiet := takeObserved(); len(quiet) != 0 {
		t.Fatalf("inactive observer unexpectedly notified: %+v", quiet)
	}
}

func TestMarkEventDeliveryFailedByRunPreservesSucceeded(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertEventDelivery(ctx, domain.EventDelivery{
		EventID: "evt-1", SchedulerID: "sched-1", TriggerID: "t1", RunID: "run-1", Status: domain.EventDeliveryStatusRunStarted,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertEventDelivery(ctx, domain.EventDelivery{
		EventID: "evt-2", SchedulerID: "sched-1", TriggerID: "t2", RunID: "run-1", Status: domain.EventDeliveryStatusRunSucceeded,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkEventDeliveryFailedByRun(ctx, "sched-1", "run-1", "daemon interrupted"); err != nil {
		t.Fatalf("MarkEventDeliveryFailedByRun: %v", err)
	}
	d1, ok, err := store.GetEventDelivery(ctx, "evt-1", "sched-1", "t1")
	if err != nil || !ok || d1.Status != domain.EventDeliveryStatusRunFailed || d1.Error != "daemon interrupted" {
		t.Fatalf("d1 = %+v, ok=%v, err=%v", d1, ok, err)
	}
	d2, ok, err := store.GetEventDelivery(ctx, "evt-2", "sched-1", "t2")
	if err != nil || !ok || d2.Status != domain.EventDeliveryStatusRunSucceeded {
		t.Fatalf("d2 = %+v, want absorbing run_succeeded", d2)
	}
}

func TestTopicEventRetryCapacityAndDeadLetterSurfaceLostClaim(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatal(err)
	}
	store.SetEventRetryPolicy(events.EventRetryPolicy{MaxAttempts: 2, Jitter: func() float64 { return 0 }})

	var observed []TopicEventChange
	store.SetTopicEventObserver(func(change TopicEventChange) {
		observed = append(observed, change)
	}, nil)

	now := time.Now().UTC()
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID:                 "evt-lost-claim",
		Topic:              "workflow.retry",
		Source:             domain.TopicEventSourceScheduler,
		CorrelationID:      "corr-lost",
		PayloadJSON:        `{}`,
		DispatchStatus:     domain.TopicEventDispatchPending,
		PublisherType:      domain.TopicEventSourceScheduler,
		PublisherProjectID: "proj-1",
	}); err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}
	claimed, err := store.ClaimEvent(ctx, "evt-lost-claim", "claim-live", now, now.Add(time.Minute))
	if err != nil || !claimed {
		t.Fatalf("ClaimEvent = %v, %v", claimed, err)
	}
	observed = nil

	// Public ReleaseEventClaim with a stale claim ID returns ErrEventClaimLost for
	// retry and capacity transitions.
	for _, tc := range []struct {
		name string
		req  events.ReleaseEventClaimRequest
	}{
		{
			name: "retry lost claim",
			req: events.ReleaseEventClaimRequest{
				EventID:        "evt-lost-claim",
				ClaimID:        "claim-stale",
				Status:         domain.TopicEventDispatchRetrying,
				DispatchReason: domain.EventDispatchReasonDeliveryError,
				LastError:      "boom",
			},
		},
		{
			name: "capacity lost claim",
			req: events.ReleaseEventClaimRequest{
				EventID:        "evt-lost-claim",
				ClaimID:        "claim-stale",
				Status:         domain.TopicEventDispatchRetrying,
				DispatchReason: domain.EventDispatchReasonSchedulerBusy,
				LastError:      "busy",
				Capacity:       true,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := store.ReleaseEventClaim(ctx, tc.req)
			if !errors.Is(err, events.ErrEventClaimLost) {
				t.Fatalf("ReleaseEventClaim err = %v, want ErrEventClaimLost", err)
			}
		})
	}

	// Directly exercise the affected == 0 update path in releaseClaimForCapacity
	// and deadLetterClaimedEvent (e.g. concurrent reclaim or attempt_count shift
	// between claimedEventAttempts and the UPDATE).
	if err := store.releaseClaimForCapacity(ctx, events.ReleaseEventClaimRequest{
		EventID:        "evt-lost-claim",
		ClaimID:        "claim-stale",
		Status:         domain.TopicEventDispatchRetrying,
		DispatchReason: domain.EventDispatchReasonSchedulerBusy,
		LastError:      "busy",
		Capacity:       true,
	}, 1); !errors.Is(err, events.ErrEventClaimLost) {
		t.Fatalf("releaseClaimForCapacity affected=0 err = %v, want ErrEventClaimLost", err)
	}
	if err := store.releaseClaimForCapacity(ctx, events.ReleaseEventClaimRequest{
		EventID:        "evt-lost-claim",
		ClaimID:        "claim-live",
		Status:         domain.TopicEventDispatchRetrying,
		DispatchReason: domain.EventDispatchReasonSchedulerBusy,
		LastError:      "busy",
		Capacity:       true,
	}, 99); !errors.Is(err, events.ErrEventClaimLost) {
		t.Fatalf("releaseClaimForCapacity attempt mismatch err = %v, want ErrEventClaimLost", err)
	}
	if err := store.deadLetterClaimedEvent(ctx, "evt-lost-claim", "claim-stale", 1, "exhausted"); !errors.Is(err, events.ErrEventClaimLost) {
		t.Fatalf("deadLetterClaimedEvent affected=0 err = %v, want ErrEventClaimLost", err)
	}
	if err := store.deadLetterClaimedEvent(ctx, "evt-lost-claim", "claim-live", 99, "exhausted"); !errors.Is(err, events.ErrEventClaimLost) {
		t.Fatalf("deadLetterClaimedEvent attempt mismatch err = %v, want ErrEventClaimLost", err)
	}

	if len(observed) != 0 {
		t.Fatalf("lost claims unexpectedly emitted observer events: %+v", observed)
	}
	stored, err := store.GetEvent(ctx, "evt-lost-claim")
	if err != nil {
		t.Fatalf("GetEvent: %v", err)
	}
	if stored.DispatchStatus != domain.TopicEventDispatchPublishing || stored.ClaimID != "claim-live" || stored.AttemptCount != 1 {
		t.Fatalf("live claim row mutated by lost claim attempts: %+v", stored)
	}
}
