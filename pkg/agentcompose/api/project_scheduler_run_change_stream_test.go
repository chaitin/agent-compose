package api

import (
	"context"
	"errors"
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
}

func (s *schedulerRunChangeStoreFake) CurrentSchedulerRunChangeSeq(context.Context) (int64, error) {
	return s.currentChangeSeq, nil
}

func (s *schedulerRunChangeStoreFake) ListSchedulerRunsChangedAfter(_ context.Context, filter schedulers.SchedulerRunChangeFilter) ([]domain.SchedulerRunSummary, error) {
	var out []domain.SchedulerRunSummary
	for _, run := range s.runs {
		if run.ChangeSeq > filter.AfterChangeSeq && (filter.TriggerID == "" || run.TriggerID == filter.TriggerID) {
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
	req.Project = &agentcomposev2.ProjectRef{Selector: &agentcomposev2.ProjectRef_ProjectId{ProjectId: "project-1"}}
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

func TestStreamSchedulerRunsIncrementalResumesFromAnyFrame(t *testing.T) {
	_, client := newSchedulerRunChangeFixture(t)
	start := encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", ChangeSeq: 1})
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
	_, client := newSchedulerRunChangeFixture(t)
	start := encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", ChangeSeq: 1})
	first := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: start, Limit: 2})
	if first.err != nil || len(first.runIDs) != 2 || !first.last().GetComplete() || !first.last().GetTruncated() {
		t.Fatalf("limited incremental read = %+v err=%v", first.runIDs, first.err)
	}
	rest := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: first.last().GetChangeCursor()})
	if rest.err != nil || len(rest.runIDs) != 1 || rest.runIDs[0] != "run-1" || rest.last().GetTruncated() {
		t.Fatalf("rest after truncation = %+v err=%v, want [run-1]", rest.runIDs, rest.err)
	}
}

func TestStreamSchedulerRunsIncrementalKeepsTriggerSelection(t *testing.T) {
	_, client := newSchedulerRunChangeFixture(t)
	start := encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", TriggerID: "trigger-1"})
	got := streamSchedulerRuns(t, client, &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: start, TriggerId: "trigger-1"})
	if got.err != nil || len(got.runIDs) != 2 || got.runIDs[0] != "run-3" || got.runIDs[1] != "run-1" {
		t.Fatalf("trigger-1 changes = %v err=%v, want [run-3 run-1]", got.runIDs, got.err)
	}
}

func TestStreamSchedulerRunsRejectsUnusableChangeCursor(t *testing.T) {
	_, client := newSchedulerRunChangeFixture(t)
	valid := encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", ChangeSeq: 1})
	for _, tc := range []struct {
		name string
		req  *agentcomposev2.StreamSchedulerRunsRequest
		code connect.Code
	}{
		{name: "malformed", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: "not-a-cursor"}, code: connect.CodeInvalidArgument},
		{name: "combined with status", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: valid, Status: agentcomposev2.SchedulerRunStatus_SCHEDULER_RUN_STATUS_RUNNING}, code: connect.CodeInvalidArgument},
		{name: "different trigger selection", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: valid, TriggerId: "trigger-1"}, code: connect.CodeInvalidArgument},
		{name: "another project instance", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-recreated", ChangeSeq: 1})}, code: connect.CodeFailedPrecondition},
		{name: "beyond change history", req: &agentcomposev2.StreamSchedulerRunsRequest{ChangedAfter: encodeSchedulerRunChangeCursor(schedulerRunChangeCursor{ProjectID: "project-1", ChangeSeq: 99})}, code: connect.CodeFailedPrecondition},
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
