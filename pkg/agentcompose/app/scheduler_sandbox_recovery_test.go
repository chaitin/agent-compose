package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

type fakeSchedulerSandboxLister struct {
	listed  domain.SandboxListResult
	err     error
	options domain.SandboxListOptions
}

func (f *fakeSchedulerSandboxLister) ListSandboxes(_ context.Context, options domain.SandboxListOptions) (domain.SandboxListResult, error) {
	f.options = options
	return f.listed, f.err
}

type fakeSchedulerRunReader struct {
	detached   map[string]bool
	runs       map[string]domain.SchedulerRunSummary
	batch      map[string]domain.SchedulerRunSummary
	bindings   map[string]domain.SchedulerBinding
	schedulers map[string]domain.Scheduler
	err        error
	batchErr   error
	bindErr    error
	schedErr   error
}

func (f *fakeSchedulerRunReader) HasLiveDetachedProjectRun(_ context.Context, sandboxID string) (bool, error) {
	return f.detached[sandboxID], nil
}

func (f *fakeSchedulerRunReader) GetSchedulerRun(_ context.Context, schedulerID, runID string) (domain.SchedulerRunSummary, error) {
	if f.err != nil {
		return domain.SchedulerRunSummary{}, f.err
	}
	key := schedulerID + "/" + runID
	run, ok := f.runs[key]
	if !ok {
		return domain.SchedulerRunSummary{}, domain.ResourceError(domain.ErrNotFound, "scheduler run", key, "scheduler run "+key+" not found", nil)
	}
	return run, nil
}

func (f *fakeSchedulerRunReader) BatchGetLatestSchedulerRunsBySandboxIDs(_ context.Context, _, _ []string) (map[string]domain.SchedulerRunSummary, error) {
	if f.batchErr != nil {
		return nil, f.batchErr
	}
	return f.batch, nil
}

func (f *fakeSchedulerRunReader) GetSchedulerBindingForSandbox(_ context.Context, sandboxID string) (domain.SchedulerBinding, bool, error) {
	if f.bindErr != nil {
		return domain.SchedulerBinding{}, false, f.bindErr
	}
	binding, ok := f.bindings[sandboxID]
	if !ok {
		return domain.SchedulerBinding{}, false, nil
	}
	return binding, true, nil
}

func (f *fakeSchedulerRunReader) GetScheduler(_ context.Context, schedulerID string) (domain.Scheduler, error) {
	if f.schedErr != nil {
		return domain.Scheduler{}, f.schedErr
	}
	scheduler, ok := f.schedulers[schedulerID]
	if !ok {
		return domain.Scheduler{}, domain.ResourceError(domain.ErrNotFound, "scheduler", schedulerID, "scheduler "+schedulerID+" not found", nil)
	}
	return scheduler, nil
}

type fakeSchedulerSandboxStopper struct {
	stopped []string
	err     error
	failOn  map[string]error
}

func (f *fakeSchedulerSandboxStopper) StopSandbox(_ context.Context, sandboxID string) (*domain.Sandbox, error) {
	if err, ok := f.failOn[sandboxID]; ok {
		return nil, err
	}
	if f.err != nil {
		return nil, f.err
	}
	f.stopped = append(f.stopped, sandboxID)
	return &domain.Sandbox{Summary: domain.SandboxSummary{ID: sandboxID}}, nil
}

func schedulerSandboxFixture(id, origin, schedulerID, runID, policy string, createdAt time.Time) *domain.Sandbox {
	tags := []domain.SandboxTag{{Name: "origin", Value: origin}}
	if schedulerID != "" {
		tags = append(tags, domain.SandboxTag{Name: "scheduler_id", Value: schedulerID})
	}
	if runID != "" {
		tags = append(tags, domain.SandboxTag{Name: "scheduler_run_id", Value: runID})
	}
	return &domain.Sandbox{
		Summary:              domain.SandboxSummary{ID: id, CreatedAt: createdAt, Tags: tags},
		StoppedRuntimePolicy: policy,
	}
}

func TestReconcileOrphanedSchedulerSandboxes(t *testing.T) {
	startedAt := time.Date(2026, 10, 29, 10, 0, 0, 0, time.UTC)
	before := startedAt.Add(-time.Hour)
	after := startedAt.Add(time.Minute)
	runningRun := domain.SchedulerRunSummary{ID: "run-running", SchedulerID: "sched", Status: domain.SchedulerRunStatusRunning, StartedAt: startedAt.Add(time.Minute)}
	failedRun := domain.SchedulerRunSummary{ID: "run-failed", SchedulerID: "sched", Status: domain.SchedulerRunStatusFailed}
	stickyScheduler := domain.Scheduler{
		Summary:  domain.SchedulerSummary{ID: "sched", SandboxPolicy: domain.SchedulerSandboxPolicySticky},
		Triggers: []domain.SchedulerTrigger{{ID: "trigger-a", SchedulerID: "sched"}},
	}
	stickyBaseHash := schedulerBaseHash(t, stickyScheduler, "docker")

	tests := []struct {
		name          string
		sandboxes     []*domain.Sandbox
		detached      map[string]bool
		runs          map[string]domain.SchedulerRunSummary
		batch         map[string]domain.SchedulerRunSummary
		bindings      map[string]domain.SchedulerBinding
		schedulers    map[string]domain.Scheduler
		failOn        map[string]error
		defaultDriver string
		wantStopped   []string
		wantWarning   string
	}{
		{
			name:      "running owner is kept",
			sandboxes: []*domain.Sandbox{schedulerSandboxFixture("sb-running", "scheduler", "sched", "run-running", "remove", before)},
			runs:      map[string]domain.SchedulerRunSummary{"sched/run-running": runningRun},
		},
		{
			name:        "stale running manual run is stopped",
			sandboxes:   []*domain.Sandbox{schedulerSandboxFixture("sb-manual", "scheduler", "sched", "run-manual", "remove", before)},
			runs:        map[string]domain.SchedulerRunSummary{"sched/run-manual": {ID: "run-manual", SchedulerID: "sched", Status: domain.SchedulerRunStatusRunning, StartedAt: before}},
			wantStopped: []string{"sb-manual"},
		},
		{
			name:        "terminal owner is stopped",
			sandboxes:   []*domain.Sandbox{schedulerSandboxFixture("sb-failed", "scheduler", "sched", "run-failed", "remove", before)},
			runs:        map[string]domain.SchedulerRunSummary{"sched/run-failed": failedRun},
			wantStopped: []string{"sb-failed"},
		},
		{
			name:      "detached project run keeps orphaned scheduler sandbox",
			sandboxes: []*domain.Sandbox{schedulerSandboxFixture("sb-detached", "scheduler", "sched", "run-failed", "remove", before)},
			runs:      map[string]domain.SchedulerRunSummary{"sched/run-failed": failedRun},
			detached:  map[string]bool{"sb-detached": true},
		},
		{
			name:        "missing owner is stopped",
			sandboxes:   []*domain.Sandbox{schedulerSandboxFixture("sb-missing", "scheduler", "sched", "run-gone", "remove", before)},
			runs:        map[string]domain.SchedulerRunSummary{},
			wantStopped: []string{"sb-missing"},
		},
		{
			name:      "sticky sandbox is kept",
			sandboxes: []*domain.Sandbox{schedulerSandboxFixture("sb-sticky", "scheduler", "sched", "run-failed", "retain", before)},
			runs:      map[string]domain.SchedulerRunSummary{"sched/run-failed": failedRun},
		},
		{
			name:      "sticky binding is kept even with remove policy",
			sandboxes: []*domain.Sandbox{schedulerSandboxFixture("sb-bound", "scheduler", "sched", "run-failed", "remove", before)},
			runs:      map[string]domain.SchedulerRunSummary{"sched/run-failed": failedRun},
			bindings:  map[string]domain.SchedulerBinding{"sb-bound": {SchedulerID: "sched", TriggerID: "trigger-a", SandboxID: "sb-bound"}},
			schedulers: map[string]domain.Scheduler{"sched": {
				Summary:  domain.SchedulerSummary{ID: "sched", SandboxPolicy: domain.SchedulerSandboxPolicySticky},
				Triggers: []domain.SchedulerTrigger{{ID: "trigger-a", SchedulerID: "sched"}},
			}},
		},
		{
			name:       "sticky binding with matching scheduler hash is kept",
			sandboxes:  []*domain.Sandbox{schedulerSandboxFixture("sb-bound-hash", "scheduler", "sched", "run-failed", "remove", before)},
			runs:       map[string]domain.SchedulerRunSummary{"sched/run-failed": failedRun},
			bindings:   map[string]domain.SchedulerBinding{"sb-bound-hash": {SchedulerID: "sched", TriggerID: "trigger-a", SandboxID: "sb-bound-hash", SandboxConfigHash: "sha256:full-request", SchedulerConfigHash: stickyBaseHash}},
			schedulers: map[string]domain.Scheduler{"sched": stickyScheduler},
		},
		{
			name:          "sticky binding from another daemon default driver is reclaimed",
			sandboxes:     []*domain.Sandbox{schedulerSandboxFixture("sb-other-default", "scheduler", "sched", "run-failed", "remove", before)},
			runs:          map[string]domain.SchedulerRunSummary{"sched/run-failed": failedRun},
			bindings:      map[string]domain.SchedulerBinding{"sb-other-default": {SchedulerID: "sched", TriggerID: "trigger-a", SandboxID: "sb-other-default", SandboxConfigHash: "sha256:full-request", SchedulerConfigHash: stickyBaseHash}},
			schedulers:    map[string]domain.Scheduler{"sched": stickyScheduler},
			defaultDriver: "boxlite",
			wantStopped:   []string{"sb-other-default"},
		},
		{
			name:        "retiring binding is reclaimed",
			sandboxes:   []*domain.Sandbox{schedulerSandboxFixture("sb-retiring", "scheduler", "sched", "run-failed", "remove", before)},
			runs:        map[string]domain.SchedulerRunSummary{"sched/run-failed": failedRun},
			bindings:    map[string]domain.SchedulerBinding{"sb-retiring": {SchedulerID: "sched", TriggerID: "trigger-a", SandboxID: "sb-retiring", SandboxConfigHash: "retiring:sha256:next", SchedulerConfigHash: stickyBaseHash}},
			schedulers:  map[string]domain.Scheduler{"sched": stickyScheduler},
			wantStopped: []string{"sb-retiring"},
		},
		{
			name:      "stale binding after policy switch is reclaimed",
			sandboxes: []*domain.Sandbox{schedulerSandboxFixture("sb-stale-policy", "scheduler", "sched", "run-failed", "remove", before)},
			runs:      map[string]domain.SchedulerRunSummary{"sched/run-failed": failedRun},
			bindings:  map[string]domain.SchedulerBinding{"sb-stale-policy": {SchedulerID: "sched", TriggerID: "trigger-a", SandboxID: "sb-stale-policy"}},
			schedulers: map[string]domain.Scheduler{"sched": {
				Summary:  domain.SchedulerSummary{ID: "sched", SandboxPolicy: "new"},
				Triggers: []domain.SchedulerTrigger{{ID: "trigger-a", SchedulerID: "sched"}},
			}},
			wantStopped: []string{"sb-stale-policy"},
		},
		{
			name:      "stale binding after trigger removal is reclaimed",
			sandboxes: []*domain.Sandbox{schedulerSandboxFixture("sb-stale-trigger", "scheduler", "sched", "run-failed", "remove", before)},
			runs:      map[string]domain.SchedulerRunSummary{"sched/run-failed": failedRun},
			bindings:  map[string]domain.SchedulerBinding{"sb-stale-trigger": {SchedulerID: "sched", TriggerID: "trigger-gone", SandboxID: "sb-stale-trigger"}},
			schedulers: map[string]domain.Scheduler{"sched": {
				Summary:  domain.SchedulerSummary{ID: "sched", SandboxPolicy: domain.SchedulerSandboxPolicySticky},
				Triggers: []domain.SchedulerTrigger{{ID: "trigger-a", SchedulerID: "sched"}},
			}},
			wantStopped: []string{"sb-stale-trigger"},
		},
		{
			name:      "stale binding after config change is reclaimed",
			sandboxes: []*domain.Sandbox{schedulerSandboxFixture("sb-stale-hash", "scheduler", "sched", "run-failed", "remove", before)},
			runs:      map[string]domain.SchedulerRunSummary{"sched/run-failed": failedRun},
			bindings:  map[string]domain.SchedulerBinding{"sb-stale-hash": {SchedulerID: "sched", TriggerID: "trigger-a", SandboxID: "sb-stale-hash", SchedulerConfigHash: "sha256:stale-base"}},
			schedulers: map[string]domain.Scheduler{"sched": {
				Summary:  domain.SchedulerSummary{ID: "sched", SandboxPolicy: domain.SchedulerSandboxPolicySticky},
				Triggers: []domain.SchedulerTrigger{{ID: "trigger-a", SchedulerID: "sched"}},
			}},
			wantStopped: []string{"sb-stale-hash"},
		},
		{
			name:      "non-scheduler origin is ignored",
			sandboxes: []*domain.Sandbox{schedulerSandboxFixture("sb-project", "project", "sched", "run-failed", "remove", before)},
			runs:      map[string]domain.SchedulerRunSummary{"sched/run-failed": failedRun},
		},
		{
			name:      "sandbox created after startup is ignored",
			sandboxes: []*domain.Sandbox{schedulerSandboxFixture("sb-fresh", "scheduler", "sched", "run-failed", "remove", after)},
			runs:      map[string]domain.SchedulerRunSummary{"sched/run-failed": failedRun},
		},
		{
			name:        "legacy sandbox resolves linked terminal run",
			sandboxes:   []*domain.Sandbox{schedulerSandboxFixture("sb-legacy", "scheduler", "sched", "", "remove", before)},
			batch:       map[string]domain.SchedulerRunSummary{"sb-legacy": failedRun},
			wantStopped: []string{"sb-legacy"},
		},
		{
			name:        "legacy sandbox without link is left for review",
			sandboxes:   []*domain.Sandbox{schedulerSandboxFixture("sb-orphan-unknown", "scheduler", "sched", "", "remove", before)},
			batch:       map[string]domain.SchedulerRunSummary{},
			wantWarning: "manual review",
		},
		{
			name: "stop failure does not block the next sandbox",
			sandboxes: []*domain.Sandbox{
				schedulerSandboxFixture("sb-stop-fails", "scheduler", "sched", "run-failed", "remove", before),
				schedulerSandboxFixture("sb-stop-works", "scheduler", "sched", "run-failed-2", "remove", before),
			},
			runs: map[string]domain.SchedulerRunSummary{
				"sched/run-failed":   failedRun,
				"sched/run-failed-2": {ID: "run-failed-2", SchedulerID: "sched", Status: domain.SchedulerRunStatusSucceeded},
			},
			failOn:      map[string]error{"sb-stop-fails": errors.New("boom")},
			wantStopped: []string{"sb-stop-works"},
			wantWarning: "sb-stop-fails",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lister := &fakeSchedulerSandboxLister{listed: domain.SandboxListResult{Sandboxes: tc.sandboxes}}
			reader := &fakeSchedulerRunReader{detached: tc.detached, runs: tc.runs, batch: tc.batch, bindings: tc.bindings, schedulers: tc.schedulers}
			stopper := &fakeSchedulerSandboxStopper{failOn: tc.failOn}

			defaultDriver := tc.defaultDriver
			if defaultDriver == "" {
				defaultDriver = "docker"
			}
			warnings := reconcileOrphanedSchedulerSandboxes(context.Background(), schedulerSandboxRecoveryDeps{
				Sandboxes:            lister,
				Runs:                 reader,
				Stopper:              stopper,
				StartedAt:            startedAt,
				DefaultRuntimeDriver: defaultDriver,
			})

			if strings.Join(stopper.stopped, ",") != strings.Join(tc.wantStopped, ",") {
				t.Fatalf("stopped = %v, want %v (warnings: %v)", stopper.stopped, tc.wantStopped, warnings)
			}
			if tc.wantWarning != "" && !containsWarning(warnings, tc.wantWarning) {
				t.Fatalf("warnings = %v, want one containing %q", warnings, tc.wantWarning)
			}
			if !containsString(lister.options.VMStatuses, domain.VMStatusRunning) {
				t.Fatalf("list options = %+v, want running sandboxes only", lister.options)
			}
			if !lister.options.CreatedTo.Equal(startedAt) {
				t.Fatalf("list options CreatedTo = %v, want %v", lister.options.CreatedTo, startedAt)
			}
		})
	}
}

func TestReconcileOrphanedSchedulerSandboxesListError(t *testing.T) {
	lister := &fakeSchedulerSandboxLister{err: errors.New("db down")}
	reader := &fakeSchedulerRunReader{}
	stopper := &fakeSchedulerSandboxStopper{}
	warnings := reconcileOrphanedSchedulerSandboxes(context.Background(), schedulerSandboxRecoveryDeps{
		Sandboxes:            lister,
		Runs:                 reader,
		Stopper:              stopper,
		StartedAt:            time.Now().UTC(),
		DefaultRuntimeDriver: "docker",
	})
	if len(warnings) != 1 || !strings.Contains(warnings[0], "db down") {
		t.Fatalf("warnings = %v, want the list error", warnings)
	}
}

func containsWarning(warnings []string, part string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, part) {
			return true
		}
	}
	return false
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func schedulerBaseHash(t *testing.T, scheduler domain.Scheduler, defaultDriver string) string {
	t.Helper()
	hash, err := schedulers.SchedulerSandboxConfigHash(scheduler, defaultDriver)
	if err != nil {
		t.Fatalf("SchedulerSandboxConfigHash: %v", err)
	}
	return hash
}
