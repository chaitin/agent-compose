package schedulers

import (
	"context"
	"errors"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

type rollbackTrackingStore struct {
	*conflictRunStore
	remove   bool
	err      error
	calls    int
	prepared domain.SchedulerRunSummary
}

func (s *rollbackTrackingStore) RollbackSchedulerRun(_ context.Context, run domain.SchedulerRunSummary) (bool, error) {
	s.calls++
	s.prepared = run
	return s.remove, s.err
}

func TestRunExecutorRollbackDiscardsPreparedRun(t *testing.T) {
	for _, test := range []struct {
		name           string
		duplicate      bool
		skipped        bool
		remove         bool
		storeErr       error
		artifactErr    error
		wantStoreCalls int
		wantLeaves     int
		wantArtifacts  int
		wantNotify     int
	}{
		{name: "removes the prepared run", remove: true, wantStoreCalls: 1, wantLeaves: 1, wantArtifacts: 1, wantNotify: 1},
		{name: "keeps a duplicate owned elsewhere", duplicate: true, wantStoreCalls: 0, wantLeaves: 0, wantArtifacts: 0, wantNotify: 0},
		{name: "keeps a skipped run that never took a slot", skipped: true, wantStoreCalls: 0, wantLeaves: 0, wantArtifacts: 0, wantNotify: 0},
		{name: "leaves another owner's terminal run", remove: false, wantStoreCalls: 1, wantLeaves: 1, wantArtifacts: 0, wantNotify: 0},
		{name: "keeps the run when storage fails", remove: true, storeErr: errors.New("database is locked"), wantStoreCalls: 1, wantLeaves: 1, wantArtifacts: 0, wantNotify: 0},
		{name: "still notifies when artifact removal fails", remove: true, artifactErr: errors.New("permission denied"), wantStoreCalls: 1, wantLeaves: 1, wantArtifacts: 1, wantNotify: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &rollbackTrackingStore{conflictRunStore: newConflictRunStore(), remove: test.remove, err: test.storeErr}
			var leaves, artifacts, notifications int
			executor := NewRunExecutor(RunExecutorDependencies{
				Store:    store,
				LeaveRun: func(string) { leaves++ },
				RemoveArtifacts: func(string, string, string) error {
					artifacts++
					return test.artifactErr
				},
				Notify: func(string) { notifications++ },
			})
			status := domain.SchedulerRunStatusRunning
			if test.skipped {
				status = domain.SchedulerRunStatusSkipped
			}
			prepared := PreparedRun{
				Scheduler: domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler-1"}},
				Run:       domain.SchedulerRunSummary{ID: "run-1", SchedulerID: "scheduler-1", Status: status},
				Duplicate: test.duplicate,
			}
			executor.Rollback(context.Background(), prepared)

			if store.calls != test.wantStoreCalls {
				t.Fatalf("store calls = %d, want %d", store.calls, test.wantStoreCalls)
			}
			if leaves != test.wantLeaves || artifacts != test.wantArtifacts || notifications != test.wantNotify {
				t.Fatalf("leaves/artifacts/notifications = %d/%d/%d, want %d/%d/%d", leaves, artifacts, notifications, test.wantLeaves, test.wantArtifacts, test.wantNotify)
			}
		})
	}
}
