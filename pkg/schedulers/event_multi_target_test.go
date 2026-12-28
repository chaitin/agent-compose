package schedulers_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	"github.com/chaitin/agent-compose/pkg/storage/configstore"
	sqlitestore "github.com/chaitin/agent-compose/pkg/storage/sqlite"
)

func newBusySiblingStore(t *testing.T) *configstore.ConfigStore {
	t.Helper()
	db, err := sql.Open("sqlite", "file::memory:?_pragma=foreign_keys%281%29")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlitestore.Migrate(context.Background(), db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return configstore.FromDB(db)
}

func busySiblingTarget(schedulerID, triggerID string) schedulers.EventTarget {
	return schedulers.EventTarget{
		Scheduler: domain.Scheduler{Summary: domain.SchedulerSummary{ID: schedulerID}},
		Trigger:   domain.SchedulerTrigger{ID: triggerID},
	}
}

// A busy target must release the whole event before any sibling target is
// prepared. Preparing first would settle the event through the shared claim:
// the busy target's capacity release clears that claim, the sibling's ack then
// loses it, and the already prepared run is aborted with a stable run id that
// every redelivery treats as delivered.
func TestEventDispatcherBusySiblingRetriesWholeEvent(t *testing.T) {
	ctx := context.Background()
	store := newBusySiblingStore(t)
	eventID := "evt-busy-sibling"
	if _, err := store.CreateEvent(ctx, domain.TopicEventRecord{
		ID: eventID, Topic: "runtime.demo", Source: domain.TopicEventSourceScheduler,
		PayloadJSON: `{}`, DispatchStatus: domain.TopicEventDispatchPending,
	}); err != nil {
		t.Fatalf("create event: %v", err)
	}
	claimEvent := func(claimID string, now time.Time) {
		t.Helper()
		claimed, err := store.ClaimEvent(ctx, eventID, claimID, now, now.Add(30*time.Second))
		if err != nil || !claimed {
			t.Fatalf("claim %s: claimed=%v err=%v", claimID, claimed, err)
		}
	}
	claimEvent("claim-1", time.Now().UTC())

	var (
		mu        sync.Mutex
		executed  []string
		prepares  int
		acks      int
		busy      = true
		executedC = make(chan string, 4)
	)
	event := func(claimID string) domain.SchedulerTopicEvent {
		return domain.SchedulerTopicEvent{
			EventID: eventID, Topic: "runtime.demo", Source: domain.TopicEventSourceScheduler,
			CreatedAt: time.Now().UTC(), Payload: map[string]any{},
			Ack: func(ctx context.Context) error {
				mu.Lock()
				acks++
				mu.Unlock()
				return store.MarkEventPublished(ctx, eventID, claimID, time.Now().UTC())
			},
			RetryCapacity: func(ctx context.Context, dispatchReason, reason string) error {
				return store.ReleaseEventClaim(ctx, events.ReleaseEventClaimRequest{
					EventID: eventID, ClaimID: claimID,
					Status: domain.TopicEventDispatchRetrying, DispatchReason: dispatchReason, Capacity: true, LastError: reason,
				})
			},
			Retry:      func(context.Context, string, string) error { return nil },
			DeadLetter: func(context.Context, string, string) error { return nil },
		}
	}
	dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx: ctx, Store: store,
		Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
			return []schedulers.EventTarget{
				busySiblingTarget("scheduler-1", "trigger-1"),
				busySiblingTarget("scheduler-2", "trigger-2"),
			}
		},
		EnterRun: func(scheduler domain.Scheduler) bool {
			mu.Lock()
			defer mu.Unlock()
			return scheduler.Summary.ID != "scheduler-2" || !busy
		},
		LeaveRun: func(string) {},
		Prepare: func(ctx context.Context, req schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
			mu.Lock()
			prepares++
			mu.Unlock()
			run := domain.SchedulerRunSummary{
				ID:          "run-" + req.Scheduler.Summary.ID,
				SchedulerID: req.Scheduler.Summary.ID,
				TriggerID:   req.Trigger.ID,
				Status:      domain.SchedulerRunStatusRunning,
			}
			if err := store.UpsertEventDelivery(ctx, domain.EventDelivery{
				EventID: eventID, SchedulerID: run.SchedulerID, TriggerID: run.TriggerID,
				RunID: run.ID, Status: domain.EventDeliveryStatusRunStarted,
			}); err != nil {
				return schedulers.PreparedRun{}, err
			}
			return schedulers.PreparedRun{Scheduler: req.Scheduler, Trigger: req.Trigger, Run: run}, nil
		},
		Execute: func(ctx context.Context, prepared schedulers.PreparedRun) (domain.SchedulerRunSummary, error) {
			run := prepared.Run
			run.Status = domain.SchedulerRunStatusSucceeded
			mu.Lock()
			executed = append(executed, run.SchedulerID)
			mu.Unlock()
			if err := store.UpsertEventDelivery(ctx, domain.EventDelivery{
				EventID: eventID, SchedulerID: run.SchedulerID, TriggerID: run.TriggerID,
				RunID: run.ID, Status: domain.EventDeliveryStatusRunSucceeded,
			}); err != nil {
				return domain.SchedulerRunSummary{}, err
			}
			executedC <- run.SchedulerID
			return run, nil
		},
		Abort: func(ctx context.Context, prepared schedulers.PreparedRun, reason string) {
			run := prepared.Run
			_ = store.UpsertEventDelivery(ctx, domain.EventDelivery{
				EventID: eventID, SchedulerID: run.SchedulerID, TriggerID: run.TriggerID,
				RunID: run.ID, Status: domain.EventDeliveryStatusRunFailed, Error: reason,
			})
		},
	})

	dispatcher.Dispatch(event("claim-1"))

	stored, err := store.GetEvent(ctx, eventID)
	if err != nil {
		t.Fatalf("load event after busy dispatch: %v", err)
	}
	if stored.DispatchStatus != domain.TopicEventDispatchRetrying {
		t.Fatalf("dispatch status = %q, want the busy event retried", stored.DispatchStatus)
	}
	if stored.NextAttemptAt.IsZero() {
		t.Fatal("next_attempt_at is zero, want a retry")
	}
	if stored.AttemptCount != 0 {
		t.Fatalf("attempt_count = %d, want the busy release to refund the claim", stored.AttemptCount)
	}
	if stored.LastError != "scheduler is already running" {
		t.Fatalf("last_error = %q, want the busy reason", stored.LastError)
	}
	mu.Lock()
	if prepares != 0 || acks != 0 || len(executed) != 0 {
		t.Fatalf("busy dispatch prepared=%d acked=%d executed=%v, want no target attempted", prepares, acks, executed)
	}
	mu.Unlock()
	for _, target := range [][2]string{{"scheduler-1", "trigger-1"}, {"scheduler-2", "trigger-2"}} {
		delivery, found, err := store.GetEventDelivery(ctx, eventID, target[0], target[1])
		if err != nil || !found {
			t.Fatalf("delivery %v: found=%v err=%v", target, found, err)
		}
		if delivery.RunID != "" {
			t.Fatalf("delivery %v = %+v, want no run before the retry", target, delivery)
		}
	}

	mu.Lock()
	busy = false
	mu.Unlock()
	claimEvent("claim-2", time.Now().UTC().Add(time.Hour))
	dispatcher.Dispatch(event("claim-2"))

	for index := 0; index < 2; index++ {
		select {
		case <-executedC:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the redelivered targets")
		}
	}
	mu.Lock()
	got := append([]string(nil), executed...)
	ackCount := acks
	mu.Unlock()
	if ackCount != 1 {
		t.Fatalf("acks = %d, want exactly one settlement for the redelivery", ackCount)
	}
	if len(got) != 2 {
		t.Fatalf("executed = %v, want both targets exactly once", got)
	}
	if stored, err := store.GetEvent(ctx, eventID); err != nil || stored.DispatchStatus != domain.TopicEventDispatchPublishedToBus {
		t.Fatalf("event after redelivery = %+v/%v, want published", stored, err)
	}
	for _, target := range [][2]string{{"scheduler-1", "trigger-1"}, {"scheduler-2", "trigger-2"}} {
		delivery, found, err := store.GetEventDelivery(ctx, eventID, target[0], target[1])
		if err != nil || !found {
			t.Fatalf("delivery %v: found=%v err=%v", target, found, err)
		}
		if delivery.RunID == "" || delivery.Status != domain.EventDeliveryStatusRunSucceeded {
			t.Fatalf("delivery %v = %+v, want the executed run", target, delivery)
		}
	}
}

// Two event triggers of the same scheduler match one bus event. Under the
// default skip policy the scheduler cannot admit both runs, so the delivery
// starts one run instead of losing the event to a sibling admission conflict.
// The parallel policy still delivers every matching trigger.
func TestEventDispatcherDedupesTriggersPerScheduler(t *testing.T) {
	for _, test := range []struct {
		name     string
		policy   string
		wantRuns int
	}{
		{name: "skip policy runs one trigger", policy: domain.SchedulerConcurrencyPolicySkip, wantRuns: 1},
		{name: "parallel policy runs every trigger", policy: domain.SchedulerConcurrencyPolicyParallel, wantRuns: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			scheduler := domain.Scheduler{
				Summary: domain.SchedulerSummary{ID: "scheduler-1", Enabled: true, ConcurrencyPolicy: test.policy},
			}
			triggers := []domain.SchedulerTrigger{
				{ID: "trigger-1", Kind: domain.SchedulerTriggerKindEvent, Topic: "runtime.demo", Enabled: true},
				{ID: "trigger-2", Kind: domain.SchedulerTriggerKindEvent, Topic: "runtime.demo", Enabled: true},
			}

			executed := make(chan string, 2)
			var mu sync.Mutex
			var acked bool
			dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
				RootCtx: ctx,
				Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
					return []schedulers.EventTarget{
						{Scheduler: scheduler, Trigger: triggers[0]},
						{Scheduler: scheduler, Trigger: triggers[1]},
					}
				},
				EnterRun: func(domain.Scheduler) bool { return true },
				LeaveRun: func(string) {},
				Prepare: func(_ context.Context, req schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
					return schedulers.PreparedRun{
						Scheduler: req.Scheduler,
						Trigger:   req.Trigger,
						Run: domain.SchedulerRunSummary{
							ID: "run-" + req.Trigger.ID, SchedulerID: req.Scheduler.Summary.ID, TriggerID: req.Trigger.ID,
						},
					}, nil
				},
				Execute: func(_ context.Context, prepared schedulers.PreparedRun) (domain.SchedulerRunSummary, error) {
					executed <- prepared.Run.TriggerID
					return prepared.Run, nil
				},
			})
			dispatcher.Dispatch(domain.SchedulerTopicEvent{
				EventID: "evt-multi", Topic: "runtime.demo", Source: domain.TopicEventSourceScheduler,
				CreatedAt: time.Now().UTC(), Payload: map[string]any{},
				Ack: func(context.Context) error {
					mu.Lock()
					acked = true
					mu.Unlock()
					return nil
				},
			})

			got := make([]string, 0, 2)
			for index := 0; index < test.wantRuns; index++ {
				select {
				case triggerID := <-executed:
					got = append(got, triggerID)
				case <-time.After(5 * time.Second):
					t.Fatalf("executed = %v, want %d runs", got, test.wantRuns)
				}
			}
			select {
			case triggerID := <-executed:
				t.Fatalf("unexpected extra run for %q", triggerID)
			case <-time.After(200 * time.Millisecond):
			}
			mu.Lock()
			defer mu.Unlock()
			if !acked {
				t.Fatal("event was not acknowledged")
			}
			if test.wantRuns == 1 && got[0] != "trigger-1" {
				t.Fatalf("executed = %v, want the first trigger", got)
			}
		})
	}
}

// A repeated target without a scheduler id cannot be grouped, so both copies
// stay in the delivery instead of one being dropped as a duplicate.
func TestDedupeEventTargetsKeepsTargetsWithoutSchedulerID(t *testing.T) {
	target := schedulers.EventTarget{
		Scheduler: domain.Scheduler{},
		Trigger:   domain.SchedulerTrigger{ID: "trigger-1"},
	}
	got := schedulers.DedupeEventTargets(
		domain.SchedulerTopicEvent{Source: domain.TopicEventSourceWebhook},
		[]schedulers.EventTarget{target, target},
	)
	if len(got) != 2 {
		t.Fatalf("targets = %#v, want both targets without a scheduler id", got)
	}
}

// A target prepared after admission fails must release every admission it did
// not use; otherwise those schedulers stay busy after the event is retried.
func TestEventDispatcherPrepareFailureReleasesAllAdmissions(t *testing.T) {
	ctx := context.Background()
	targets := []schedulers.EventTarget{
		busySiblingTarget("scheduler-1", "trigger-1"),
		busySiblingTarget("scheduler-2", "trigger-2"),
		busySiblingTarget("scheduler-3", "trigger-3"),
	}
	var (
		mu          sync.Mutex
		left        []string
		aborted     []string
		retryReason string
	)
	dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx: ctx,
		Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
			return targets
		},
		EnterRun: func(domain.Scheduler) bool { return true },
		LeaveRun: func(schedulerID string) {
			mu.Lock()
			left = append(left, schedulerID)
			mu.Unlock()
		},
		Prepare: func(context.Context, schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
			return schedulers.PreparedRun{}, schedulers.ErrRunBusyForRetry
		},
		Abort: func(_ context.Context, prepared schedulers.PreparedRun, _ string) {
			mu.Lock()
			aborted = append(aborted, prepared.Scheduler.Summary.ID)
			mu.Unlock()
		},
		Execute: func(context.Context, schedulers.PreparedRun) (domain.SchedulerRunSummary, error) {
			t.Error("executed past a failed preparation")
			return domain.SchedulerRunSummary{}, nil
		},
	})
	dispatcher.Dispatch(domain.SchedulerTopicEvent{
		EventID: "evt-prepare-failure", Topic: "runtime.demo", Source: domain.TopicEventSourceScheduler,
		CreatedAt: time.Now().UTC(), Payload: map[string]any{},
		Ack: func(context.Context) error {
			t.Error("acknowledged an event whose preparation failed")
			return nil
		},
		Retry: func(context.Context, string, string) error {
			t.Error("spent the delivery budget on a capacity failure")
			return nil
		},
		RetryCapacity: func(_ context.Context, _, reason string) error {
			retryReason = reason
			return nil
		},
	})

	mu.Lock()
	defer mu.Unlock()
	if retryReason != "scheduler is already running" {
		t.Fatalf("retry reason = %q, want a capacity release", retryReason)
	}
	if len(aborted) != 0 {
		t.Fatalf("aborted = %v, want no prepared run", aborted)
	}
	if len(left) != 2 || left[0] != "scheduler-2" || left[1] != "scheduler-3" {
		t.Fatalf("released admissions = %v, want the two unused schedulers", left)
	}
}

func TestEventDispatcherLogsExecuteFailure(t *testing.T) {
	ctx := context.Background()
	previous := slog.Default()
	var output lockedBuffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&output, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	scheduler := domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1", Enabled: true}}
	trigger := domain.SchedulerTrigger{ID: "trigger-1", Kind: domain.SchedulerTriggerKindEvent, Topic: "runtime.demo", Enabled: true}
	dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx: ctx,
		Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
			return []schedulers.EventTarget{{Scheduler: scheduler, Trigger: trigger}}
		},
		EnterRun: func(domain.Scheduler) bool { return true },
		LeaveRun: func(string) {},
		Prepare: func(context.Context, schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
			return schedulers.PreparedRun{
				Scheduler: scheduler,
				Trigger:   &trigger,
				Run:       domain.SchedulerRunSummary{ID: "run-1", SchedulerID: scheduler.Summary.ID, TriggerID: trigger.ID},
			}, nil
		},
		Execute: func(context.Context, schedulers.PreparedRun) (domain.SchedulerRunSummary, error) {
			return domain.SchedulerRunSummary{}, errors.New("engine exploded")
		},
	})
	dispatcher.Dispatch(domain.SchedulerTopicEvent{
		EventID: "evt-execute-failure", Topic: "runtime.demo", Source: domain.TopicEventSourceScheduler,
		CreatedAt: time.Now().UTC(), Payload: map[string]any{},
		Ack: func(context.Context) error { return nil },
	})

	deadline := time.Now().Add(5 * time.Second)
	for {
		logText := output.String()
		if strings.Contains(logText, "scheduler event run failed") && strings.Contains(logText, "engine exploded") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log = %q, want the execute failure", logText)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func seedSchedulerRunParent(t *testing.T, store *configstore.ConfigStore, schedulerID string) {
	t.Helper()
	ctx := context.Background()
	projectID := "project-" + schedulerID
	if _, err := store.UpsertProject(ctx, domain.ProjectRecord{ID: projectID, Name: projectID}); err != nil {
		t.Fatalf("upsert project for %s: %v", schedulerID, err)
	}
	agentName := "agent-" + schedulerID
	if _, err := store.UpsertProjectAgent(ctx, domain.ProjectAgentRecord{ProjectID: projectID, AgentName: agentName, SpecJSON: "{}"}); err != nil {
		t.Fatalf("upsert agent for %s: %v", schedulerID, err)
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: schedulerID, ProjectID: projectID, SchedulerID: schedulerID, AgentName: agentName, Enabled: true, SpecJSON: "{}",
	}); err != nil {
		t.Fatalf("upsert scheduler %s: %v", schedulerID, err)
	}
}

// flakyCreateStore fails the first scheduler run insert for one scheduler, the
// way a transient storage error can fail the second target of an event batch.
type flakyCreateStore struct {
	*configstore.ConfigStore
	mu              sync.Mutex
	failSchedulerID string
	failed          bool
}

func (s *flakyCreateStore) CreateSchedulerRun(ctx context.Context, run domain.SchedulerRunSummary) error {
	s.mu.Lock()
	fail := !s.failed && run.SchedulerID == s.failSchedulerID
	if fail {
		s.failed = true
	}
	s.mu.Unlock()
	if fail {
		return errors.New("temporary storage error")
	}
	return s.ConfigStore.CreateSchedulerRun(ctx, run)
}

// A target prepared before a sibling's transient Prepare failure must be rolled
// back, not merely aborted: abort keeps the stable run id, so the next delivery
// treats the target as already run. Rollback removes the run and its delivery
// projection, and both targets execute exactly once on the retry.
func TestEventDispatcherRollsBackPreparedTargetsWhenSiblingPrepareFails(t *testing.T) {
	ctx := context.Background()
	store := newBusySiblingStore(t)
	flaky := &flakyCreateStore{ConfigStore: store, failSchedulerID: "scheduler-2"}
	for _, schedulerID := range []string{"scheduler-1", "scheduler-2"} {
		seedSchedulerRunParent(t, store, schedulerID)
	}
	eventID := "evt-partial-prepare"
	engine := &rollbackEngine{}
	observer := &schedulerObserverFake{}
	executor := schedulers.NewRunExecutor(schedulers.RunExecutorDependencies{
		Store:    flaky,
		Observer: observer,
		Engine:   engine,
		HostFactory: func(domain.Scheduler, schedulers.RuntimeExecutionContext, schedulers.TriggerEventMetadata) schedulers.RunHost {
			return nil
		},
		ArtifactsDir: func(schedulerID, runID string) string {
			return filepath.Join(t.TempDir(), schedulerID, runID)
		},
		WriteArtifact:     func(string, string, string) error { return nil },
		EnterRun:          func(domain.Scheduler) bool { return true },
		LeaveRun:          func(string) {},
		AddSchedulerEvent: func(context.Context, schedulers.SchedulerEventInput) error { return nil },
		UpdateTriggerEventDelivery: func(ctx context.Context, run domain.SchedulerRunSummary) {
			if run.TriggerEventID == "" {
				return
			}
			status := domain.EventDeliveryStatusRunStarted
			switch run.Status {
			case domain.SchedulerRunStatusSucceeded:
				status = domain.EventDeliveryStatusRunSucceeded
			case domain.SchedulerRunStatusFailed, domain.SchedulerRunStatusCanceled:
				status = domain.EventDeliveryStatusRunFailed
			case domain.SchedulerRunStatusSkipped:
				status = domain.EventDeliveryStatusSkipped
			}
			_ = store.UpsertEventDelivery(ctx, domain.EventDelivery{
				EventID: run.TriggerEventID, SchedulerID: run.SchedulerID, TriggerID: run.TriggerID,
				RunID: run.ID, Status: status, Error: run.Error,
			})
		},
		Notify: func(string) {},
	})
	var (
		acks    int
		retries int
	)
	dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx: ctx,
		Store:   flaky,
		Targets: func(domain.SchedulerTopicEvent) []schedulers.EventTarget {
			return []schedulers.EventTarget{
				busySiblingTarget("scheduler-1", "trigger-1"),
				busySiblingTarget("scheduler-2", "trigger-2"),
			}
		},
		EnterRun: func(domain.Scheduler) bool { return true },
		LeaveRun: func(string) {},
		Prepare:  executor.Prepare,
		Execute:  executor.Execute,
		Abort:    executor.Abort,
		Rollback: executor.Rollback,
	})
	event := func() domain.SchedulerTopicEvent {
		return domain.SchedulerTopicEvent{
			EventID: eventID, Topic: "runtime.demo", Source: domain.TopicEventSourceScheduler,
			CreatedAt: time.Now().UTC(), Payload: map[string]any{},
			Ack: func(context.Context) error {
				acks++
				return nil
			},
			Retry: func(context.Context, string, string) error {
				retries++
				return nil
			},
		}
	}

	dispatcher.Dispatch(event())

	if len(observer.statuses) != 0 {
		t.Fatalf("rolled-back batch emitted run statuses: %v", observer.statuses)
	}
	if acks != 0 {
		t.Fatalf("acks = %d, want no settlement for a failed batch", acks)
	}
	if retries != 1 {
		t.Fatalf("retries = %d, want one whole-event retry", retries)
	}
	if calls := engine.callCount(); calls != 0 {
		t.Fatalf("engine calls = %d, want no execution before settlement", calls)
	}
	runs, err := store.ListSchedulerRuns(ctx, "scheduler-1", 10)
	if err != nil {
		t.Fatalf("list scheduler-1 runs: %v", err)
	}
	if len(runs) != 0 {
		t.Fatalf("scheduler-1 runs = %+v, want the prepared run rolled back", runs)
	}
	if _, found, err := store.GetEventDelivery(ctx, eventID, "scheduler-1", "trigger-1"); err != nil || found {
		t.Fatalf("scheduler-1 delivery found=%v err=%v, want the rolled-back projection removed", found, err)
	}
	busyDelivery, found, err := store.GetEventDelivery(ctx, eventID, "scheduler-2", "trigger-2")
	if err != nil || !found || busyDelivery.RunID != "" {
		t.Fatalf("scheduler-2 delivery = %+v/%v/%v, want only a matched projection", busyDelivery, found, err)
	}

	dispatcher.Dispatch(event())

	deadline := time.Now().Add(5 * time.Second)
	finished := func() bool {
		return engine.callCount() == 2 && schedulerRunsSucceeded(ctx, store, "scheduler-1") && schedulerRunsSucceeded(ctx, store, "scheduler-2")
	}
	for !finished() {
		if time.Now().After(deadline) {
			t.Fatalf("engine calls = %d, scheduler-1 runs = %+v, scheduler-2 runs = %+v", engine.callCount(), mustListRuns(ctx, t, store, "scheduler-1"), mustListRuns(ctx, t, store, "scheduler-2"))
		}
		time.Sleep(5 * time.Millisecond)
	}
	observer.mu.Lock()
	starts := 0
	for _, status := range observer.statuses {
		if status == domain.SchedulerRunStatusRunning {
			starts++
		}
	}
	observer.mu.Unlock()
	if starts != 2 {
		t.Fatalf("start notifications = %d, want one per settled target", starts)
	}
	if acks != 1 {
		t.Fatalf("acks = %d, want one settlement after the retry", acks)
	}
	if retries != 1 {
		t.Fatalf("retries = %d, want the retry to execute instead of retrying again", retries)
	}
	for _, target := range [][2]string{{"scheduler-1", "trigger-1"}, {"scheduler-2", "trigger-2"}} {
		delivery, found, err := store.GetEventDelivery(ctx, eventID, target[0], target[1])
		if err != nil || !found {
			t.Fatalf("delivery %v: found=%v err=%v", target, found, err)
		}
		if delivery.RunID == "" || delivery.Status != domain.EventDeliveryStatusRunSucceeded {
			t.Fatalf("delivery %v = %+v, want the executed run", target, delivery)
		}
	}
}

type rollbackEngine struct {
	mu    sync.Mutex
	calls int
}

func (e *rollbackEngine) Validate(context.Context, string, string) (schedulers.SchedulerValidationResult, error) {
	return schedulers.SchedulerValidationResult{}, nil
}

func (e *rollbackEngine) Execute(context.Context, schedulers.SchedulerExecutionRequest, schedulers.SchedulerHost) (schedulers.SchedulerExecutionResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	return schedulers.SchedulerExecutionResult{}, nil
}

func (e *rollbackEngine) callCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

func schedulerRunsSucceeded(ctx context.Context, store *configstore.ConfigStore, schedulerID string) bool {
	runs, err := store.ListSchedulerRuns(ctx, schedulerID, 10)
	if err != nil || len(runs) != 1 {
		return false
	}
	return runs[0].Status == domain.SchedulerRunStatusSucceeded
}

func mustListRuns(ctx context.Context, t *testing.T, store *configstore.ConfigStore, schedulerID string) []domain.SchedulerRunSummary {
	t.Helper()
	runs, err := store.ListSchedulerRuns(ctx, schedulerID, 10)
	if err != nil {
		return []domain.SchedulerRunSummary{{Error: err.Error()}}
	}
	return runs
}

// A dispatcher without rollback support keeps the previous behavior: prepared
// siblings are aborted before the event is retried.
func TestEventDispatcherPrepareFailureFallsBackToAbort(t *testing.T) {
	ctx := context.Background()
	targets := []schedulers.EventTarget{
		busySiblingTarget("scheduler-1", "trigger-1"),
		busySiblingTarget("scheduler-2", "trigger-2"),
	}
	var (
		aborted     []string
		retryReason string
	)
	dispatcher := schedulers.NewEventDispatcher(schedulers.EventDispatcherDependencies{
		RootCtx:  ctx,
		Targets:  func(domain.SchedulerTopicEvent) []schedulers.EventTarget { return targets },
		EnterRun: func(domain.Scheduler) bool { return true },
		LeaveRun: func(string) {},
		Prepare: func(_ context.Context, req schedulers.RunTriggerRequest) (schedulers.PreparedRun, error) {
			if req.Scheduler.Summary.ID == "scheduler-2" {
				return schedulers.PreparedRun{}, errors.New("prepare failed")
			}
			return schedulers.PreparedRun{
				Scheduler: req.Scheduler,
				Trigger:   req.Trigger,
				Run:       domain.SchedulerRunSummary{ID: "run-1", SchedulerID: req.Scheduler.Summary.ID, TriggerID: req.Trigger.ID},
			}, nil
		},
		Abort: func(_ context.Context, prepared schedulers.PreparedRun, reason string) {
			aborted = append(aborted, prepared.Scheduler.Summary.ID+":"+reason)
		},
	})
	dispatcher.Dispatch(domain.SchedulerTopicEvent{
		EventID: "evt-fallback", Topic: "runtime.demo", Source: domain.TopicEventSourceScheduler,
		CreatedAt: time.Now().UTC(), Payload: map[string]any{},
		Retry: func(_ context.Context, _, reason string) error {
			retryReason = reason
			return nil
		},
	})
	if len(aborted) != 1 || aborted[0] != "scheduler-1:event batch rolled back before settlement" {
		t.Fatalf("aborted = %v, want the prepared sibling aborted", aborted)
	}
	if retryReason != "prepare failed" {
		t.Fatalf("retry reason = %q, want the prepare failure", retryReason)
	}
}
