package projects

import (
	"context"
	"errors"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestPlanSchedulerReconcileReportsUnifiedSchedulerStateChanges(t *testing.T) {
	t.Parallel()

	project, currentRecord, currentDefinition := schedulerReconcileTestState()
	tests := []struct {
		name       string
		prepare    func(*domain.ProjectSchedulerRecord, *domain.Scheduler, *domain.ProjectSchedulerRecord, *domain.Scheduler)
		wantAction string
		wantWrite  bool
	}{
		{
			name: "missing scheduler is created",
			prepare: func(_ *domain.ProjectSchedulerRecord, _ *domain.Scheduler, existingRecord *domain.ProjectSchedulerRecord, _ *domain.Scheduler) {
				*existingRecord = domain.ProjectSchedulerRecord{}
			},
			wantAction: ChangeActionCreated,
			wantWrite:  true,
		},
		{
			name: "projection-only change is updated",
			prepare: func(_ *domain.ProjectSchedulerRecord, _ *domain.Scheduler, existingRecord *domain.ProjectSchedulerRecord, _ *domain.Scheduler) {
				existingRecord.Revision--
			},
			wantAction: ChangeActionUpdated,
			wantWrite:  true,
		},
		{
			name: "definition-only change is updated",
			prepare: func(_ *domain.ProjectSchedulerRecord, _ *domain.Scheduler, _ *domain.ProjectSchedulerRecord, existingDefinition *domain.Scheduler) {
				existingDefinition.Script = "function main() { return 'old'; }"
			},
			wantAction: ChangeActionUpdated,
			wantWrite:  true,
		},
		{
			name: "enabled scheduler disabled by spec is updated",
			prepare: func(record *domain.ProjectSchedulerRecord, definition *domain.Scheduler, _ *domain.ProjectSchedulerRecord, _ *domain.Scheduler) {
				record.Enabled = false
				definition.Summary.Enabled = false
			},
			wantAction: ChangeActionUpdated,
			wantWrite:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			record := currentRecord
			definition := currentDefinition
			existingRecord := currentRecord
			existingDefinition := currentDefinition
			tt.prepare(&record, &definition, &existingRecord, &existingDefinition)
			store := &schedulerReconcileStateStore{existingDefinition: existingDefinition}
			if existingRecord.ID != "" {
				store.existingRecord = &existingRecord
			}

			plan, err := PlanSchedulerReconcile(context.Background(), store, ReconcileSchedulersRequest{Project: project, Schedulers: []domain.ProjectSchedulerRecord{record}, Definitions: []domain.Scheduler{definition}})
			if err != nil {
				t.Fatalf("PlanSchedulerReconcile returned error: %v", err)
			}
			if plan.Unchanged {
				t.Fatal("PlanSchedulerReconcile reported changed scheduler state as unchanged")
			}
			assertUnifiedSchedulerChange(t, plan.Changes, tt.wantAction, record.ID)
			if got := len(plan.Writes) > 0; got != tt.wantWrite {
				t.Fatalf("writes = %#v, want write %t", plan.Writes, tt.wantWrite)
			}
			// The plan carries the desired enabled state, never a staged
			// disabled row: the commit writes enabled and the triggers together.
			if plan.Writes[0].Record.Enabled != record.Enabled {
				t.Fatalf("planned enabled = %t, want %t", plan.Writes[0].Record.Enabled, record.Enabled)
			}
		})
	}
}

func TestPlanSchedulerReconcileRemovalIsIdempotent(t *testing.T) {
	t.Parallel()

	project, record, _ := schedulerReconcileTestState()
	tests := []struct {
		name        string
		enabled     bool
		wantChanges int
		wantRemoval int
		wantSame    bool
	}{
		{name: "enabled scheduler is removed", enabled: true, wantChanges: 1, wantRemoval: 1},
		{name: "disabled scheduler is already removed", wantSame: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			existing := record
			existing.Enabled = tt.enabled
			store := &schedulerReconcileStateStore{existingRecord: &existing, listedRecords: []domain.ProjectSchedulerRecord{existing}, listConfigured: true}
			plan, err := PlanSchedulerReconcile(context.Background(), store, ReconcileSchedulersRequest{Project: project})
			if err != nil {
				t.Fatalf("PlanSchedulerReconcile returned error: %v", err)
			}
			if plan.Unchanged != tt.wantSame || len(plan.Changes) != tt.wantChanges || len(plan.Removals) != tt.wantRemoval {
				t.Fatalf("unchanged/changes/removals = %t/%#v/%#v, want %t/%d/%d", plan.Unchanged, plan.Changes, plan.Removals, tt.wantSame, tt.wantChanges, tt.wantRemoval)
			}
			if tt.wantChanges == 1 {
				assertUnifiedSchedulerChange(t, plan.Changes, ChangeActionRemoved, record.ID)
				if plan.Removals[0].SchedulerID != record.SchedulerID {
					t.Fatalf("removal = %#v, want scheduler %s", plan.Removals[0], record.SchedulerID)
				}
			}
		})
	}
}

func TestPlanSchedulerReconcileReadFailureReturnsError(t *testing.T) {
	t.Parallel()

	project, record, definition := schedulerReconcileTestState()
	readErr := errors.New("read failed")
	store := &schedulerReconcileStateStore{getErr: readErr, existingDefinition: definition}
	if _, err := PlanSchedulerReconcile(context.Background(), store, ReconcileSchedulersRequest{Project: project, Schedulers: []domain.ProjectSchedulerRecord{record}, Definitions: []domain.Scheduler{definition}}); !errors.Is(err, readErr) {
		t.Fatalf("error = %v, want %v", err, readErr)
	}
}

func TestPlanSchedulerReconcileResumesDisabledScheduler(t *testing.T) {
	t.Parallel()

	project, record, definition := schedulerReconcileTestState()
	existing := record
	existing.Enabled = false
	store := &schedulerReconcileStateStore{existingRecord: &existing, existingDefinition: definition}

	plan, err := PlanSchedulerReconcile(context.Background(), store, ReconcileSchedulersRequest{
		Project: project, Schedulers: []domain.ProjectSchedulerRecord{record}, Definitions: []domain.Scheduler{definition},
	})
	if err != nil {
		t.Fatalf("PlanSchedulerReconcile returned error: %v", err)
	}
	if len(plan.Writes) != 1 {
		t.Fatalf("writes = %#v, want one write", plan.Writes)
	}
	if !plan.Writes[0].Record.Enabled {
		t.Fatal("planned record is disabled, want the spec's enabled state")
	}
	if !plan.Writes[0].Reschedule {
		t.Fatal("resumed scheduler is not rescheduled, want next fire times recomputed from now")
	}
}

func TestPlanSchedulerReconcileSkipsWritesForUnchangedScheduler(t *testing.T) {
	t.Parallel()

	project := domain.ProjectRecord{ID: "project-1"}
	trigger := domain.SchedulerTrigger{
		SchedulerID: "scheduler-1",
		ID:          "daily",
		Kind:        domain.SchedulerTriggerKindInterval,
		IntervalMs:  86_400_000,
		Enabled:     true,
	}
	scheduler := domain.ProjectSchedulerRecord{
		ProjectID:    project.ID,
		SchedulerID:  "scheduler-1",
		AgentName:    "worker",
		ID:           "scheduler-1",
		Revision:     3,
		Enabled:      true,
		TriggerCount: 1,
		SpecJSON:     `{"enabled":true}`,
	}
	definition := domain.Scheduler{
		Summary: domain.SchedulerSummary{
			ID: "scheduler-1", Name: "worker scheduler", Enabled: true, Runtime: domain.SchedulerRuntimeScheduler,
			DefaultAgent: "codex", SandboxPolicy: domain.SchedulerSandboxPolicySticky,
			ProjectID: project.ID, ProjectRevision: 3, AgentName: "worker", ProjectSchedulerID: scheduler.SchedulerID,
		},
		Script:   `scheduler.interval("daily", function daily() {}, 86400000);`,
		Triggers: []domain.SchedulerTrigger{trigger},
	}
	store := &schedulerReconcileStateStore{existingRecord: &scheduler, existingDefinition: definition}

	plan, err := PlanSchedulerReconcile(context.Background(), store, ReconcileSchedulersRequest{Project: project, Schedulers: []domain.ProjectSchedulerRecord{scheduler}, Definitions: []domain.Scheduler{definition}})
	if err != nil {
		t.Fatalf("PlanSchedulerReconcile returned error: %v", err)
	}
	if !plan.Unchanged {
		t.Fatal("PlanSchedulerReconcile reported an identical scheduler as changed")
	}
	if len(plan.Changes) != 1 || plan.Changes[0].Action != ChangeActionUnchanged || plan.Changes[0].ResourceType != "scheduler" || plan.Changes[0].ResourceID != scheduler.ID {
		t.Fatalf("changes = %#v", plan.Changes)
	}
	if len(plan.Writes) != 0 {
		t.Fatalf("identical scheduler caused writes: %#v", plan.Writes)
	}
}

func schedulerReconcileTestState() (domain.ProjectRecord, domain.ProjectSchedulerRecord, domain.Scheduler) {
	project := domain.ProjectRecord{ID: "project-1"}
	record := domain.ProjectSchedulerRecord{
		ID: "scheduler-1", ProjectID: project.ID, SchedulerID: "scheduler-1", AgentName: "worker",
		Revision: 2, Enabled: true, TriggerCount: 1, SpecJSON: `{"enabled":true}`,
	}
	definition := domain.Scheduler{
		Summary: domain.SchedulerSummary{
			ID: "scheduler-1", Name: "worker scheduler", Enabled: true, Runtime: domain.SchedulerRuntimeScheduler,
			ProjectID: project.ID, ProjectRevision: 2, AgentName: "worker", ProjectSchedulerID: record.SchedulerID,
		},
		Script: "function main() { return 'current'; }",
		Triggers: []domain.SchedulerTrigger{{
			SchedulerID: record.ID, ID: "daily", Kind: domain.SchedulerTriggerKindInterval, IntervalMs: 86_400_000, Enabled: true,
		}},
	}
	return project, record, definition
}

func assertUnifiedSchedulerChange(t *testing.T, changes []Change, action, schedulerID string) {
	t.Helper()
	if len(changes) != 1 || changes[0].Action != action || changes[0].ResourceType != "scheduler" || changes[0].ResourceID != schedulerID {
		t.Fatalf("changes = %#v, want one %s scheduler %s", changes, action, schedulerID)
	}
}

type schedulerReconcileStateStore struct {
	existingRecord     *domain.ProjectSchedulerRecord
	existingDefinition domain.Scheduler
	listedRecords      []domain.ProjectSchedulerRecord
	listConfigured     bool
	getErr             error
}

func (s *schedulerReconcileStateStore) GetProjectScheduler(context.Context, string, string) (domain.ProjectSchedulerRecord, error) {
	if s.getErr != nil {
		return domain.ProjectSchedulerRecord{}, s.getErr
	}
	if s.existingRecord == nil {
		return domain.ProjectSchedulerRecord{}, domain.ResourceError(domain.ErrNotFound, "scheduler", "scheduler-1", "scheduler not found", nil)
	}
	return *s.existingRecord, nil
}

func (s *schedulerReconcileStateStore) ListProjectSchedulers(context.Context, string) ([]domain.ProjectSchedulerRecord, error) {
	if s.listConfigured {
		return append([]domain.ProjectSchedulerRecord(nil), s.listedRecords...), nil
	}
	if s.existingRecord != nil {
		return []domain.ProjectSchedulerRecord{*s.existingRecord}, nil
	}
	return nil, nil
}

func (s *schedulerReconcileStateStore) GetScheduler(context.Context, string) (domain.Scheduler, error) {
	return s.existingDefinition, nil
}
