package configstore

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/internal/projects"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	storagesqlite "github.com/chaitin/agent-compose/pkg/storage/sqlite"
)

func newSchedulerRunIdempotencyFixture(t *testing.T) (context.Context, *ConfigStore, string) {
	t.Helper()
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	scheduler, err := upsertNativeTestScheduler(ctx, store, domain.Scheduler{
		Summary: domain.SchedulerSummary{ID: "scheduler-1", ProjectID: "project-1", AgentName: "worker", Enabled: true},
	})
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	return ctx, store, scheduler.Summary.ID
}

// A redelivered event recomputes the same run id; the insert must keep the
// stored run and report the conflict instead of failing or overwriting it.
func TestCreateSchedulerRunIsIdempotent(t *testing.T) {
	ctx, store, schedulerID := newSchedulerRunIdempotencyFixture(t)
	startedAt := time.Now().UTC().Round(0)
	run := domain.SchedulerRunSummary{
		ID: "run-stable", SchedulerID: schedulerID, TriggerID: "trigger-1", ClientRequestID: "request-key",
		TriggerKind: domain.SchedulerTriggerKindEvent, Status: domain.SchedulerRunStatusRunning,
		StartedAt: startedAt, PayloadJSON: `{"payload":{"eventId":"evt-1"}}`, SourceScriptHash: "hash-1",
	}
	if err := store.CreateSchedulerRun(ctx, run); err != nil {
		t.Fatalf("first insert: %v", err)
	}

	duplicate := run
	duplicate.Status = domain.SchedulerRunStatusSkipped
	duplicate.PayloadJSON = `{"payload":{"eventId":"evt-1"},"attempt":2}`
	duplicate.SourceScriptHash = "hash-2"
	duplicate.ClientRequestID = "different-key"
	if err := store.CreateSchedulerRun(ctx, duplicate); !errors.Is(err, schedulers.ErrSchedulerRunExists) {
		t.Fatalf("duplicate insert error = %v, want ErrSchedulerRunExists", err)
	}

	stored, err := store.GetSchedulerRun(ctx, schedulerID, run.ID)
	if err != nil {
		t.Fatalf("get stored run: %v", err)
	}
	if stored.Status != domain.SchedulerRunStatusRunning || stored.PayloadJSON != run.PayloadJSON || stored.SourceScriptHash != "hash-1" || stored.ClientRequestID != run.ClientRequestID {
		t.Fatalf("stored run = %+v, want the first dispatch's run", stored)
	}
}

func TestIntegrationClientRequestIDChecksOnlyStoredKeys(t *testing.T) {
	ctx, store, schedulerID := newSchedulerRunIdempotencyFixture(t)
	run := domain.SchedulerRunSummary{ID: "first", SchedulerID: schedulerID, TriggerID: "one", ClientRequestID: "unique", StartedAt: time.Now().UTC()}
	if err := store.CreateSchedulerRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	run.ID, run.TriggerID = "second", "two"
	if err := store.CreateSchedulerRun(ctx, run); !errors.Is(err, domain.ErrAlreadyExists) {
		t.Errorf("different trigger reused the request key: %v", err)
	}
	project, err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "legacy-project", Name: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	agentID := createRunEventTestAgent(t, runEventTestAgentSpec{Ctx: ctx, Store: store, ProjectID: project.ID, AgentName: "worker"})
	id, err := projects.StableProjectRunID(project.ID, "worker", domain.ProjectRunSourceManual, "legacy-key")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-migration writer that did not have a client_request_id column.
	_, err = store.DB().ExecContext(ctx, `INSERT INTO project_run(run_id,project_id,agent_id,agent_name,source,status,created_at,updated_at)
		VALUES(?,?,?,'worker',?,'succeeded',1,1)`, id, project.ID, agentID, domain.ProjectRunSourceManual)
	if err != nil {
		t.Fatal(err)
	}
	run.ID, run.ClientRequestID = "third", "legacy-key"
	if err := store.CreateSchedulerRun(ctx, run); err != nil {
		t.Fatalf("inferred a request key from an old agent run ID: %v", err)
	}
	run.ID, run.TriggerID = "fourth", "other"
	if err := store.CreateSchedulerRun(ctx, run); !errors.Is(err, domain.ErrAlreadyExists) {
		t.Fatalf("reused a stored request key: %v", err)
	}
}

func TestIntegrationProjectRunClientRequestIDStoredOnce(t *testing.T) {
	ctx, store, schedulerID := newSchedulerRunIdempotencyFixture(t)
	agent, err := store.GetProjectAgent(ctx, "project-1", "worker")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		seed, key, want string
		withEvents      bool
	}{
		{"direct", " direct ", "direct", false},
		{"events", " events ", "events", true},
		{"empty", "", "", false},
		{"spaces", "  ", "", true},
	} {
		t.Run(tc.seed, func(t *testing.T) {
			id, err := projects.StableProjectRunID(agent.ProjectID, agent.AgentName, domain.ProjectRunSourceAPI, tc.seed)
			if err != nil {
				t.Fatal(err)
			}
			run := domain.ProjectRunRecord{RunID: id, ClientRequestID: tc.key, ProjectID: agent.ProjectID, AgentName: agent.AgentName, AgentID: agent.ID, Source: domain.ProjectRunSourceAPI, Status: domain.ProjectRunStatusPending}
			if tc.withEvents {
				_, err = store.CreateProjectRunWithEvents(ctx, run, nil)
			} else {
				_, err = store.CreateProjectRun(ctx, run)
			}
			if err != nil {
				t.Fatal(err)
			}
			run.ClientRequestID, run.Status = "must-not-replace", domain.ProjectRunStatusRunning
			if _, err := store.UpdateProjectRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			var key string
			if err := store.DB().QueryRowContext(ctx, `SELECT client_request_id FROM project_run WHERE run_id=?`, id).Scan(&key); err != nil || key != tc.want {
				t.Fatalf("incorrect stored request key: %v", err)
			}
			if tc.want != "" {
				err = store.CreateSchedulerRun(ctx, domain.SchedulerRunSummary{ID: "schedule-" + tc.seed, SchedulerID: schedulerID, TriggerID: "trigger", ClientRequestID: tc.want, StartedAt: time.Now().UTC()})
				if !errors.Is(err, domain.ErrAlreadyExists) {
					t.Fatalf("agent key reused by scheduler: %v", err)
				}
			}
		})
	}
}

func TestIntegrationClientRequestIDProjectScopeAndRetention(t *testing.T) {
	ctx, store, schedulerID := newSchedulerRunIdempotencyFixture(t)
	newRun := func(projectID, name string) domain.ProjectRunRecord {
		t.Helper()
		if _, err := store.UpsertProject(ctx, domain.ProjectRecord{ID: projectID, Name: projectID}); err != nil {
			t.Fatal(err)
		}
		agentID := createRunEventTestAgent(t, runEventTestAgentSpec{Ctx: ctx, Store: store, ProjectID: projectID, AgentName: name})
		id, err := projects.StableProjectRunID(projectID, name, domain.ProjectRunSourceManual, "retained")
		if err != nil {
			t.Fatal(err)
		}
		return domain.ProjectRunRecord{RunID: id, ProjectID: projectID, AgentName: name, AgentID: agentID, ClientRequestID: " retained ", Source: domain.ProjectRunSourceManual, TriggerID: "one", Status: domain.ProjectRunStatusSucceeded}
	}
	one, two := newRun("project-a", "worker"), newRun("project-b", "worker")
	invalid := one
	invalid.RunID = "wrong-id"
	if _, err := store.CreateProjectRun(ctx, invalid); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("unrecoverable key accepted: %v", err)
	}
	stored, err := store.CreateProjectRun(ctx, one)
	if err != nil || stored.ClientRequestID != "" {
		t.Fatalf("create keyed agent: %v", err)
	}
	otherTrigger := one
	otherTrigger.TriggerID = "two"
	for _, other := range []domain.ProjectRunRecord{two, otherTrigger, newRun("project-a", "another")} {
		if got, err := store.CreateProjectRunWithEvents(ctx, other, nil); !errors.Is(err, domain.ErrAlreadyExists) || got.RunID != "" {
			t.Fatalf("another target reused key: %v", err)
		}
	}
	for _, id := range []string{"unkeyed-a", "unkeyed-b"} {
		if err := store.CreateSchedulerRun(ctx, domain.SchedulerRunSummary{ID: id, SchedulerID: schedulerID, ClientRequestID: "  ", StartedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.projectStore.client.ProjectRun.DeleteOneID(one.RunID).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProjectRunWithEvents(ctx, two, nil); err != nil {
		t.Fatalf("deleted history still owns request key: %v", err)
	}
}

func TestIntegrationClientRequestIDAcrossConcurrentRunKinds(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "requests.db")
	open := func() *ConfigStore {
		t.Helper()
		db, err := storagesqlite.Open(path, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return FromDB(db.DB())
	}
	testConcurrentRunRequestIDs(t, ctx, open(), open())
}

func TestPostgresClientRequestIDAcrossConcurrentRunKindsIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	store := openPostgresStore(t, ctx)
	testConcurrentRunRequestIDs(t, ctx, store, store)
}

func testConcurrentRunRequestIDs(t *testing.T, ctx context.Context, agents, schedules *ConfigStore) {
	t.Helper()
	scheduler, err := upsertNativeTestScheduler(ctx, schedules, domain.Scheduler{Summary: domain.SchedulerSummary{ID: "shared-key", ProjectID: "app", AgentName: "worker", Enabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := agents.GetProjectAgent(ctx, "app", "worker")
	if err != nil {
		t.Fatal(err)
	}
	createAgent := func(key, source string) error {
		id, err := projects.StableProjectRunID("app", "worker", source, key)
		if err != nil {
			return err
		}
		_, err = agents.CreateProjectRunWithEvents(ctx, domain.ProjectRunRecord{
			RunID: id, ClientRequestID: key, ProjectID: "app", AgentID: agent.ID, AgentName: "worker",
			Source: source, Status: domain.ProjectRunStatusPending,
		}, nil)
		return err
	}
	createScheduler := func(key string) error {
		return schedules.CreateSchedulerRun(ctx, domain.SchedulerRunSummary{ID: "scheduler-" + key, SchedulerID: scheduler.Summary.ID, TriggerID: "one", ClientRequestID: key, StartedAt: time.Now().UTC()})
	}
	if err := createScheduler("scheduler-first"); err != nil {
		t.Fatal(err)
	}
	if err := createAgent("scheduler-first", domain.ProjectRunSourceAPI); !errors.Is(err, domain.ErrAlreadyExists) {
		t.Fatalf("scheduler key accepted for agent: %v", err)
	}
	for range 2 {
		if err := createAgent("agent-first", domain.ProjectRunSourceManual); err != nil {
			t.Fatal(err)
		}
	}
	if err := createAgent("agent-first", domain.ProjectRunSourceAPI); !errors.Is(err, domain.ErrAlreadyExists) {
		t.Fatalf("another agent source reused key: %v", err)
	}
	start := make(chan struct{})
	done := make(chan error, 2)
	go func() { <-start; done <- createAgent("race", domain.ProjectRunSourceManual) }()
	go func() { <-start; done <- createScheduler("race") }()
	close(start)
	first, second := <-done, <-done
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, domain.ErrAlreadyExists) {
		t.Fatalf("want one winner, one conflict; got %v, %v", first, second)
	}
}

func TestConcurrentSchedulerRunInsertCreatesOneRow(t *testing.T) {
	ctx, store, schedulerID := newSchedulerRunIdempotencyFixture(t)
	run := domain.SchedulerRunSummary{
		ID: "run-raced", SchedulerID: schedulerID, TriggerID: "trigger-1",
		TriggerKind: domain.SchedulerTriggerKindEvent, Status: domain.SchedulerRunStatusRunning,
		StartedAt: time.Now().UTC().Round(0),
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for index := range errs {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			errs[index] = store.CreateSchedulerRun(ctx, run)
		}(index)
	}
	wg.Wait()

	created, conflicts := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			created++
		case errors.Is(err, schedulers.ErrSchedulerRunExists):
			conflicts++
		default:
			t.Fatalf("concurrent insert error = %v", err)
		}
	}
	if created != 1 || conflicts != 1 {
		t.Fatalf("created/conflicts = %d/%d, want one insert and one conflict", created, conflicts)
	}
	runs, err := store.ListSchedulerRuns(ctx, schedulerID, 10)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != run.ID {
		t.Fatalf("runs = %+v, want only %q", runs, run.ID)
	}
}

func TestGetEventDeliveryFindsTheProjectedRun(t *testing.T) {
	ctx, store, schedulerID := newSchedulerRunIdempotencyFixture(t)
	if _, found, err := store.GetEventDelivery(ctx, "evt-missing", schedulerID, "trigger-1"); err != nil || found {
		t.Fatalf("missing delivery = %v/%v, want not found", found, err)
	}

	want := domain.EventDelivery{
		EventID: "evt-1", SchedulerID: schedulerID, TriggerID: "trigger-1",
		RunID: "run-stable", Status: domain.EventDeliveryStatusRunSucceeded,
	}
	if err := store.UpsertEventDelivery(ctx, want); err != nil {
		t.Fatalf("upsert delivery: %v", err)
	}
	got, found, err := store.GetEventDelivery(ctx, want.EventID, schedulerID, want.TriggerID)
	if err != nil || !found {
		t.Fatalf("delivery = %+v/%v/%v, want found", got, found, err)
	}
	if got.RunID != want.RunID || got.Status != want.Status || got.EventID != want.EventID || got.SchedulerID != want.SchedulerID || got.TriggerID != want.TriggerID {
		t.Fatalf("delivery = %+v, want %+v", got, want)
	}
}
