package configstore

import (
	"context"
	"errors"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestRollbackSchedulerRunRemovesPreparedProjection(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	if _, err := store.RollbackSchedulerRun(ctx, domain.SchedulerRunSummary{ID: "run-without-scheduler"}); err == nil {
		t.Fatal("rollback without a scheduler id = nil, want an error")
	}
	project, err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "project-1", Name: "project-1"})
	if err != nil {
		t.Fatalf("upsert project: %v", err)
	}
	agent, err := store.UpsertProjectAgent(ctx, domain.ProjectAgentRecord{ProjectID: project.ID, AgentName: "worker", SpecJSON: "{}"})
	if err != nil {
		t.Fatalf("upsert agent: %v", err)
	}
	scheduler, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: "scheduler-1", ProjectID: project.ID, SchedulerID: "scheduler-1", AgentName: agent.AgentName, Enabled: true, SpecJSON: "{}",
	})
	if err != nil {
		t.Fatalf("upsert scheduler: %v", err)
	}
	now := time.Now().UTC()
	run := domain.SchedulerRunSummary{
		ID: "run-rollback", SchedulerID: scheduler.ID, TriggerID: "trigger-1",
		Status: domain.SchedulerRunStatusRunning, StartedAt: now,
	}
	if err := store.CreateSchedulerRun(ctx, run); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if err := store.UpsertEventDelivery(ctx, domain.EventDelivery{
		EventID: "event-1", SchedulerID: scheduler.ID, TriggerID: run.TriggerID,
		RunID: run.ID, Status: domain.EventDeliveryStatusRunStarted,
	}); err != nil {
		t.Fatalf("create delivery: %v", err)
	}
	if err := store.AddSchedulerEvent(ctx, domain.SchedulerEvent{
		ID: "event-1", SchedulerID: scheduler.ID, RunID: run.ID, TriggerID: run.TriggerID,
		Type: "scheduler.run.started", Level: "info", CreatedAt: now,
	}); err != nil {
		t.Fatalf("create scheduler event: %v", err)
	}
	if err := store.AddEventSandboxLink(ctx, domain.EventSandboxLink{
		EventID: "event-1", SandboxID: "sandbox-1", Relation: "scheduler_run",
		SchedulerID: scheduler.ID, RunID: run.ID, TriggerID: run.TriggerID, CreatedAt: now,
	}); err != nil {
		t.Fatalf("create sandbox link: %v", err)
	}

	removed, err := store.RollbackSchedulerRun(ctx, run)
	if err != nil || !removed {
		t.Fatalf("rollback run removed=%v err=%v, want the prepared run removed", removed, err)
	}
	if _, err := store.GetSchedulerRun(ctx, scheduler.ID, run.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("run after rollback = %v, want not found", err)
	}
	if _, found, err := store.GetEventDelivery(ctx, "event-1", scheduler.ID, run.TriggerID); err != nil || found {
		t.Fatalf("delivery after rollback found=%v err=%v, want removed", found, err)
	}
	if events, err := store.ListSchedulerEvents(ctx, scheduler.ID, 10); err != nil || len(events) != 0 {
		t.Fatalf("scheduler events after rollback = %+v/%v, want none", events, err)
	}
	if links, err := store.ListEventSandboxLinks(ctx, []string{"event-1"}); err != nil || len(links) != 0 {
		t.Fatalf("sandbox links after rollback = %+v/%v, want none", links, err)
	}
}

func TestRollbackSchedulerRunLeavesTerminalRunAlone(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	if _, err := store.RollbackSchedulerRun(ctx, domain.SchedulerRunSummary{ID: "run-without-scheduler"}); err == nil {
		t.Fatal("rollback without a scheduler id = nil, want an error")
	}
	project, err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "project-1", Name: "project-1"})
	if err != nil {
		t.Fatalf("upsert project: %v", err)
	}
	agent, err := store.UpsertProjectAgent(ctx, domain.ProjectAgentRecord{ProjectID: project.ID, AgentName: "worker", SpecJSON: "{}"})
	if err != nil {
		t.Fatalf("upsert agent: %v", err)
	}
	scheduler, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: "scheduler-1", ProjectID: project.ID, SchedulerID: "scheduler-1", AgentName: agent.AgentName, Enabled: true, SpecJSON: "{}",
	})
	if err != nil {
		t.Fatalf("upsert scheduler: %v", err)
	}
	now := time.Now().UTC()
	run := domain.SchedulerRunSummary{
		ID: "run-succeeded", SchedulerID: scheduler.ID, TriggerID: "trigger-1",
		Status: domain.SchedulerRunStatusSucceeded, StartedAt: now, CompletedAt: now,
	}
	if err := store.CreateSchedulerRun(ctx, run); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if err := store.UpsertEventDelivery(ctx, domain.EventDelivery{
		EventID: "event-1", SchedulerID: scheduler.ID, TriggerID: run.TriggerID,
		RunID: run.ID, Status: domain.EventDeliveryStatusRunSucceeded,
	}); err != nil {
		t.Fatalf("create delivery: %v", err)
	}

	removed, err := store.RollbackSchedulerRun(ctx, run)
	if err != nil || removed {
		t.Fatalf("rollback terminal run removed=%v err=%v, want it left alone", removed, err)
	}
	if _, err := store.GetSchedulerRun(ctx, scheduler.ID, run.ID); err != nil {
		t.Fatalf("terminal run after rollback = %v, want it kept", err)
	}
	delivery, found, err := store.GetEventDelivery(ctx, "event-1", scheduler.ID, run.TriggerID)
	if err != nil || !found || delivery.RunID != run.ID {
		t.Fatalf("terminal delivery after rollback = %+v/%v/%v, want it kept", delivery, found, err)
	}
}
