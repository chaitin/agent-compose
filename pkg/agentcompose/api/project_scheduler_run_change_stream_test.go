package api

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"sort"
	"testing"
	"time"

	"connectrpc.com/connect"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
)

// schedulerRunChangeStoreFake adds change tracking to the scheduler run fake.
// Runs are listed by ChangeSeq; currentChangeSeq is the counter value.
type schedulerRunChangeStoreFake struct {
	*schedulerRunProjectStoreFake
	currentChangeSeq int64
	beforeList       func()
	onListSchedulers func()
}

func (s *schedulerRunChangeStoreFake) GetProject(ctx context.Context, projectID string) (domain.ProjectRecord, error) {
	if projectID != s.project.ID {
		return domain.ProjectRecord{}, domain.ResourceError(domain.ErrNotFound, "project", projectID, "project not found", nil)
	}
	return s.schedulerRunProjectStoreFake.GetProject(ctx, projectID)
}

func (s *schedulerRunChangeStoreFake) ListProjectSchedulers(ctx context.Context, projectID string) ([]domain.ProjectSchedulerRecord, error) {
	items, err := s.schedulerRunProjectStoreFake.ListProjectSchedulers(ctx, projectID)
	if s.onListSchedulers != nil {
		s.onListSchedulers()
	}
	return items, err
}

func (s *schedulerRunChangeStoreFake) ListSchedulerRunsPage(_ context.Context, filter schedulers.SchedulerRunPageFilter) ([]domain.SchedulerRunSummary, error) {
	s.lastRunFilter = filter
	var matched []domain.SchedulerRunSummary
	for _, run := range s.runs {
		if len(filter.SchedulerIDs) > 0 && !slices.Contains(filter.SchedulerIDs, run.SchedulerID) {
			continue
		}
		if filter.RequireTrigger && run.TriggerID == "" {
			continue
		}
		if filter.TriggerID != "" && run.TriggerID != filter.TriggerID {
			continue
		}
		if filter.Status != "" && run.Status != filter.Status {
			continue
		}
		matched = append(matched, run)
	}
	start := min(max(filter.Offset, 0), len(matched))
	if filter.BeforeRunID != "" {
		start = len(matched)
		for index, run := range matched {
			if run.ID == filter.BeforeRunID {
				start = index + 1
				break
			}
		}
	}
	end := min(start+filter.Limit, len(matched))
	return append([]domain.SchedulerRunSummary(nil), matched[start:end]...), nil
}

func (s *schedulerRunChangeStoreFake) CurrentSchedulerRunChangeSeq(context.Context) (int64, error) {
	return s.currentChangeSeq, nil
}

func (s *schedulerRunChangeStoreFake) ListSchedulerRunsChangedAfter(_ context.Context, filter schedulers.SchedulerRunChangeFilter) ([]domain.SchedulerRunSummary, error) {
	if s.beforeList != nil {
		s.beforeList()
	}
	var out []domain.SchedulerRunSummary
	for _, run := range s.runs {
		if len(filter.SchedulerIDs) > 0 && !slices.Contains(filter.SchedulerIDs, run.SchedulerID) {
			continue
		}
		if filter.RequireTrigger && run.TriggerID == "" {
			continue
		}
		if run.ChangeSeq > filter.AfterChangeSeq && run.ChangeSeq <= filter.ThroughChangeSeq && (filter.TriggerID == "" || run.TriggerID == filter.TriggerID) {
			out = append(out, run)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ChangeSeq < out[j].ChangeSeq })
	return out[:min(filter.Limit, len(out))], nil
}

func newSchedulerRunChangeFixture(t *testing.T) (*schedulerRunChangeStoreFake, agentcomposev2connect.ProjectServiceClient) {
	t.Helper()
	base, runtime, _ := newSchedulerRunHandlerFixture()
	store := &schedulerRunChangeStoreFake{schedulerRunProjectStoreFake: base}
	startedAt := time.Unix(500, 0).UTC()
	// run-1 was rewritten after run-2 and run-3 were created, so change order
	// differs from start order.
	store.runs = []domain.SchedulerRunSummary{
		{ID: "run-3", SchedulerID: base.scheduler.ID, TriggerID: "trigger-1", Status: domain.SchedulerRunStatusRunning, StartedAt: startedAt.Add(2 * time.Second), ChangeSeq: 3},
		{ID: "run-2", SchedulerID: base.scheduler.ID, TriggerID: "trigger-2", Status: domain.SchedulerRunStatusSucceeded, StartedAt: startedAt.Add(time.Second), ChangeSeq: 2},
		{ID: "run-1", SchedulerID: base.scheduler.ID, TriggerID: "trigger-1", Status: domain.SchedulerRunStatusSucceeded, StartedAt: startedAt, ChangeSeq: 4},
	}
	store.currentChangeSeq = 4
	client, closeServer := schedulerStreamTestClient(t, NewProjectHandler(nil, store, runtime))
	t.Cleanup(closeServer)
	return store, client
}

type schedulerRunStreamResult struct {
	runIDs []string
	frames []*agentcomposev2.StreamSchedulerRunsResponse
	err    error
}

func streamSchedulerRuns(t *testing.T, client agentcomposev2connect.ProjectServiceClient, req *agentcomposev2.StreamSchedulerRunsRequest) schedulerRunStreamResult {
	t.Helper()
	if req.Project == nil {
		req.Project = &agentcomposev2.ProjectRef{Selector: &agentcomposev2.ProjectRef_ProjectId{ProjectId: "project-1"}}
	}
	stream, err := client.StreamSchedulerRuns(context.Background(), connect.NewRequest(req))
	if err != nil {
		return schedulerRunStreamResult{err: err}
	}
	var result schedulerRunStreamResult
	for stream.Receive() {
		frame := stream.Msg()
		result.frames = append(result.frames, frame)
		for _, run := range frame.GetRuns() {
			result.runIDs = append(result.runIDs, run.GetRunId())
		}
	}
	result.err = stream.Err()
	return result
}

func (r schedulerRunStreamResult) last() *agentcomposev2.StreamSchedulerRunsResponse {
	if len(r.frames) == 0 {
		return nil
	}
	return r.frames[len(r.frames)-1]
}

func TestStreamSchedulerRunsFullScanReturnsStartingChangeCursor(t *testing.T) {
	store, client := newSchedulerRunChangeFixture(t)
	full := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{})
	if full.err != nil || len(full.runIDs) != 3 || !full.last().GetComplete() || full.last().GetChangeCursor() == "" {
		t.Fatalf("full scan = %+v, want three runs and a change cursor on completion", full)
	}

	// Nothing changed since the scan: the cursor resumes to an empty result.
	again := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: full.last().GetChangeCursor()})
	if again.err != nil || len(again.runIDs) != 0 || !again.last().GetComplete() || again.last().GetChangeCursor() != full.last().GetChangeCursor() {
		t.Fatalf("incremental read without changes = %+v", again)
	}

	// A later change is returned once, alone.
	store.runs[0].Status, store.runs[0].ChangeSeq = domain.SchedulerRunStatusSucceeded, 5
	store.currentChangeSeq = 5
	changed := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: full.last().GetChangeCursor()})
	if changed.err != nil || len(changed.runIDs) != 1 || changed.runIDs[0] != "run-3" {
		t.Fatalf("incremental read after a change = %+v, want [run-3]", changed.runIDs)
	}
}

func TestStreamSchedulerRunsTruncatedFullScanReturnsNoChangeCursor(t *testing.T) {
	_, client := newSchedulerRunChangeFixture(t)
	truncated := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{Limit: 2})
	if truncated.err != nil || !truncated.last().GetTruncated() || truncated.last().GetChangeCursor() != "" {
		t.Fatalf("truncated full scan = %+v; a cursor would hide the runs the limit dropped", truncated.last())
	}
}

func fixtureScopeHash(store *schedulerRunChangeStoreFake) string {
	if store.schedulers != nil {
		return schedulerRunChangeScopeHash(store.schedulers)
	}
	return schedulerRunChangeScopeHash([]domain.ProjectSchedulerRecord{store.scheduler})
}

func TestStreamSchedulerRunsIncrementalResumesFromAnyFrame(t *testing.T) {
	store, client := newSchedulerRunChangeFixture(t)
	start := encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", ScopeHash: fixtureScopeHash(store), ChangeSeq: 1})
	all := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: start, BatchSize: 1})
	if all.err != nil || len(all.runIDs) != 3 || all.runIDs[0] != "run-2" || all.runIDs[1] != "run-3" || all.runIDs[2] != "run-1" {
		t.Fatalf("incremental runs = %v err=%v, want oldest change first [run-2 run-3 run-1]", all.runIDs, all.err)
	}
	for _, frame := range all.frames {
		if frame.GetChangeCursor() == "" {
			t.Fatalf("incremental frame without change cursor: %+v", frame)
		}
	}
	// Resuming from the first frame returns exactly what came after it.
	resumed := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: all.frames[0].GetChangeCursor()})
	if resumed.err != nil || len(resumed.runIDs) != 2 || resumed.runIDs[0] != "run-3" || resumed.runIDs[1] != "run-1" {
		t.Fatalf("resumed runs = %v err=%v, want [run-3 run-1]", resumed.runIDs, resumed.err)
	}
}

func TestStreamSchedulerRunsIncrementalLimitTruncatesAndResumes(t *testing.T) {
	store, client := newSchedulerRunChangeFixture(t)
	// Other projects may have advanced the global counter beyond our rows.
	store.currentChangeSeq = 9
	start := encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", ScopeHash: fixtureScopeHash(store), ChangeSeq: 1})
	first := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: start, Limit: 2})
	if first.err != nil || len(first.runIDs) != 2 || !first.last().GetComplete() || !first.last().GetTruncated() {
		t.Fatalf("limited incremental read = %+v err=%v", first.runIDs, first.err)
	}
	cursor, err := decodeSchedulerRunChangeCursor(first.last().GetChangeCursor())
	if err != nil || cursor.ChangeSeq != 3 {
		t.Fatalf("truncated cursor = %+v err=%v, want last returned sequence 3", cursor, err)
	}
	rest := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: first.last().GetChangeCursor()})
	if rest.err != nil || len(rest.runIDs) != 1 || rest.runIDs[0] != "run-1" || rest.last().GetTruncated() {
		t.Fatalf("rest after truncation = %+v err=%v, want [run-1]", rest.runIDs, rest.err)
	}
}

func TestStreamSchedulerRunsIncrementalKeepsTriggerSelection(t *testing.T) {
	store, client := newSchedulerRunChangeFixture(t)
	start := encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", TriggerID: "trigger-1", ScopeHash: fixtureScopeHash(store)})
	got := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: start, TriggerId: "trigger-1"})
	if got.err != nil || len(got.runIDs) != 2 || got.runIDs[0] != "run-3" || got.runIDs[1] != "run-1" {
		t.Fatalf("trigger-1 changes = %v err=%v, want [run-3 run-1]", got.runIDs, got.err)
	}
}

func TestStreamSchedulerRunsRejectsUnusableChangeCursor(t *testing.T) {
	store, client := newSchedulerRunChangeFixture(t)
	scopeHash := fixtureScopeHash(store)
	valid := encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", ScopeHash: scopeHash, ChangeSeq: 1})
	rawCursor := func(payload string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(payload))
	}
	for _, tc := range []struct {
		name string
		req  *agentcomposev2.StreamSchedulerRunsRequest
		code connect.Code
	}{
		{name: "malformed", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: "not-a-cursor"}, code: connect.CodeInvalidArgument},
		{name: "unknown version", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: rawCursor(`{"v":2,"project_id":"project-1","scope_hash":"abc","change_seq":1}`)}, code: connect.CodeInvalidArgument},
		{name: "negative change sequence", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: rawCursor(`{"v":1,"project_id":"project-1","scope_hash":"abc","change_seq":-1}`)}, code: connect.CodeInvalidArgument},
		{name: "missing project id", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: rawCursor(`{"v":1,"project_id":"","scope_hash":"abc","change_seq":1}`)}, code: connect.CodeInvalidArgument},
		{name: "missing scope hash", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: rawCursor(`{"v":1,"project_id":"project-1","change_seq":1}`)}, code: connect.CodeInvalidArgument},
		{name: "combined with status", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: valid, Status: agentcomposev2.SchedulerRunStatus_SCHEDULER_RUN_STATUS_RUNNING}, code: connect.CodeInvalidArgument},
		{name: "different agent selection", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: valid, AgentName: "worker"}, code: connect.CodeInvalidArgument},
		{name: "different trigger selection", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: valid, TriggerId: "trigger-1"}, code: connect.CodeInvalidArgument},
		{name: "another project", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-other", ScopeHash: scopeHash, ChangeSeq: 1})}, code: connect.CodeFailedPrecondition},
		{name: "changed scheduler definitions", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", ScopeHash: "stale-scope-hash", ChangeSeq: 1})}, code: connect.CodeFailedPrecondition},
		{name: "beyond change history", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", ScopeHash: scopeHash, ChangeSeq: 99})}, code: connect.CodeFailedPrecondition},
		{
			name: "missing project returns not found before cursor precondition",
			req: &agentcomposev2.StreamSchedulerRunsRequest{
				Project:      &agentcomposev2.ProjectRef{Selector: &agentcomposev2.ProjectRef_ProjectId{ProjectId: "missing-project"}},
				ChangedAfter: encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", ScopeHash: scopeHash, ChangeSeq: 99}),
			},
			code: connect.CodeNotFound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := streamSchedulerRuns(t, client, tc.req)
			var connectErr *connect.Error
			if !errors.As(got.err, &connectErr) || connectErr.Code() != tc.code {
				t.Fatalf("err = %v, want %v", got.err, tc.code)
			}
		})
	}
}

func TestStreamSchedulerRunsWithoutChangeTrackingKeepsFullScan(t *testing.T) {
	store, _, handler := newSchedulerRunHandlerFixture()
	store.runs = []domain.SchedulerRunSummary{{ID: "run-1", SchedulerID: store.scheduler.ID, TriggerID: "trigger-1", Status: domain.SchedulerRunStatusSucceeded, StartedAt: time.Unix(500, 0).UTC()}}
	client, closeServer := schedulerStreamTestClient(t, handler)
	defer closeServer()
	got := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{})
	if got.err != nil || len(got.runIDs) != 1 || got.last().GetChangeCursor() != "" {
		t.Fatalf("full scan without change tracking = %+v err=%v", got.runIDs, got.err)
	}
}

func TestStreamSchedulerRunsStatusFilteredScanReturnsNoChangeCursor(t *testing.T) {
	for _, status := range []agentcomposev2.SchedulerRunStatus{
		agentcomposev2.SchedulerRunStatus_SCHEDULER_RUN_STATUS_SUCCEEDED,
		agentcomposev2.SchedulerRunStatus_SCHEDULER_RUN_STATUS_RUNNING,
		agentcomposev2.SchedulerRunStatus_SCHEDULER_RUN_STATUS_FAILED,
	} {
		t.Run(status.String(), func(t *testing.T) {
			_, client := newSchedulerRunChangeFixture(t)
			got := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{Status: status, BatchSize: 1})
			if got.err != nil || !got.last().GetComplete() || got.last().GetTruncated() {
				t.Fatalf("filtered scan = %+v err=%v", got.last(), got.err)
			}
			for _, frame := range got.frames {
				if frame.GetChangeCursor() != "" {
					t.Fatalf("filtered scan returned an incremental cursor: %+v", frame)
				}
			}
		})
	}
}

func TestStreamSchedulerRunsIncrementalDefersConcurrentUpdates(t *testing.T) {
	store, client := newSchedulerRunChangeFixture(t)
	calls := 0
	store.beforeList = func() {
		calls++
		if calls != 2 {
			return
		}
		// Rewrite both an already-emitted row and a not-yet-emitted row.
		// These changes and a new row all belong to the next scan.
		store.runs[1].ChangeSeq = 5
		store.runs[0].ChangeSeq = 6
		store.runs = append(store.runs, domain.SchedulerRunSummary{ID: "run-4", SchedulerID: store.scheduler.ID, TriggerID: "trigger-1", ChangeSeq: 7})
		store.currentChangeSeq = 7
	}
	start := encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", ScopeHash: fixtureScopeHash(store), ChangeSeq: 1})
	first := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: start, BatchSize: 1})
	if first.err != nil || !slices.Equal(first.runIDs, []string{"run-2", "run-1"}) || !first.last().GetComplete() || first.last().GetTruncated() {
		t.Fatalf("bounded scan = %v final=%+v err=%v", first.runIDs, first.last(), first.err)
	}
	cursor, err := decodeSchedulerRunChangeCursor(first.last().GetChangeCursor())
	if err != nil || cursor.ChangeSeq != 4 {
		t.Fatalf("completion cursor = %+v err=%v, want bound 4", cursor, err)
	}
	next := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: first.last().GetChangeCursor(), BatchSize: 1})
	if next.err != nil || !slices.Equal(next.runIDs, []string{"run-2", "run-3", "run-4"}) {
		t.Fatalf("next scan = %v err=%v, want all deferred changes", next.runIDs, next.err)
	}
	resumed := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: first.frames[0].GetChangeCursor()})
	if resumed.err != nil || !slices.Equal(resumed.runIDs, []string{"run-1", "run-2", "run-3", "run-4"}) {
		t.Fatalf("resume from data frame = %v err=%v", resumed.runIDs, resumed.err)
	}
}

func TestStreamSchedulerRunsIncrementalCompletionAdvancesToBound(t *testing.T) {
	store, client := newSchedulerRunChangeFixture(t)
	// No rows match this trigger, but the completed scan still covers the bound.
	start := encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", TriggerID: "missing", ScopeHash: fixtureScopeHash(store), ChangeSeq: 1})
	got := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: start, TriggerId: "missing"})
	if got.err != nil || len(got.runIDs) != 0 || !got.last().GetComplete() || got.last().GetTruncated() {
		t.Fatalf("empty scan = %+v err=%v", got.last(), got.err)
	}
	cursor, err := decodeSchedulerRunChangeCursor(got.last().GetChangeCursor())
	if err != nil || cursor.ChangeSeq != 4 {
		t.Fatalf("empty completion cursor = %+v err=%v, want 4", cursor, err)
	}
}

func TestStreamSchedulerRunsIncrementalZeroBoundDefersFirstWrite(t *testing.T) {
	store, client := newSchedulerRunChangeFixture(t)
	store.runs, store.currentChangeSeq = nil, 0
	store.beforeList = func() {
		if store.currentChangeSeq != 0 {
			return
		}
		store.runs = []domain.SchedulerRunSummary{{ID: "first-run", SchedulerID: store.scheduler.ID, TriggerID: "trigger-1", ChangeSeq: 1}}
		store.currentChangeSeq = 1
	}
	start := encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", ScopeHash: fixtureScopeHash(store)})
	first := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: start})
	if first.err != nil || len(first.runIDs) != 0 || first.last().GetChangeCursor() != start || !first.last().GetComplete() {
		t.Fatalf("zero-bound scan = %v final=%+v err=%v", first.runIDs, first.last(), first.err)
	}
	next := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: first.last().GetChangeCursor()})
	if next.err != nil || !slices.Equal(next.runIDs, []string{"first-run"}) {
		t.Fatalf("next scan = %v err=%v", next.runIDs, next.err)
	}
}

func TestStreamSchedulerRunsCapturesChangeBoundBeforeResolvingSchedulers(t *testing.T) {
	for _, tc := range []struct {
		name            string
		incremental     bool
		addNewScheduler bool
		wantFirst       []string
		wantNextPrecond bool
		wantNextRunIDs  []string
	}{
		{
			name:            "full scan with concurrent new scheduler",
			addNewScheduler: true,
			wantFirst:       []string{"run-3", "run-2", "run-1"},
			wantNextPrecond: true,
		},
		{
			name:            "incremental scan with concurrent new scheduler",
			incremental:     true,
			addNewScheduler: true,
			wantFirst:       nil,
			wantNextPrecond: true,
		},
		{
			name:           "incremental scan with concurrent run on existing scheduler",
			incremental:    true,
			wantFirst:      nil,
			wantNextRunIDs: []string{"run-concurrent"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, client := newSchedulerRunChangeFixture(t)
			fired := false
			store.onListSchedulers = func() {
				if fired {
					return
				}
				fired = true
				schedulerID := store.scheduler.ID
				runID := "run-concurrent"
				if tc.addNewScheduler {
					newScheduler := domain.ProjectSchedulerRecord{
						ID: "scheduler-2", ProjectID: store.project.ID, SchedulerID: "scheduler-2",
						AgentName: "reviewer", Revision: store.project.CurrentRevision, Enabled: true, SpecJSON: `{}`,
					}
					store.schedulers = []domain.ProjectSchedulerRecord{store.scheduler, newScheduler}
					schedulerID = newScheduler.ID
					runID = "run-added-scheduler"
				}
				store.runs = append(store.runs, domain.SchedulerRunSummary{
					ID: runID, SchedulerID: schedulerID, TriggerID: "trigger-new",
					Status: domain.SchedulerRunStatusRunning, StartedAt: time.Unix(600, 0).UTC(), ChangeSeq: 5,
				})
				store.currentChangeSeq = 5
			}
			req := &agentcomposev2.StreamSchedulerRunsRequest{}
			if tc.incremental {
				req.ChangedAfter = encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{
					ProjectID: "project-1", ScopeHash: fixtureScopeHash(store), ChangeSeq: 4,
				})
			}
			first := streamSchedulerRuns(t, client, req)
			if first.err != nil || !slices.Equal(first.runIDs, tc.wantFirst) || !first.last().GetComplete() || first.last().GetTruncated() {
				t.Fatalf("first scan = %v final=%+v err=%v", first.runIDs, first.last(), first.err)
			}
			cursor, err := decodeSchedulerRunChangeCursor(first.last().GetChangeCursor())
			if err != nil || cursor.ChangeSeq != 4 {
				t.Fatalf("first cursor = %+v err=%v, want bound 4 captured before scheduler lookup", cursor, err)
			}
			next := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: first.last().GetChangeCursor()})
			if tc.wantNextPrecond {
				var connectErr *connect.Error
				if !errors.As(next.err, &connectErr) || connectErr.Code() != connect.CodeFailedPrecondition {
					t.Fatalf("next scan after new scheduler err = %v, want failed_precondition", next.err)
				}
				rescan := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{})
				if rescan.err != nil || !slices.Contains(rescan.runIDs, "run-added-scheduler") {
					t.Fatalf("full rescan = %v err=%v, want run-added-scheduler", rescan.runIDs, rescan.err)
				}
				return
			}
			if next.err != nil || !slices.Equal(next.runIDs, tc.wantNextRunIDs) {
				t.Fatalf("next scan = %v err=%v, want %v", next.runIDs, next.err, tc.wantNextRunIDs)
			}
		})
	}
}

func TestSchedulerRunChangeScopeHashTracksOnlyReturnedMetadata(t *testing.T) {
	base := domain.ProjectSchedulerRecord{
		ID:          "scheduler-1",
		ProjectID:   "project-1",
		SchedulerID: "scheduler-1",
		AgentName:   "worker",
		SpecJSON: `{
			"enabled": true,
			"sandbox_policy": "sticky",
			"concurrency_policy": "skip",
			"run_timeout": "30m",
			"script": "run('v1')",
			"triggers": [
				{"name": "daily", "kind": "event", "event": {"topic": "v1.tick"}},
				{"name": "weekly", "kind": "event", "event": {"topic": "v1.weekly"}}
			]
		}`,
	}
	baseHash := schedulerRunChangeScopeHash([]domain.ProjectSchedulerRecord{base})

	// Changing script, policies, timeout, enabled, trigger topic, or trigger
	// declaration order does not alter any field StreamSchedulerRuns returns.
	nonBreaking := base
	nonBreaking.SpecJSON = `{
		"enabled": false,
		"sandbox_policy": "new",
		"concurrency_policy": "queue",
		"run_timeout": "2h",
		"script": "run('v2')",
		"triggers": [
			{"name": "weekly", "kind": "event", "event": {"topic": "v2.weekly"}},
			{"name": "daily", "kind": "event", "event": {"topic": "v2.tick"}}
		]
	}`
	if got := schedulerRunChangeScopeHash([]domain.ProjectSchedulerRecord{nonBreaking}); got != baseHash {
		t.Fatalf("non-breaking scheduler spec edit changed scope_hash: got %q, want %q", got, baseHash)
	}

	// Renaming a trigger changes declared trigger_name and must invalidate the cursor.
	renamedTrigger := base
	renamedTrigger.SpecJSON = `{
		"enabled": true,
		"script": "run('v1')",
		"triggers": [
			{"name": "morning", "kind": "event", "event": {"topic": "v1.tick"}},
			{"name": "weekly", "kind": "event", "event": {"topic": "v1.weekly"}}
		]
	}`
	if got := schedulerRunChangeScopeHash([]domain.ProjectSchedulerRecord{renamedTrigger}); got == baseHash {
		t.Fatalf("trigger rename kept scope_hash %q unchanged", got)
	}

	// Adding a scheduler changes the selection set and must invalidate the cursor.
	second := domain.ProjectSchedulerRecord{
		ID: "scheduler-2", ProjectID: "project-1", SchedulerID: "scheduler-2", AgentName: "reviewer", SpecJSON: `{}`,
	}
	if got := schedulerRunChangeScopeHash([]domain.ProjectSchedulerRecord{base, second}); got == baseHash {
		t.Fatalf("adding scheduler kept scope_hash %q unchanged", got)
	}
}
