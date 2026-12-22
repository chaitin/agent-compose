package chat

import (
	"context"
	"errors"
	"testing"

	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

func TestReplyWaitPopulatesTurnAndLogSeqBounds(t *testing.T) {
	daemon := newFakeDaemon(t)
	daemon.attach = func(s *fakeStream) {
		if _, ok := s.recv(); !ok {
			return
		}
		s.send(started("run-7", "sb-1"))
		s.agentEvent("text_delta", map[string]any{"text": "hello"})
		s.send(&agentcomposev2.AttachAgentRunResponse{
			Frame: &agentcomposev2.AttachAgentRunResponse_AgentTurnCompleted{
				AgentTurnCompleted: &agentcomposev2.AttachAgentTurnCompleted{
					RunId:       "run-7",
					ResultJson:  `{"done":true}`,
					Turn:        2,
					StartLogSeq: 11,
					EndLogSeq:   16,
				},
			},
		})
		<-s.hold
	}

	client := daemon.client(t)
	conv := client.Agent("proj-1", "assistant").Start()
	t.Cleanup(func() { _ = conv.Close(context.Background()) })

	reply, err := conv.Send(context.Background(), "hi")
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	msg, err := reply.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if msg.RunID != "run-7" || msg.Turn != 2 || msg.StartLogSeq != 11 || msg.LogSeq != 16 {
		t.Fatalf("msg bounds = run:%q turn:%d start:%d end:%d", msg.RunID, msg.Turn, msg.StartLogSeq, msg.LogSeq)
	}
}

func TestReplyFinishedByResultLeavesTurnBoundsUnknown(t *testing.T) {
	daemon := newFakeDaemon(t)
	daemon.attach = func(s *fakeStream) {
		if _, ok := s.recv(); !ok {
			return
		}
		s.send(started("run-7", "sb-1"))
		s.agentEvent("text_delta", map[string]any{"text": "partial"})
		// The run ends on turn 3 without an AgentTurnCompleted. Its summary
		// describes the whole log, not the bounds of the pending turn.
		s.send(&agentcomposev2.AttachAgentRunResponse{
			Frame: &agentcomposev2.AttachAgentRunResponse_Result{
				Result: &agentcomposev2.AttachResult{
					Success: false, Error: "canceled",
					Run: &agentcomposev2.RunSummary{
						RunId:      "run-7",
						LogSummary: &agentcomposev2.RunLogSummary{Turns: 3, LastSeq: 29},
					},
				},
			},
		})
		<-s.hold
	}

	client := daemon.client(t)
	conv := client.Agent("proj-1", "assistant").Start()
	t.Cleanup(func() { _ = conv.Close(context.Background()) })

	reply, err := conv.Send(context.Background(), "hi")
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	msg, err := reply.Wait(context.Background())
	if err == nil {
		t.Fatal("Wait: want the run's failure")
	}
	if msg.RunID != "run-7" || msg.Turn != 0 || msg.StartLogSeq != 0 || msg.LogSeq != 0 {
		t.Fatalf("msg bounds = run:%q turn:%d start:%d end:%d, want run-7 with unknown bounds",
			msg.RunID, msg.Turn, msg.StartLogSeq, msg.LogSeq)
	}
}

func TestRunLogMapsUnifiedEntriesAndPassesRangeFilters(t *testing.T) {
	daemon := newFakeDaemon(t)
	step := uint32(2)
	maxAttempts := uint32(3)
	retryable := true
	inTokens := int64(100)
	outTokens := int64(40)

	var gotReq *agentcomposev2.FollowRunLogsRequest
	daemon.followRunLogs = func(request *agentcomposev2.FollowRunLogsRequest) ([]*agentcomposev2.RunLogChunk, error) {
		gotReq = request
		return []*agentcomposev2.RunLogChunk{
			{
				Entries: []*agentcomposev2.RunLogEntry{
					{
						Seq: 4, Turn: 2, Step: &step,
						Entry: &agentcomposev2.RunLogEntry_Todo{
							Todo: &agentcomposev2.RunLogTodo{
								Items: []*agentcomposev2.RunLogTodoItem{{Text: "ship", Completed: false}},
							},
						},
					},
					{
						Seq: 5, Turn: 2, Step: &step,
						Entry: &agentcomposev2.RunLogEntry_Retry{
							Retry: &agentcomposev2.RunLogRetry{Reason: "rate_limit", Attempt: 1, MaxAttempts: &maxAttempts, Message: "wait"},
						},
					},
					{
						Seq: 6, Turn: 2,
						Entry: &agentcomposev2.RunLogEntry_Compaction{
							Compaction: &agentcomposev2.RunLogCompaction{Phase: "end"},
						},
					},
					{
						Seq: 7, Turn: 2, Step: &step,
						Entry: &agentcomposev2.RunLogEntry_Error{
							Error: &agentcomposev2.RunLogError{Message: "transient", Severity: "warning", Code: "RETRY", Retryable: &retryable},
						},
					},
					{
						Seq: 8, Turn: 2, Step: &step,
						Entry: &agentcomposev2.RunLogEntry_Usage{
							Usage: &agentcomposev2.RunLogUsage{
								Scope:      "step",
								TokenUsage: &agentcomposev2.RunTokenUsage{InputTokens: &inTokens, OutputTokens: &outTokens},
							},
						},
					},
					{
						Seq: 9, Turn: 2,
						Entry: &agentcomposev2.RunLogEntry_RawEvent{
							RawEvent: &agentcomposev2.RunLogRawEvent{Name: "vendor.ext", Text: "meta", PayloadJson: `{"kind":"vendor.ext"}`},
						},
					},
				},
			},
			{IsFinal: true},
		}, nil
	}

	client := daemon.client(t)
	var got []LogEntry
	for entry, err := range client.RunLog(context.Background(), "run-9", LogOptions{
		After:  LogPosition{RunID: "run-9", Seq: 3},
		EndSeq: 9,
		Turn:   2,
	}) {
		if err != nil {
			t.Fatalf("RunLog: %v", err)
		}
		got = append(got, entry)
	}

	if gotReq == nil || gotReq.GetStartSeq() != 3 || gotReq.GetEndSeq() != 9 || gotReq.GetTurn() != 2 {
		t.Fatalf("request = %+v", gotReq)
	}
	if len(got) != 6 {
		t.Fatalf("entries = %d, want 6", len(got))
	}
	todo, ok := got[0].(*TodoEntry)
	if !ok || todo.Step == nil || *todo.Step != 2 || len(todo.Items) != 1 || todo.Items[0].Text != "ship" {
		t.Fatalf("todo = %#v", got[0])
	}
	retry, ok := got[1].(*RetryEntry)
	if !ok || retry.Reason != RetryRateLimit || retry.Attempt != 1 || retry.MaxAttempts == nil || *retry.MaxAttempts != 3 {
		t.Fatalf("retry = %#v", got[1])
	}
	compaction, ok := got[2].(*CompactionEntry)
	if !ok || compaction.Phase != CompactionEnd {
		t.Fatalf("compaction = %#v", got[2])
	}
	errEntry, ok := got[3].(*ErrorEntry)
	if !ok || errEntry.Retryable == nil || !*errEntry.Retryable || errEntry.Step == nil || *errEntry.Step != 2 {
		t.Fatalf("error = %#v", got[3])
	}
	usage, ok := got[4].(*UsageEntry)
	if !ok || usage.TokenUsage == nil || usage.TokenUsage.InputTokens == nil || *usage.TokenUsage.InputTokens != 100 {
		t.Fatalf("usage = %#v", got[4])
	}
	raw, ok := got[5].(*RawEventEntry)
	if !ok || raw.Name != "vendor.ext" || raw.PayloadJSON != `{"kind":"vendor.ext"}` {
		t.Fatalf("raw = %#v", got[5])
	}

	// Invalid EndSeq < After.Seq must fail locally with ErrInvalidArgument.
	for _, err := range client.RunLog(context.Background(), "run-9", LogOptions{
		After:  LogPosition{RunID: "run-9", Seq: 10},
		EndSeq: 5,
	}) {
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("invalid EndSeq err = %v, want ErrInvalidArgument", err)
		}
	}
}
