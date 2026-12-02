package chat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
)

// TestHistoryPageReadsRunMessages walks a two-run conversation one message at
// a time through ListRunMessages, and never touches the deprecated RPC.
func TestHistoryPageReadsRunMessages(t *testing.T) {
	daemon := newFakeDaemon(t)
	daemon.listRuns = listRunsReturning(
		&agentcomposev2.RunSummary{RunId: "run-1", CreatedAt: timestamppb.New(time.Unix(100, 0))},
		&agentcomposev2.RunSummary{RunId: "run-2", CreatedAt: timestamppb.New(time.Unix(200, 0))},
	)
	daemon.listRunMessages = listMessagesPage(map[string][]*agentcomposev2.RunMessage{
		"run-1": {userMessage("run-1", "m0", "q0", 1), agentMessage("run-1", "m1", "a0", 4)},
		"run-2": {userMessage("run-2", "m2", "q1", 1), agentMessage("run-2", "m3", "a1", 6)},
	})

	conversation := daemon.client(t).Agent("project-1", "reviewer").Start(WithID("conv-abc"))
	ctx := context.Background()

	want := []string{"a1", "q1", "a0", "q0"}
	var cursor string
	for i, expect := range want {
		page, err := conversation.HistoryPage(ctx, HistoryOptions{Limit: 1, Before: cursor})
		if err != nil {
			t.Fatalf("HistoryPage[%d]: %v", i, err)
		}
		if len(page.Messages) != 1 || page.Messages[0].Text != expect {
			t.Fatalf("HistoryPage[%d] = %#v, want a single message %q", i, page.Messages, expect)
		}
		last := i == len(want)-1
		if last != (page.Cursor == "") {
			t.Fatalf("HistoryPage[%d] cursor = %q, want empty only at the start of history", i, page.Cursor)
		}
		cursor = page.Cursor
	}
	if got := daemon.count("ListRunEvents"); got != 0 {
		t.Errorf("ListRunEvents called %d times, want 0 on a daemon that serves ListRunMessages", got)
	}
}

// TestHistoryCarriesRunAndLogPosition checks that a message read back names
// its run and the log entry it came from, and that every page of a long run
// is followed.
func TestHistoryCarriesRunAndLogPosition(t *testing.T) {
	daemon := newFakeDaemon(t)
	daemon.listRuns = listRunsReturning(&agentcomposev2.RunSummary{RunId: "run-1"})
	var messages []*agentcomposev2.RunMessage
	for i := range historyPageSize + 3 {
		messages = append(messages, userMessage("run-1", "m"+strconv.Itoa(i), "q"+strconv.Itoa(i), uint64(i+1)))
	}
	daemon.listRunMessages = listMessagesPage(map[string][]*agentcomposev2.RunMessage{"run-1": messages})

	history, err := daemon.client(t).Agent("project-1", "reviewer").Start(WithID("conv-abc")).History(context.Background())
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(history) != len(messages) {
		t.Fatalf("History = %d messages, want %d across every page", len(history), len(messages))
	}
	last := history[len(history)-1]
	if last.RunID != "run-1" || last.LogSeq != uint64(len(messages)) || last.Role != RoleUser {
		t.Errorf("last message = %+v, want run-1 at log seq %d", last, len(messages))
	}
}

// TestHistoryFallsBackOnceForAnOlderDaemon serves no ListRunMessages, as a
// daemon released before it does, and checks History still answers from
// ListRunEvents and stops asking for the missing RPC after the first refusal.
func TestHistoryFallsBackOnceForAnOlderDaemon(t *testing.T) {
	daemon := newFakeDaemon(t)
	daemon.listRuns = listRunsReturning(&agentcomposev2.RunSummary{RunId: "run-1"})
	daemon.listRunEvents = listEventsPage(map[string][]*agentcomposev2.RunEvent{"run-1": {
		runEvent("e0", agentcomposev2.RunEventKind_RUN_EVENT_KIND_USER_MESSAGE, "q0"),
		runEvent("e1", agentcomposev2.RunEventKind_RUN_EVENT_KIND_AGENT_MESSAGE, "a0"),
	}})

	conversation := daemon.client(t).Agent("project-1", "reviewer").Start(WithID("conv-abc"))
	for range 2 {
		history, err := conversation.History(context.Background())
		if err != nil {
			t.Fatalf("History: %v", err)
		}
		if len(history) != 2 || history[1].Text != "a0" {
			t.Fatalf("History = %#v, want [q0, a0]", history)
		}
	}
	if got := daemon.count("ListRunMessages"); got != 1 {
		t.Errorf("ListRunMessages called %d times, want 1: the first refusal settles it", got)
	}
}

// TestHistoryDoesNotFallBackOnOtherErrors keeps a real failure from being
// mistaken for an older daemon.
func TestHistoryDoesNotFallBackOnOtherErrors(t *testing.T) {
	daemon := newFakeDaemon(t)
	daemon.listRuns = listRunsReturning(&agentcomposev2.RunSummary{RunId: "run-1"})
	daemon.listRunMessages = func(*agentcomposev2.ListRunMessagesRequest) (*agentcomposev2.ListRunMessagesResponse, error) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("token may not read messages"))
	}

	_, err := daemon.client(t).Agent("project-1", "reviewer").Start(WithID("conv-abc")).History(context.Background())
	if !errors.Is(err, ErrPermission) {
		t.Fatalf("History error = %v, want ErrPermission", err)
	}
	if got := daemon.count("ListRunEvents"); got != 0 {
		t.Errorf("ListRunEvents called %d times, want 0", got)
	}
}

// TestHistoryPageRejectsACursorFromTheOtherSource keeps a cursor counting
// ListRunMessages rows from being replayed as a ListRunEvents offset.
func TestHistoryPageRejectsACursorFromTheOtherSource(t *testing.T) {
	daemon := newFakeDaemon(t)
	daemon.listRuns = listRunsReturning(&agentcomposev2.RunSummary{RunId: "run-1"})
	daemon.listRunEvents = listEventsReturning()

	conversation := daemon.client(t).Agent("project-1", "reviewer").Start(WithID("conv-abc"))
	_, err := conversation.HistoryPage(context.Background(), HistoryOptions{Before: encodeHistoryCursor(cursorMessages, 0, 1)})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("HistoryPage error = %v, want ErrInvalidArgument", err)
	}
}

// TestLogReadsEveryRunOfTheConversation reads a two-run conversation's log,
// resuming inside the first run, and checks entries map onto their variants
// with their run and position, that only the latest run is followed, and that
// an entry kind this build does not know is skipped.
func TestLogReadsEveryRunOfTheConversation(t *testing.T) {
	daemon := newFakeDaemon(t)
	daemon.listRuns = listRunsReturning(
		&agentcomposev2.RunSummary{RunId: "run-1", CreatedAt: timestamppb.New(time.Unix(100, 0))},
		&agentcomposev2.RunSummary{RunId: "run-2", CreatedAt: timestamppb.New(time.Unix(200, 0))},
	)
	var requests []*agentcomposev2.FollowRunLogsRequest
	ok := true
	daemon.followRunLogs = func(request *agentcomposev2.FollowRunLogsRequest) ([]*agentcomposev2.RunLogChunk, error) {
		requests = append(requests, request)
		var entries []*agentcomposev2.RunLogEntry
		switch request.GetRunId() {
		case "run-1":
			entries = []*agentcomposev2.RunLogEntry{
				{Seq: 2, Turn: 1, Entry: &agentcomposev2.RunLogEntry_ToolCall{ToolCall: &agentcomposev2.RunLogToolCall{
					Id: "call-1", Name: "bash", Kind: "execute", Command: "ls", InputJson: `{"command":"ls"}`,
				}}},
				{Seq: 3, Turn: 1, Entry: &agentcomposev2.RunLogEntry_ToolResult{ToolResult: &agentcomposev2.RunLogToolResult{
					Id: "call-1", Ok: &ok, Output: "a.txt\n",
				}}},
				{Seq: 4, Turn: 1}, // a kind newer than this build
				{Seq: 5, Turn: 1, Entry: &agentcomposev2.RunLogEntry_TurnEnd{TurnEnd: &agentcomposev2.RunLogTurnEnd{StopReason: "stop", FinalText: "done"}}},
			}
		case "run-2":
			entries = []*agentcomposev2.RunLogEntry{
				{Seq: 1, Turn: 1, Entry: &agentcomposev2.RunLogEntry_UserInput{UserInput: &agentcomposev2.RunLogUserInput{Text: "again", Initial: true}}},
				{Seq: 2, Turn: 1, Entry: &agentcomposev2.RunLogEntry_Text{Text: &agentcomposev2.RunLogText{Text: "hello"}}},
			}
		}
		return []*agentcomposev2.RunLogChunk{{Entries: entries}, {IsFinal: true}}, nil
	}

	conversation := daemon.client(t).Agent("project-1", "reviewer").Start(WithID("conv-abc"))
	var got []LogEntry
	for entry, err := range conversation.Log(context.Background(), LogOptions{After: LogPosition{RunID: "run-1", Seq: 1}, Follow: true}) {
		if err != nil {
			t.Fatalf("Log: %v", err)
		}
		got = append(got, entry)
	}

	kinds := make([]LogKind, 0, len(got))
	for _, entry := range got {
		kinds = append(kinds, entry.Kind())
	}
	wantKinds := []LogKind{LogToolCall, LogToolResult, LogTurnEnd, LogUserInput, LogText}
	if !slices.Equal(kinds, wantKinds) {
		t.Fatalf("kinds = %v, want %v", kinds, wantKinds)
	}
	call := got[0].(*ToolCallEntry)
	if call.RunID != "run-1" || call.Seq != 2 || call.ToolKind != ToolExecute || call.Command != "ls" || string(call.Input) != `{"command":"ls"}` {
		t.Errorf("tool call = %+v", call)
	}
	if result := got[1].(*ToolResultEntry); result.OK == nil || !*result.OK || result.Output != "a.txt\n" {
		t.Errorf("tool result = %+v", result)
	}
	if text := got[4].(*TextEntry); text.Position().RunID != "run-2" || text.Text != "hello" {
		t.Errorf("text = %+v", text)
	}

	if len(requests) != 2 {
		t.Fatalf("FollowRunLogs called %d times, want once per run", len(requests))
	}
	first, second := requests[0], requests[1]
	if !first.GetStructured() || first.GetStartSeq() != 1 || first.GetFollow() || first.GetProjectId() != "project-1" {
		t.Errorf("first request = %v, want structured from seq 1 without follow", first)
	}
	if !second.GetStructured() || second.GetStartSeq() != 0 || !second.GetFollow() {
		t.Errorf("second request = %v, want structured from the start with follow", second)
	}
}

// TestLogReportsADaemonWithoutStructuredLogs answers with the text view, as a
// daemon that does not know the structured field does, and checks the read
// fails as unsupported instead of passing for an empty log.
func TestLogReportsADaemonWithoutStructuredLogs(t *testing.T) {
	daemon := newFakeDaemon(t)
	daemon.followRunLogs = func(*agentcomposev2.FollowRunLogsRequest) ([]*agentcomposev2.RunLogChunk, error) {
		return []*agentcomposev2.RunLogChunk{{Data: "hello\n", Offset: 6}, {IsFinal: true}}, nil
	}

	var failure error
	for _, err := range daemon.client(t).RunLog(context.Background(), "run-1", LogOptions{}) {
		failure = err
	}
	if !errors.Is(failure, ErrUnsupported) {
		t.Fatalf("RunLog error = %v, want ErrUnsupported", failure)
	}
}

// TestRunLogRejectsAPositionFromAnotherRun keeps a cursor from one run from
// being applied as a seq in another.
func TestRunLogRejectsAPositionFromAnotherRun(t *testing.T) {
	daemon := newFakeDaemon(t)
	for _, err := range daemon.client(t).RunLog(context.Background(), "run-1", LogOptions{After: LogPosition{RunID: "run-2", Seq: 3}}) {
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("RunLog error = %v, want ErrInvalidArgument", err)
		}
	}
	if got := daemon.count("FollowRunLogs"); got != 0 {
		t.Errorf("FollowRunLogs called %d times, want 0", got)
	}
}

// TestHistoryPageCursorAtARunBoundary fills a page exactly with the latest
// run, and checks the next page starts on the run before it without reading
// the latest run again.
func TestHistoryPageCursorAtARunBoundary(t *testing.T) {
	daemon := newFakeDaemon(t)
	daemon.listRuns = listRunsReturning(
		&agentcomposev2.RunSummary{RunId: "run-1", CreatedAt: timestamppb.New(time.Unix(100, 0))},
		&agentcomposev2.RunSummary{RunId: "run-2", CreatedAt: timestamppb.New(time.Unix(200, 0))},
	)
	serve := listMessagesPage(map[string][]*agentcomposev2.RunMessage{
		"run-1": {userMessage("run-1", "m0", "q0", 1), agentMessage("run-1", "m1", "a0", 4)},
		"run-2": {userMessage("run-2", "m2", "q1", 1), agentMessage("run-2", "m3", "a1", 6)},
	})
	var read []string
	daemon.listRunMessages = func(request *agentcomposev2.ListRunMessagesRequest) (*agentcomposev2.ListRunMessagesResponse, error) {
		read = append(read, request.GetRunId())
		return serve(request)
	}

	conversation := daemon.client(t).Agent("project-1", "reviewer").Start(WithID("conv-abc"))
	ctx := context.Background()
	first, err := conversation.HistoryPage(ctx, HistoryOptions{Limit: 2})
	if err != nil || len(first.Messages) != 2 || first.Messages[0].Text != "q1" || first.Cursor == "" {
		t.Fatalf("first page = %+v, %v; want [q1, a1] and a cursor", first, err)
	}
	read = nil
	second, err := conversation.HistoryPage(ctx, HistoryOptions{Limit: 2, Before: first.Cursor})
	if err != nil || len(second.Messages) != 2 || second.Messages[0].Text != "q0" || second.Cursor != "" {
		t.Fatalf("second page = %+v, %v; want [q0, a0] and no cursor", second, err)
	}
	if !slices.Equal(read, []string{"run-1"}) {
		t.Errorf("second page read %v, want only run-1", read)
	}
}

// TestLogContinuesPastAnArchivedRun archives the first of three runs, as the
// daemon does once a run ages out, and checks a caller that continues past
// ErrArchived still reads the rest, while one that stops does stop.
func TestLogContinuesPastAnArchivedRun(t *testing.T) {
	daemon := newFakeDaemon(t)
	daemon.listRuns = listRunsReturning(
		&agentcomposev2.RunSummary{RunId: "run-1", CreatedAt: timestamppb.New(time.Unix(100, 0))},
		&agentcomposev2.RunSummary{RunId: "run-2", CreatedAt: timestamppb.New(time.Unix(200, 0))},
		&agentcomposev2.RunSummary{RunId: "run-3", CreatedAt: timestamppb.New(time.Unix(300, 0))},
	)
	daemon.followRunLogs = func(request *agentcomposev2.FollowRunLogsRequest) ([]*agentcomposev2.RunLogChunk, error) {
		if request.GetRunId() == "run-1" {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("run log is archived; ListRunMessages and the run summary remain available"))
		}
		text := &agentcomposev2.RunLogEntry_Text{Text: &agentcomposev2.RunLogText{Text: request.GetRunId()}}
		return []*agentcomposev2.RunLogChunk{{Entries: []*agentcomposev2.RunLogEntry{{Seq: 1, Entry: text}}}, {IsFinal: true}}, nil
	}
	conversation := daemon.client(t).Agent("project-1", "reviewer").Start(WithID("conv-abc"))
	ctx := context.Background()

	var texts []string
	archived := 0
	for entry, err := range conversation.Log(ctx, LogOptions{}) {
		if errors.Is(err, ErrArchived) {
			archived++
			continue
		}
		if err != nil {
			t.Fatalf("Log: %v", err)
		}
		texts = append(texts, entry.(*TextEntry).Text)
	}
	if archived != 1 || !slices.Equal(texts, []string{"run-2", "run-3"}) {
		t.Fatalf("archived = %d, texts = %v; want one archived run, then run-2 and run-3", archived, texts)
	}

	daemon.mu.Lock()
	daemon.calls = nil
	daemon.mu.Unlock()
	for _, err := range conversation.Log(ctx, LogOptions{}) {
		if err != nil {
			break
		}
	}
	if got := daemon.count("FollowRunLogs"); got != 1 {
		t.Errorf("FollowRunLogs called %d times after the caller stopped, want 1", got)
	}
}

// TestLogMapsReasoning reads reasoning and the marker its spent budget
// leaves, and checks the marker is told apart from the log's own truncation.
func TestLogMapsReasoning(t *testing.T) {
	daemon := newFakeDaemon(t)
	daemon.followRunLogs = func(*agentcomposev2.FollowRunLogsRequest) ([]*agentcomposev2.RunLogChunk, error) {
		return []*agentcomposev2.RunLogChunk{{Entries: []*agentcomposev2.RunLogEntry{
			{Seq: 2, Turn: 1, Entry: &agentcomposev2.RunLogEntry_Reasoning{Reasoning: &agentcomposev2.RunLogReasoning{Text: "check the tests first"}}},
			{Seq: 3, Turn: 1, Entry: &agentcomposev2.RunLogEntry_Truncated{Truncated: &agentcomposev2.RunLogTruncated{Reasoning: true}}},
			{Seq: 4, Turn: 1, Entry: &agentcomposev2.RunLogEntry_Truncated{Truncated: &agentcomposev2.RunLogTruncated{DroppedBytes: 512}}},
		}}, {IsFinal: true}}, nil
	}

	var got []LogEntry
	for entry, err := range daemon.client(t).RunLog(context.Background(), "run-1", LogOptions{}) {
		if err != nil {
			t.Fatalf("RunLog: %v", err)
		}
		got = append(got, entry)
	}
	if len(got) != 3 {
		t.Fatalf("RunLog = %d entries, want 3", len(got))
	}
	if reasoning, ok := got[0].(*ReasoningEntry); !ok || reasoning.Kind() != LogReasoning || reasoning.Text != "check the tests first" || reasoning.Seq != 2 {
		t.Errorf("entry 0 = %#v, want the reasoning", got[0])
	}
	if marker := got[1].(*TruncatedEntry); !marker.Reasoning || marker.DroppedBytes != 0 {
		t.Errorf("entry 1 = %+v, want reasoning's budget marker", marker)
	}
	if marker := got[2].(*TruncatedEntry); marker.Reasoning || marker.DroppedBytes != 512 {
		t.Errorf("entry 2 = %+v, want the log's own truncation", marker)
	}
}

func userMessage(runID, id, text string, logSeq uint64) *agentcomposev2.RunMessage {
	return &agentcomposev2.RunMessage{Id: id, RunId: runID, Role: agentcomposev2.RunMessageRole_RUN_MESSAGE_ROLE_USER, Text: text, LogSeq: logSeq}
}

func agentMessage(runID, id, text string, logSeq uint64) *agentcomposev2.RunMessage {
	return &agentcomposev2.RunMessage{Id: id, RunId: runID, Role: agentcomposev2.RunMessageRole_RUN_MESSAGE_ROLE_AGENT, Text: text, LogSeq: logSeq}
}

// listMessagesPage emulates ListRunMessages for one run at a time: forward
// pages of at most the request's limit, continued by an opaque token.
func listMessagesPage(messages map[string][]*agentcomposev2.RunMessage) func(*agentcomposev2.ListRunMessagesRequest) (*agentcomposev2.ListRunMessagesResponse, error) {
	return func(request *agentcomposev2.ListRunMessagesRequest) (*agentcomposev2.ListRunMessagesResponse, error) {
		all := messages[request.GetRunId()]
		start := 0
		if token := request.GetPageToken(); token != "" {
			parsed, err := strconv.Atoi(token)
			if err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, err)
			}
			start = parsed
		}
		limit := int(request.GetLimit())
		if limit == 0 {
			limit = 50
		}
		end := min(start+limit, len(all))
		response := &agentcomposev2.ListRunMessagesResponse{Messages: all[start:end]}
		if end < len(all) {
			response.NextPageToken = strconv.Itoa(end)
		}
		return response, nil
	}
}

// TestRunMessagesTreatsAnUnroutedProcedureAsAnOlderDaemon serves the run
// service with ListRunMessages missing from the routes, the way a daemon built
// before the RPC is, and checks the HTTP 404 it answers is read as an older
// daemon rather than as a missing run.
func TestRunMessagesTreatsAnUnroutedProcedureAsAnOlderDaemon(t *testing.T) {
	daemon := &fakeDaemon{t: t, hold: make(chan struct{})}
	mux := http.NewServeMux()
	mux.Handle(agentcomposev2connect.NewRunServiceHandler(daemon))
	mux.Handle(agentcomposev2connect.RunServiceListRunMessagesProcedure, http.NotFoundHandler())
	server := httptest.NewServer(h2c.NewHandler(mux, &http2.Server{}))
	defer server.Close()
	client, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	messages, ok, err := client.runMessages(context.Background(), "History", "run-1")
	if err != nil || ok || messages != nil {
		t.Fatalf("runMessages = %v, %v, %v; want no messages, not served, no error", messages, ok, err)
	}
	if !client.legacyMessages.Load() {
		t.Error("client did not remember that the daemon lacks ListRunMessages")
	}
}
