package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/samber/do/v2"

	"github.com/chaitin/agent-compose/internal/projects"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/internal/testutil"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
)

func TestIntegrationBatchGetLatestSchedulerRunsFindsRunBeyondFirstPage(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	config := &appconfig.Config{
		DataRoot:  root,
		DbAddr:    filepath.Join(root, "data.db"),
		DbTimeout: 5 * time.Second,
	}
	di := do.New()
	do.ProvideValue(di, ctx)
	do.ProvideValue(di, config)
	store, err := testutil.OpenConfigStore(t, di)
	if err != nil {
		t.Fatalf("open migrated config store: %v", err)
	}

	project, err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID:         "project-regression",
		Name:       "scheduler-run-regression",
		SourcePath: "/tmp/scheduler-run-regression",
		SourceJSON: `{"kind":"local"}`,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	revision, _, err := store.SaveProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID,
		SpecHash:  "regression-spec",
		SpecJSON:  `{"name":"scheduler-run-regression","agents":[{"name":"reviewer","enabled":true,"scheduler":{"enabled":true,"sandbox_policy":"sticky","concurrency_policy":"skip","script":"function main() {}"}}]}`,
	})
	if err != nil {
		t.Fatalf("create project revision: %v", err)
	}
	const (
		schedulerID = "scheduler-regression"
		agentName   = "reviewer"
		targetRunID = "run-target-beyond-500"
		targetID    = "sandbox-target"
		missingID   = "sandbox-missing"
	)
	if _, err := store.UpsertProjectAgent(ctx, domain.ProjectAgentRecord{
		ProjectID:        project.ID,
		AgentName:        agentName,
		Revision:         revision.Revision,
		SchedulerEnabled: true,
		SpecJSON:         `{"name":"reviewer"}`,
	}); err != nil {
		t.Fatalf("create project agent: %v", err)
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: schedulerID, ProjectID: project.ID, SchedulerID: schedulerID, AgentName: agentName,
		Revision: revision.Revision, Enabled: true, TriggerCount: 1, SpecJSON: `{"id":"scheduler-regression"}`,
	}); err != nil {
		t.Fatalf("create project scheduler: %v", err)
	}

	startedAt := time.UnixMilli(1_720_000_000_000).UTC()
	if err := store.CreateSchedulerRun(ctx, domain.SchedulerRunSummary{
		ID: targetRunID, SchedulerID: schedulerID, TriggerID: "trigger-regression",
		Status: domain.SchedulerRunStatusSucceeded, StartedAt: startedAt,
	}); err != nil {
		t.Fatalf("create target scheduler run: %v", err)
	}
	if err := store.AddSchedulerEvent(ctx, domain.SchedulerEvent{
		ID: "event-target", SchedulerID: schedulerID, RunID: targetRunID,
		TriggerID: "trigger-regression", Type: "scheduler.agent.completed",
		LinkedSandboxID: targetID, CreatedAt: startedAt,
	}); err != nil {
		t.Fatalf("link target scheduler run to sandbox: %v", err)
	}
	for index := 0; index < 501; index++ {
		runID := fmt.Sprintf("run-newer-%03d", index)
		if err := store.CreateSchedulerRun(ctx, domain.SchedulerRunSummary{
			ID: runID, SchedulerID: schedulerID, TriggerID: "trigger-regression",
			Status: domain.SchedulerRunStatusSucceeded, StartedAt: startedAt.Add(time.Duration(index+1) * time.Second),
		}); err != nil {
			t.Fatalf("create newer scheduler run %s: %v", runID, err)
		}
	}

	handler := NewProjectHandler(nil, store, nil)
	mux := http.NewServeMux()
	path, connectHandler := agentcomposev2connect.NewProjectServiceHandler(handler, ErrorContractHandlerOptions()...)
	mux.Handle(path, connectHandler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client := agentcomposev2connect.NewProjectServiceClient(server.Client(), server.URL)
	projectRef := &agentcomposev2.ProjectRef{Selector: &agentcomposev2.ProjectRef_ProjectId{ProjectId: project.ID}}

	page, err := client.ListSchedulerRuns(ctx, connect.NewRequest(&agentcomposev2.ListSchedulerRunsRequest{
		Project: projectRef,
		Limit:   500,
	}))
	if err != nil {
		t.Fatalf("list first 500 scheduler runs: %v", err)
	}
	const totalRuns = 502
	if len(page.Msg.GetRuns()) != 500 || page.Msg.GetTotal() != totalRuns {
		t.Fatalf("first page has %d runs and total %d, want 500 runs and total %d", len(page.Msg.GetRuns()), page.Msg.GetTotal(), totalRuns)
	}
	for _, run := range page.Msg.GetRuns() {
		if run.GetRunId() == targetRunID {
			t.Fatalf("target run %q unexpectedly appeared in first 500 runs", targetRunID)
		}
	}

	batch, err := client.BatchGetLatestSchedulerRuns(ctx, connect.NewRequest(&agentcomposev2.BatchGetLatestSchedulerRunsRequest{
		Project:    projectRef,
		SandboxIds: []string{missingID, targetID, targetID},
	}))
	if err != nil {
		t.Fatalf("batch get latest scheduler runs: %v", err)
	}
	results := batch.Msg.GetResults()
	if len(results) != 2 {
		t.Fatalf("batch results count = %d, want 2 distinct sandbox results", len(results))
	}
	if results[0].GetSandboxId() != missingID || results[0].GetRun() != nil {
		t.Fatalf("first batch result = %#v, want ordered missing sandbox result", results[0])
	}
	target := results[1]
	if target.GetSandboxId() != targetID || target.GetRun().GetRunId() != targetRunID {
		t.Fatalf("target batch result = %#v, want sandbox %q run %q", target, targetID, targetRunID)
	}
	if target.GetRun().GetProjectId() != project.ID || target.GetRun().GetSchedulerId() != schedulerID || target.GetRun().GetAgentName() != agentName {
		t.Fatalf("target scheduler identity = %#v", target.GetRun())
	}
}

func TestIntegrationStreamSchedulerRunsChangeCursor(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	config := &appconfig.Config{
		DataRoot:  root,
		DbAddr:    filepath.Join(root, "data.db"),
		DbTimeout: 5 * time.Second,
	}
	di := do.New()
	do.ProvideValue(di, ctx)
	do.ProvideValue(di, config)
	store, err := testutil.OpenConfigStore(t, di)
	if err != nil {
		t.Fatalf("open migrated config store: %v", err)
	}

	project, err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID:         "project-stream-change",
		Name:       "stream-change",
		SourcePath: "/tmp/stream-change",
		SourceJSON: `{"kind":"local"}`,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	revision, _, err := store.SaveProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID,
		SpecHash:  "stream-change-spec",
		SpecJSON:  `{"name":"stream-change","agents":[{"name":"reviewer","enabled":true,"scheduler":{"enabled":true,"sandbox_policy":"sticky","concurrency_policy":"skip","script":"function main() {}"}}]}`,
	})
	if err != nil {
		t.Fatalf("create project revision: %v", err)
	}
	const (
		schedulerID = "scheduler-stream-change"
		agentName   = "reviewer"
		triggerID   = "trigger-change"
	)
	if _, err := store.UpsertProjectAgent(ctx, domain.ProjectAgentRecord{
		ProjectID: project.ID, AgentName: agentName, Revision: revision.Revision,
		SchedulerEnabled: true, SpecJSON: `{"name":"reviewer"}`,
	}); err != nil {
		t.Fatalf("create project agent: %v", err)
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: schedulerID, ProjectID: project.ID, SchedulerID: schedulerID, AgentName: agentName,
		Revision: revision.Revision, Enabled: true, TriggerCount: 1, SpecJSON: `{"id":"scheduler-stream-change"}`,
	}); err != nil {
		t.Fatalf("create project scheduler: %v", err)
	}

	startedAt := time.UnixMilli(1_720_000_000_000).UTC()
	run1 := domain.SchedulerRunSummary{
		ID: "run-1", SchedulerID: schedulerID, TriggerID: triggerID,
		Status: domain.SchedulerRunStatusRunning, StartedAt: startedAt,
	}
	if err := store.CreateSchedulerRun(ctx, run1); err != nil {
		t.Fatalf("create run-1: %v", err)
	}

	client, closeServer := schedulerStreamTestClient(t, NewProjectHandler(nil, store, nil))
	defer closeServer()
	projectRef := &agentcomposev2.ProjectRef{Selector: &agentcomposev2.ProjectRef_ProjectId{ProjectId: project.ID}}
	collect := func(changedAfter string) ([]*agentcomposev2.SchedulerRun, []*agentcomposev2.StreamSchedulerRunsResponse) {
		t.Helper()
		stream, err := client.StreamSchedulerRuns(ctx, connect.NewRequest(&agentcomposev2.StreamSchedulerRunsRequest{
			Project:      projectRef,
			ChangedAfter: changedAfter,
		}))
		if err != nil {
			t.Fatalf("StreamSchedulerRuns(changed_after=%q): %v", changedAfter, err)
		}
		var runs []*agentcomposev2.SchedulerRun
		var frames []*agentcomposev2.StreamSchedulerRunsResponse
		for stream.Receive() {
			frame := stream.Msg()
			frames = append(frames, frame)
			runs = append(runs, frame.GetRuns()...)
		}
		if err := stream.Err(); err != nil {
			t.Fatalf("StreamSchedulerRuns receive(changed_after=%q): %v", changedAfter, err)
		}
		if len(frames) == 0 || !frames[len(frames)-1].GetComplete() || frames[len(frames)-1].GetTruncated() {
			t.Fatalf("unexpected stream frames = %+v", frames)
		}
		return runs, frames
	}

	fullRuns, fullFrames := collect("")
	fullCursor := fullFrames[len(fullFrames)-1].GetChangeCursor()
	if len(fullRuns) != 1 || fullRuns[0].GetRunId() != "run-1" || fullCursor == "" {
		t.Fatalf("full scan runs=%v cursor=%q, want [run-1] with cursor", fullRuns, fullCursor)
	}

	emptyRuns, emptyFrames := collect(fullCursor)
	if len(emptyRuns) != 0 || emptyFrames[len(emptyFrames)-1].GetCheckpoint() != "" || emptyFrames[len(emptyFrames)-1].GetChangeCursor() != fullCursor {
		t.Fatalf("empty incremental scan runs=%v final=%+v", emptyRuns, emptyFrames[len(emptyFrames)-1])
	}

	// Linking a sandbox to run-1 must advance change_seq and re-emit run-1 with sandbox_ids.
	if err := store.AddSchedulerEvent(ctx, domain.SchedulerEvent{
		ID: "event-link-1", SchedulerID: schedulerID, RunID: "run-1", TriggerID: triggerID,
		Type: "scheduler.agent.started", LinkedSandboxID: "sandbox-1", CreatedAt: startedAt.Add(time.Second),
	}); err != nil {
		t.Fatalf("link sandbox-1: %v", err)
	}
	linkedRuns, linkedFrames := collect(fullCursor)
	linkedCursor := linkedFrames[len(linkedFrames)-1].GetChangeCursor()
	if len(linkedRuns) != 1 || linkedRuns[0].GetRunId() != "run-1" || !slices.Equal(linkedRuns[0].GetSandboxIds(), []string{"sandbox-1"}) {
		t.Fatalf("sandbox-linked incremental runs = %+v, want run-1 with [sandbox-1]", linkedRuns)
	}
	if linkedCursor == fullCursor || linkedFrames[len(linkedFrames)-1].GetCheckpoint() != "" {
		t.Fatalf("linked incremental final frame = %+v, want advanced cursor and empty checkpoint", linkedFrames[len(linkedFrames)-1])
	}

	// Repeating the same sandbox link must not trigger another incremental change.
	if err := store.AddSchedulerEvent(ctx, domain.SchedulerEvent{
		ID: "event-link-repeat", SchedulerID: schedulerID, RunID: "run-1", TriggerID: triggerID,
		Type: "scheduler.agent.completed", LinkedSandboxID: "sandbox-1", CreatedAt: startedAt.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("repeat sandbox-1 link: %v", err)
	}
	repeatRuns, repeatFrames := collect(linkedCursor)
	if len(repeatRuns) != 0 || repeatFrames[len(repeatFrames)-1].GetChangeCursor() != linkedCursor {
		t.Fatalf("repeated sandbox link incremental runs=%v final=%+v, want no change", repeatRuns, repeatFrames[len(repeatFrames)-1])
	}

	// Creating run-2 then completing run-1 must emit [run-2, run-1] in change order.
	if err := store.CreateSchedulerRun(ctx, domain.SchedulerRunSummary{
		ID: "run-2", SchedulerID: schedulerID, TriggerID: triggerID,
		Status: domain.SchedulerRunStatusRunning, StartedAt: startedAt.Add(3 * time.Second),
	}); err != nil {
		t.Fatalf("create run-2: %v", err)
	}
	run1.Status = domain.SchedulerRunStatusSucceeded
	run1.CompletedAt = startedAt.Add(4 * time.Second)
	if err := store.UpdateSchedulerRun(ctx, run1); err != nil {
		t.Fatalf("update run-1: %v", err)
	}
	updatedRuns, _ := collect(linkedCursor)
	if len(updatedRuns) != 2 || updatedRuns[0].GetRunId() != "run-2" || updatedRuns[1].GetRunId() != "run-1" {
		t.Fatalf("updated incremental runs = %+v, want [run-2 run-1]", updatedRuns)
	}
	if updatedRuns[1].GetStatus() != agentcomposev2.SchedulerRunStatus_SCHEDULER_RUN_STATUS_SUCCEEDED || !slices.Equal(updatedRuns[1].GetSandboxIds(), []string{"sandbox-1"}) {
		t.Fatalf("updated run-1 = %+v, want succeeded with [sandbox-1]", updatedRuns[1])
	}
}

func TestIntegrationStreamSchedulerRunsChangeCursorLifecycle(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	di := do.New()
	do.ProvideValue(di, ctx)
	do.ProvideValue(di, &appconfig.Config{
		DataRoot:  root,
		DbAddr:    filepath.Join(root, "data.db"),
		DbTimeout: 5 * time.Second,
	})
	store, err := testutil.OpenConfigStore(t, di)
	if err != nil {
		t.Fatalf("open migrated config store: %v", err)
	}

	projectID, err := projects.StableProjectID("lifecycle-proj", "")
	if err != nil {
		t.Fatalf("stable project id: %v", err)
	}
	project, err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID: projectID, Name: "lifecycle-proj", SourcePath: "/tmp/lifecycle-proj", SourceJSON: `{"kind":"local"}`,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	rev1, _, err := store.SaveProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "rev-1", SpecJSON: `{"name":"lifecycle-proj"}`,
	})
	if err != nil {
		t.Fatalf("save rev1: %v", err)
	}
	const (
		schedA = "scheduler-a"
		schedB = "scheduler-b"
	)
	triggerDailyID, err := projects.StableSchedulerTriggerID(project.ID, "agent-a", "", "daily", 0)
	if err != nil {
		t.Fatalf("stable trigger id: %v", err)
	}
	specDaily := `{"enabled":true,"triggers":[{"name":"daily","kind":"event","event":{"topic":"daily.tick"}}]}`
	specMorning := `{"enabled":true,"triggers":[{"name":"morning","kind":"event","event":{"topic":"daily.tick"}}]}`
	for _, agent := range []string{"agent-a", "agent-b"} {
		if _, err := store.UpsertProjectAgent(ctx, domain.ProjectAgentRecord{
			ProjectID: project.ID, AgentName: agent, Revision: rev1.Revision, SchedulerEnabled: true, SpecJSON: `{}`,
		}); err != nil {
			t.Fatalf("upsert agent %s: %v", agent, err)
		}
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: schedA, ProjectID: project.ID, SchedulerID: schedA, AgentName: "agent-a",
		Revision: rev1.Revision, Enabled: true, TriggerCount: 1, SpecJSON: specDaily,
	}); err != nil {
		t.Fatalf("upsert schedA: %v", err)
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: schedB, ProjectID: project.ID, SchedulerID: schedB, AgentName: "agent-b",
		Revision: rev1.Revision, Enabled: true, TriggerCount: 1, SpecJSON: `{"enabled":true}`,
	}); err != nil {
		t.Fatalf("upsert schedB: %v", err)
	}

	startedAt := time.UnixMilli(1_720_000_000_000).UTC()
	for _, run := range []domain.SchedulerRunSummary{
		{ID: "run-a", SchedulerID: schedA, TriggerID: triggerDailyID, Status: domain.SchedulerRunStatusSucceeded, StartedAt: startedAt},
		{ID: "run-b", SchedulerID: schedB, TriggerID: "trigger-b", Status: domain.SchedulerRunStatusSucceeded, StartedAt: startedAt.Add(time.Second)},
	} {
		if err := store.CreateSchedulerRun(ctx, run); err != nil {
			t.Fatalf("create %s: %v", run.ID, err)
		}
	}

	client, closeServer := schedulerStreamTestClient(t, NewProjectHandler(nil, store, nil))
	defer closeServer()
	projectRef := &agentcomposev2.ProjectRef{Selector: &agentcomposev2.ProjectRef_ProjectId{ProjectId: project.ID}}
	runScan := func(changedAfter string) ([]*agentcomposev2.SchedulerRun, string, error) {
		stream, err := client.StreamSchedulerRuns(ctx, connect.NewRequest(&agentcomposev2.StreamSchedulerRunsRequest{
			Project: projectRef, ChangedAfter: changedAfter,
		}))
		if err != nil {
			return nil, "", err
		}
		var runs []*agentcomposev2.SchedulerRun
		var lastCursor string
		for stream.Receive() {
			frame := stream.Msg()
			runs = append(runs, frame.GetRuns()...)
			lastCursor = frame.GetChangeCursor()
		}
		return runs, lastCursor, stream.Err()
	}
	assertCode := func(err error, want connect.Code) {
		t.Helper()
		var connectErr *connect.Error
		if !errors.As(err, &connectErr) || connectErr.Code() != want {
			t.Fatalf("err = %v, want %v", err, want)
		}
	}

	// 1. Initial full scan returns both schedulers and trigger_name "daily".
	fullRuns, cursor, err := runScan("")
	if err != nil || len(fullRuns) != 2 || cursor == "" {
		t.Fatalf("initial full scan runs=%v cursor=%q err=%v", fullRuns, cursor, err)
	}
	for _, run := range fullRuns {
		if run.GetRunId() == "run-a" && run.GetTriggerName() != "daily" {
			t.Fatalf("run-a trigger_name = %q, want daily", run.GetTriggerName())
		}
	}

	// 2. Pausing/resuming a scheduler does not change the definition fingerprint.
	if _, err := store.SetProjectSchedulerEnabled(ctx, project.ID, schedA, false); err != nil {
		t.Fatalf("disable schedA: %v", err)
	}
	if runs, _, err := runScan(cursor); err != nil || len(runs) != 0 {
		t.Fatalf("incremental after toggle enabled = %v err=%v, want empty and valid cursor", runs, err)
	}

	// 3. Pruning a run is not emitted incrementally; full scan reconciles it away.
	if _, err := store.DeleteSchedulerRunPruneData(ctx, []schedulers.SchedulerRunKey{{SchedulerID: schedB, RunID: "run-b"}}); err != nil {
		t.Fatalf("prune run-b: %v", err)
	}
	if runs, nextCursor, err := runScan(cursor); err != nil || len(runs) != 0 || nextCursor != cursor {
		t.Fatalf("incremental after prune runs=%v cursor=%q err=%v, want empty", runs, nextCursor, err)
	}
	afterPrune, cursor, err := runScan("")
	if err != nil || len(afterPrune) != 1 || afterPrune[0].GetRunId() != "run-a" {
		t.Fatalf("full scan after prune = %+v err=%v, want only [run-a]", afterPrune, err)
	}

	// 4. Soft-removing and re-applying the same project (reusing StableProjectID
	// and unchanged scheduler definitions) returns NotFound while removed, then
	// keeps the cursor usable after reactivation.
	if _, err := store.MarkProjectRemoved(ctx, project.ID); err != nil {
		t.Fatalf("mark project removed: %v", err)
	}
	_, _, err = runScan(cursor)
	assertCode(err, connect.CodeNotFound)
	if _, err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID: project.ID, Name: project.Name, SourcePath: project.SourcePath, SourceJSON: project.SourceJSON, CurrentRevision: rev1.Revision,
	}); err != nil {
		t.Fatalf("reactivate project: %v", err)
	}
	if err := store.CreateSchedulerRun(ctx, domain.SchedulerRunSummary{
		ID: "run-after-reactivate", SchedulerID: schedA, TriggerID: triggerDailyID,
		Status: domain.SchedulerRunStatusRunning, StartedAt: startedAt.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("create run after reactivate: %v", err)
	}
	reactivatedRuns, cursor, err := runScan(cursor)
	if err != nil || len(reactivatedRuns) != 1 || reactivatedRuns[0].GetRunId() != "run-after-reactivate" {
		t.Fatalf("incremental after same-id reactivate = %+v err=%v, want [run-after-reactivate]", reactivatedRuns, err)
	}

	// 5. Updating script, timeout, policies, and trigger topic in a new revision
	// does not change returned run metadata -> existing cursor stays valid.
	revScript, _, err := store.SaveProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "rev-script", SpecJSON: `{"name":"lifecycle-proj","v":"script"}`,
	})
	if err != nil {
		t.Fatalf("save revScript: %v", err)
	}
	specDailyUpdatedScript := `{"enabled":false,"sandbox_policy":"new","run_timeout":"2h","script":"run('v2')","triggers":[{"name":"daily","kind":"event","event":{"topic":"daily.tick.v2"}}]}`
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: schedA, ProjectID: project.ID, SchedulerID: schedA, AgentName: "agent-a",
		Revision: revScript.Revision, Enabled: true, TriggerCount: 1, SpecJSON: specDailyUpdatedScript,
	}); err != nil {
		t.Fatalf("update schedA script: %v", err)
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: schedB, ProjectID: project.ID, SchedulerID: schedB, AgentName: "agent-b",
		Revision: revScript.Revision, Enabled: true, TriggerCount: 1, SpecJSON: `{"enabled":true,"script":"run('v2')"}`,
	}); err != nil {
		t.Fatalf("update schedB script: %v", err)
	}
	if runs, nextCursor, err := runScan(cursor); err != nil || len(runs) != 0 || nextCursor != cursor {
		t.Fatalf("incremental after script-only revision runs=%v cursor=%q err=%v, want empty and valid cursor", runs, nextCursor, err)
	}

	// 6. Trigger rename in a new revision changes derived trigger_name -> old
	// cursor fails with FAILED_PRECONDITION; full rescan updates trigger_name.
	rev2, _, err := store.SaveProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "rev-2", SpecJSON: `{"name":"lifecycle-proj","v":2}`,
	})
	if err != nil {
		t.Fatalf("save rev2: %v", err)
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: schedA, ProjectID: project.ID, SchedulerID: schedA, AgentName: "agent-a",
		Revision: rev2.Revision, Enabled: true, TriggerCount: 1, SpecJSON: specMorning,
	}); err != nil {
		t.Fatalf("update schedA spec: %v", err)
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: schedB, ProjectID: project.ID, SchedulerID: schedB, AgentName: "agent-b",
		Revision: rev2.Revision, Enabled: true, TriggerCount: 1, SpecJSON: `{"enabled":true}`,
	}); err != nil {
		t.Fatalf("update schedB revision: %v", err)
	}
	_, _, err = runScan(cursor)
	assertCode(err, connect.CodeFailedPrecondition)
	rescanRev2, cursor, err := runScan("")
	if err != nil || len(rescanRev2) != 2 || cursor == "" {
		t.Fatalf("full rescan rev2 = %+v cursor=%q err=%v", rescanRev2, cursor, err)
	}
	for _, run := range rescanRev2 {
		if run.GetRunId() == "run-a" && run.GetTriggerName() != "" {
			t.Fatalf("run-a trigger_name after trigger rename = %q, want empty", run.GetTriggerName())
		}
	}

	// 6. Removing schedB in rev3 changes the active scheduler set -> old cursor
	// fails with FAILED_PRECONDITION and a full rescan yields a fresh cursor.
	rev3, _, err := store.SaveProjectRevision(ctx, domain.ProjectRevisionRecord{
		ProjectID: project.ID, SpecHash: "rev-3", SpecJSON: `{"name":"lifecycle-proj","v":3}`,
	})
	if err != nil {
		t.Fatalf("save rev3: %v", err)
	}
	if _, err := store.UpsertProjectScheduler(ctx, domain.ProjectSchedulerRecord{
		ID: schedA, ProjectID: project.ID, SchedulerID: schedA, AgentName: "agent-a",
		Revision: rev3.Revision, Enabled: true, TriggerCount: 1, SpecJSON: specMorning,
	}); err != nil {
		t.Fatalf("update schedA rev3: %v", err)
	}
	_, _, err = runScan(cursor)
	assertCode(err, connect.CodeFailedPrecondition)
	rescanRev3, cursor, err := runScan("")
	if err != nil || len(rescanRev3) != 2 || cursor == "" {
		t.Fatalf("full rescan rev3 = %+v cursor=%q err=%v", rescanRev3, cursor, err)
	}
	if runs, _, err := runScan(cursor); err != nil || len(runs) != 0 {
		t.Fatalf("incremental with rev3 cursor = %+v err=%v, want empty", runs, err)
	}
}
