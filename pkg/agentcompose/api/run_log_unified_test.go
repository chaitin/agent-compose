package api

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runlog"
	"github.com/chaitin/agent-compose/pkg/runs"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

func TestRunLogEntryToProtoMapsUnifiedEventVariants(t *testing.T) {
	step := 3
	maxAttempts := 5
	retryable := true

	todo := RunLogEntryToProto(runlog.Entry{
		Seq: 1, Turn: 1, Step: &step, Type: runlog.EntryTodo,
		Todo: &runlog.Todo{Items: []runlog.TodoItem{{Text: "write tests", Completed: true}}},
	})
	if todo.Step == nil || *todo.Step != 3 || todo.GetTodo() == nil || len(todo.GetTodo().GetItems()) != 1 || !todo.GetTodo().GetItems()[0].GetCompleted() {
		t.Fatalf("todo proto = %+v", todo)
	}

	retry := RunLogEntryToProto(runlog.Entry{
		Seq: 2, Turn: 1, Step: &step, Type: runlog.EntryRetry,
		Retry: &runlog.Retry{Reason: "overloaded", Attempt: 2, MaxAttempts: &maxAttempts, Message: "backing off"},
	})
	if retry.GetRetry() == nil || retry.GetRetry().GetReason() != "overloaded" || retry.GetRetry().GetAttempt() != 2 || retry.GetRetry().MaxAttempts == nil || *retry.GetRetry().MaxAttempts != 5 {
		t.Fatalf("retry proto = %+v", retry)
	}

	compaction := RunLogEntryToProto(runlog.Entry{
		Seq: 3, Turn: 1, Type: runlog.EntryCompaction, Compaction: &runlog.Compaction{Phase: "start"},
	})
	if compaction.GetCompaction() == nil || compaction.GetCompaction().GetPhase() != "start" {
		t.Fatalf("compaction proto = %+v", compaction)
	}

	raw := RunLogEntryToProto(runlog.Entry{
		Seq: 4, Turn: 1, Type: runlog.EntryRawEvent,
		RawEvent: &runlog.RawEvent{Name: "custom.event", Text: "hi", PayloadJSON: `{"kind":"custom.event"}`},
	})
	if raw.GetRawEvent() == nil || raw.GetRawEvent().GetName() != "custom.event" || raw.GetRawEvent().GetPayloadJson() != `{"kind":"custom.event"}` {
		t.Fatalf("raw proto = %+v", raw)
	}

	errEntry := RunLogEntryToProto(runlog.Entry{
		Seq: 5, Turn: 1, Step: &step, Type: runlog.EntryError, Text: "boom", Severity: "error", Code: "E_TEMP", Retryable: &retryable,
	})
	if errEntry.GetError() == nil || errEntry.GetError().Retryable == nil || !*errEntry.GetError().Retryable {
		t.Fatalf("error proto = %+v", errEntry)
	}
}

func TestRunAttachOutputToProtoMapsTurnBounds(t *testing.T) {
	proto := RunAttachOutputToProto(runs.RunAttachOutput{
		Kind:        runs.RunAttachOutputAgentTurnCompleted,
		Run:         domain.ProjectRunRecord{RunID: "run-42"},
		ResultJSON:  `{"ok":true}`,
		Turn:        2,
		StartLogSeq: 10,
		EndLogSeq:   18,
	})
	completed := proto.GetAgentTurnCompleted()
	if completed == nil {
		t.Fatalf("expected AgentTurnCompleted frame")
	}
	if completed.GetRunId() != "run-42" || completed.GetTurn() != 2 || completed.GetStartLogSeq() != 10 || completed.GetEndLogSeq() != 18 {
		t.Fatalf("completed = %+v", completed)
	}
}

func TestFollowRunLogsFiltersByTurnAndEndSeqOnRunningSession(t *testing.T) {
	logsPath := filepath.Join(t.TempDir(), "runs", "run-live", runlog.FileName)
	w, err := runlog.Open(logsPath, runlog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.AppendInitialPrompt("turn 1"); err != nil {
		t.Fatal(err)
	}
	if err := w.AppendAgentEvent([]byte(`{"kind":"text_delta","step":1,"text":"reply 1\n"}`)); err != nil {
		t.Fatal(err)
	}
	turn1End, err := w.EndTurn("stop", "reply 1\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	turn2Start, err := w.AppendUser("turn 2")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AppendAgentEvent([]byte(`{"kind":"text_delta","step":1,"text":"reply 2\n"}`)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// Keep run status RUNNING to verify bounded follow finishes without blocking.
	store := &apiProjectRunStore{
		runs: map[string]domain.ProjectRunRecord{
			"run-live": {
				RunID: "run-live", ProjectID: "proj-1", Status: domain.ProjectRunStatusRunning,
				LogFormat: runlog.FormatJSONL, LogsPath: logsPath,
			},
		},
	}
	client, closeServer := newRunHandlerTestClient(t, NewRunHandler(nil, store))
	defer closeServer()

	// Filter by turn=1 with follow=true must complete immediately once turn 1's turn_end is read.
	stream, err := client.FollowRunLogs(context.Background(), connect.NewRequest(&agentcomposev2.FollowRunLogsRequest{
		ProjectId: "proj-1", RunId: "run-live", Structured: true, Follow: true, Turn: 1,
	}))
	if err != nil {
		t.Fatalf("FollowRunLogs(turn=1): %v", err)
	}
	var entries []*agentcomposev2.RunLogEntry
	finalSeen := false
	for stream.Receive() {
		entries = append(entries, stream.Msg().GetEntries()...)
		if stream.Msg().GetIsFinal() {
			finalSeen = true
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("FollowRunLogs(turn=1) err: %v", err)
	}
	if !finalSeen || len(entries) != 3 || entries[len(entries)-1].GetSeq() != turn1End.Seq {
		t.Fatalf("turn 1 entries = %d, final=%v", len(entries), finalSeen)
	}

	// Filter by start_seq/end_seq slice.
	sliceStream, err := client.FollowRunLogs(context.Background(), connect.NewRequest(&agentcomposev2.FollowRunLogsRequest{
		ProjectId: "proj-1", RunId: "run-live", Structured: true, Follow: true, StartSeq: turn1End.Seq, EndSeq: turn2Start.Seq,
	}))
	if err != nil {
		t.Fatalf("FollowRunLogs(end_seq): %v", err)
	}
	var sliceEntries []*agentcomposev2.RunLogEntry
	for sliceStream.Receive() {
		sliceEntries = append(sliceEntries, sliceStream.Msg().GetEntries()...)
	}
	if err := sliceStream.Err(); err != nil {
		t.Fatalf("FollowRunLogs(end_seq) err: %v", err)
	}
	if len(sliceEntries) != 1 || sliceEntries[0].GetSeq() != turn2Start.Seq || sliceEntries[0].GetUserInput().GetText() != "turn 2" {
		t.Fatalf("slice entries = %+v", sliceEntries)
	}

	// Invalid range end_seq < start_seq must fail with InvalidArgument.
	badStream, err := client.FollowRunLogs(context.Background(), connect.NewRequest(&agentcomposev2.FollowRunLogsRequest{
		ProjectId: "proj-1", RunId: "run-live", Structured: true, StartSeq: 5, EndSeq: 3,
	}))
	if err == nil {
		for badStream.Receive() {
		}
		err = badStream.Err()
	}
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("end_seq < start_seq err = %v, want InvalidArgument", err)
	}
}

func TestFollowRunLogsSatisfiedBoundsFinishImmediatelyOnRunningSession(t *testing.T) {
	logsPath := filepath.Join(t.TempDir(), "runs", "run-idle", runlog.FileName)
	w, err := runlog.Open(logsPath, runlog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	first, err := w.AppendInitialPrompt("turn 1")
	if err != nil {
		t.Fatal(err)
	}
	turn1End, err := w.EndTurn("stop", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	store := &apiProjectRunStore{
		runs: map[string]domain.ProjectRunRecord{
			"run-idle": {
				RunID: "run-idle", ProjectID: "proj-1", Status: domain.ProjectRunStatusRunning,
				LogFormat: runlog.FormatJSONL, LogsPath: logsPath,
			},
		},
	}
	client, closeServer := newRunHandlerTestClient(t, NewRunHandler(nil, store))
	defer closeServer()

	cases := []struct {
		name string
		req  *agentcomposev2.FollowRunLogsRequest
	}{
		{
			name: "start_seq equals end_seq with no later entries",
			req: &agentcomposev2.FollowRunLogsRequest{
				ProjectId: "proj-1", RunId: "run-idle", Structured: true, Follow: true,
				StartSeq: first.Seq, EndSeq: first.Seq,
			},
		},
		{
			name: "start_seq at turn_end with no later turn",
			req: &agentcomposev2.FollowRunLogsRequest{
				ProjectId: "proj-1", RunId: "run-idle", Structured: true, Follow: true,
				StartSeq: turn1End.Seq, Turn: 1,
			},
		},
		{
			name: "start_seq past turn_end with no later entries",
			req: &agentcomposev2.FollowRunLogsRequest{
				ProjectId: "proj-1", RunId: "run-idle", Structured: true, Follow: true,
				StartSeq: turn1End.Seq + 5, Turn: 1,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			stream, err := client.FollowRunLogs(ctx, connect.NewRequest(tc.req))
			if err != nil {
				t.Fatalf("FollowRunLogs: %v", err)
			}
			var entries []*agentcomposev2.RunLogEntry
			finalSeen := false
			for stream.Receive() {
				entries = append(entries, stream.Msg().GetEntries()...)
				if stream.Msg().GetIsFinal() {
					finalSeen = true
				}
			}
			if err := stream.Err(); err != nil {
				t.Fatalf("FollowRunLogs stream err: %v", err)
			}
			if !finalSeen || len(entries) != 0 {
				t.Fatalf("got %d entries, final=%v; want 0 entries and immediate final", len(entries), finalSeen)
			}
		})
	}
}
