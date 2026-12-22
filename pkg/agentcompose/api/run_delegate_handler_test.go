package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runs"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
)

type fakeRunAgentDelegate struct {
	runFn    func(context.Context, runs.RunAgentRequest, *runs.StreamSink) (domain.ProjectRunRecord, error, error)
	startFn  func(context.Context, runs.RunAgentRequest) (domain.ProjectRunRecord, error)
	attachFn func(context.Context, runs.RunAttachReceiver, runs.RunAttachSender) error
}

func (f *fakeRunAgentDelegate) Run(ctx context.Context, req runs.RunAgentRequest, sink *runs.StreamSink) (domain.ProjectRunRecord, error, error) {
	if f.runFn != nil {
		return f.runFn(ctx, req, sink)
	}
	return domain.ProjectRunRecord{}, nil, nil
}

func (f *fakeRunAgentDelegate) StartRun(ctx context.Context, req runs.RunAgentRequest) (domain.ProjectRunRecord, error) {
	if f.startFn != nil {
		return f.startFn(ctx, req)
	}
	return domain.ProjectRunRecord{}, nil
}

func (f *fakeRunAgentDelegate) Attach(ctx context.Context, receive runs.RunAttachReceiver, send runs.RunAttachSender) error {
	if f.attachFn != nil {
		return f.attachFn(ctx, receive, send)
	}
	return nil
}

func TestRunHandlerNilDelegateAndErrorMapping(t *testing.T) {
	msg := &agentcomposev2.RunAgentRequest{
		ProjectId:        "project-1",
		AgentName:        "worker",
		Prompt:           "prompt",
		Command:          "command",
		Source:           agentcomposev2.RunSource_RUN_SOURCE_API,
		SchedulerId:      "scheduler-1",
		TriggerId:        "trigger-1",
		ClientRequestId:  "request-1",
		Env:              []*agentcomposev2.EnvVarSpec{{Name: "A", Value: "B"}},
		SandboxId:        "session-1",
		Driver:           "docker",
		OutputSchemaJson: `{"type":"object"}`,
		CleanupPolicy:    agentcomposev2.RunSandboxCleanupPolicy_RUN_SANDBOX_CLEANUP_POLICY_KEEP_RUNNING,
		Jupyter:          &agentcomposev2.RunJupyterSpec{Enabled: true},
	}
	req := runAgentRequestFromProto(msg)
	if req.ProjectID != "project-1" || req.Source != domain.ProjectRunSourceAPI || req.Jupyter == nil || len(req.Env) != 1 {
		t.Fatalf("runAgentRequestFromProto = %#v", req)
	}
	handler := NewRunHandler(nil, &apiProjectRunStore{})
	if _, err := handler.RunAgent(context.Background(), connect.NewRequest(msg)); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("RunAgent nil delegate err=%v", err)
	}
	if _, err := handler.StartAgentRun(context.Background(), connect.NewRequest(&agentcomposev2.StartAgentRunRequest{Run: msg})); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Fatalf("StartAgentRun nil delegate err=%v", err)
	}
	if err := handler.StreamAgentRun(context.Background(), connect.NewRequest(msg), nil); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("StreamAgentRun nil delegate err=%v", err)
	}
	if err := handler.AttachAgentRun(context.Background(), nil); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Fatalf("AttachAgentRun nil delegate err=%v", err)
	}
	for _, tc := range []struct {
		err  error
		code connect.Code
	}{
		{nil, 0},
		{runs.ErrInvalidRequest, connect.CodeInvalidArgument},
		{domain.ErrUnsupported, connect.CodeUnimplemented},
		{domain.ErrNotFound, connect.CodeNotFound},
		{domain.ErrConflict, connect.CodeFailedPrecondition},
		{domain.ErrFailedPrecondition, connect.CodeFailedPrecondition},
		{errors.New("boom"), connect.CodeInternal},
	} {
		mapped := runConnectError(tc.err)
		if tc.err == nil {
			if mapped != nil {
				t.Fatalf("runConnectError nil = %v", mapped)
			}
			continue
		}
		if connect.CodeOf(mapped) != tc.code {
			t.Fatalf("runConnectError(%v) code=%s want %s", tc.err, connect.CodeOf(mapped), tc.code)
		}
	}
}

func TestRunHandlerRunAgentDelegates(t *testing.T) {
	var gotReq runs.RunAgentRequest
	var gotSink *runs.StreamSink
	warnings := []string{"warn-1"}
	delegate := &fakeRunAgentDelegate{
		runFn: func(_ context.Context, req runs.RunAgentRequest, sink *runs.StreamSink) (domain.ProjectRunRecord, error, error) {
			gotReq = req
			gotSink = sink
			return domain.ProjectRunRecord{
				RunID:     "run-1",
				ProjectID: req.ProjectID,
				AgentName: req.AgentName,
				Status:    domain.ProjectRunStatusSucceeded,
				Warnings:  warnings,
			}, nil, nil
		},
	}
	handler := NewRunHandler(delegate, &apiProjectRunStore{})
	resp, err := handler.RunAgent(context.Background(), connect.NewRequest(&agentcomposev2.RunAgentRequest{
		ProjectId: "project-1",
		AgentName: "worker",
		Prompt:    "hello",
	}))
	if err != nil {
		t.Fatalf("RunAgent() error = %v", err)
	}
	warnings[0] = "mutated"
	if gotSink != nil {
		t.Fatalf("RunAgent() passed non-nil stream sink")
	}
	if gotReq.ProjectID != "project-1" || gotReq.AgentName != "worker" || gotReq.Prompt != "hello" {
		t.Fatalf("RunAgent() delegated request = %#v", gotReq)
	}
	if resp.Msg.GetRun().GetSummary().GetRunId() != "run-1" {
		t.Fatalf("RunAgent() response run = %#v", resp.Msg.GetRun())
	}
	if got := resp.Msg.GetWarnings(); len(got) != 1 || got[0] != "warn-1" {
		t.Fatalf("RunAgent() warnings = %#v, want defensive copy", got)
	}

	delegate.runFn = func(context.Context, runs.RunAgentRequest, *runs.StreamSink) (domain.ProjectRunRecord, error, error) {
		return domain.ProjectRunRecord{}, nil, runs.ErrInvalidRequest
	}
	if _, err := handler.RunAgent(context.Background(), connect.NewRequest(&agentcomposev2.RunAgentRequest{})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("RunAgent() error code = %s, want invalid_argument", connect.CodeOf(err))
	}
}

func TestRunHandlerStartAgentRunDelegates(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interactive bool
		status      string
		wantStarted bool
	}{
		{name: "running interactive", interactive: true, status: domain.ProjectRunStatusRunning, wantStarted: true},
		{name: "terminal failed", interactive: false, status: domain.ProjectRunStatusFailed, wantStarted: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotReq runs.RunAgentRequest
			delegate := &fakeRunAgentDelegate{
				startFn: func(_ context.Context, req runs.RunAgentRequest) (domain.ProjectRunRecord, error) {
					gotReq = req
					return domain.ProjectRunRecord{
						RunID:    "run-2",
						Status:   tc.status,
						Warnings: []string{"w"},
					}, nil
				},
			}
			handler := NewRunHandler(delegate, &apiProjectRunStore{})
			resp, err := handler.StartAgentRun(context.Background(), connect.NewRequest(&agentcomposev2.StartAgentRunRequest{
				Run:         &agentcomposev2.RunAgentRequest{ProjectId: "project-1", AgentName: "worker"},
				Interactive: tc.interactive,
			}))
			if err != nil {
				t.Fatalf("StartAgentRun() error = %v", err)
			}
			if gotReq.Interactive != tc.interactive || gotReq.ProjectID != "project-1" {
				t.Fatalf("StartAgentRun() delegated request = %#v", gotReq)
			}
			if resp.Msg.GetStarted() != tc.wantStarted {
				t.Fatalf("StartAgentRun() started = %v, want %v", resp.Msg.GetStarted(), tc.wantStarted)
			}
			if resp.Msg.GetRun().GetRunId() != "run-2" || len(resp.Msg.GetWarnings()) != 1 {
				t.Fatalf("StartAgentRun() response = %#v", resp.Msg)
			}
		})
	}

	handler := NewRunHandler(&fakeRunAgentDelegate{
		startFn: func(context.Context, runs.RunAgentRequest) (domain.ProjectRunRecord, error) {
			return domain.ProjectRunRecord{}, domain.ErrNotFound
		},
	}, &apiProjectRunStore{})
	if _, err := handler.StartAgentRun(context.Background(), connect.NewRequest(&agentcomposev2.StartAgentRunRequest{})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("StartAgentRun() error code = %s, want not_found", connect.CodeOf(err))
	}
}

func TestRunHandlerStreamAgentRunDelegates(t *testing.T) {
	startedAt := time.Date(2026, 7, 10, 8, 9, 10, 0, time.UTC)
	delegate := &fakeRunAgentDelegate{
		runFn: func(_ context.Context, req runs.RunAgentRequest, sink *runs.StreamSink) (domain.ProjectRunRecord, error, error) {
			if sink == nil {
				return domain.ProjectRunRecord{}, nil, errors.New("missing stream sink")
			}
			running := domain.ProjectRunRecord{
				RunID:     "run-stream",
				ProjectID: req.ProjectID,
				Status:    domain.ProjectRunStatusRunning,
				Warnings:  []string{"start-warn"},
			}
			if err := sink.SendStarted(running, startedAt); err != nil {
				return running, err, nil
			}
			if err := sink.SendChunk("run-stream", domain.ExecChunk{Text: "hello\n", Stream: domain.StdioStdout}, startedAt.Add(time.Second)); err != nil {
				return running, err, nil
			}
			completed := running
			completed.Status = domain.ProjectRunStatusSucceeded
			return completed, nil, nil
		},
	}
	client, closeServer := newRunHandlerTestClient(t, NewRunHandler(delegate, &apiProjectRunStore{}))
	defer closeServer()

	stream, err := client.StreamAgentRun(context.Background(), connect.NewRequest(&agentcomposev2.RunAgentRequest{
		ProjectId: "project-1",
		AgentName: "worker",
	}))
	if err != nil {
		t.Fatalf("StreamAgentRun() setup error = %v", err)
	}
	var events []*agentcomposev2.StreamAgentRunResponse
	for stream.Receive() {
		events = append(events, stream.Msg())
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("StreamAgentRun() stream error = %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("StreamAgentRun() events = %d, want 3", len(events))
	}
	if events[0].GetEventType() != agentcomposev2.StreamAgentRunEventType_STREAM_AGENT_RUN_EVENT_TYPE_STARTED || events[0].GetRunId() != "run-stream" {
		t.Fatalf("event[0] = %#v", events[0])
	}
	if events[1].GetEventType() != agentcomposev2.StreamAgentRunEventType_STREAM_AGENT_RUN_EVENT_TYPE_OUTPUT || events[1].GetChunk() != "hello\n" {
		t.Fatalf("event[1] = %#v", events[1])
	}
	if events[2].GetEventType() != agentcomposev2.StreamAgentRunEventType_STREAM_AGENT_RUN_EVENT_TYPE_COMPLETED || events[2].GetRun().GetStatus() != agentcomposev2.RunStatus_RUN_STATUS_SUCCEEDED {
		t.Fatalf("event[2] = %#v", events[2])
	}

	// Stream send failure surfaced via execErr maps to CodeUnknown.
	delegate.runFn = func(context.Context, runs.RunAgentRequest, *runs.StreamSink) (domain.ProjectRunRecord, error, error) {
		return domain.ProjectRunRecord{RunID: "run-stream"}, fmt.Errorf("%w: broken pipe", runs.ErrRunAgentStreamSend), nil
	}
	errStream, err := client.StreamAgentRun(context.Background(), connect.NewRequest(&agentcomposev2.RunAgentRequest{ProjectId: "project-1"}))
	if err != nil {
		t.Fatalf("StreamAgentRun() send-err setup error = %v", err)
	}
	for errStream.Receive() {
	}
	if got := connect.CodeOf(errStream.Err()); got != connect.CodeUnknown {
		t.Fatalf("StreamAgentRun() stream-send error code = %s, want unknown (err: %v)", got, errStream.Err())
	}

	// Delegate error maps through runConnectError.
	delegate.runFn = func(context.Context, runs.RunAgentRequest, *runs.StreamSink) (domain.ProjectRunRecord, error, error) {
		return domain.ProjectRunRecord{}, nil, domain.ErrNotFound
	}
	notFoundStream, err := client.StreamAgentRun(context.Background(), connect.NewRequest(&agentcomposev2.RunAgentRequest{ProjectId: "project-1"}))
	if err != nil {
		t.Fatalf("StreamAgentRun() not-found setup error = %v", err)
	}
	for notFoundStream.Receive() {
	}
	if got := connect.CodeOf(notFoundStream.Err()); got != connect.CodeNotFound {
		t.Fatalf("StreamAgentRun() delegate error code = %s, want not_found (err: %v)", got, notFoundStream.Err())
	}
}

func TestRunHandlerAttachAgentRunDelegates(t *testing.T) {
	var received []runs.RunAttachInput
	delegate := &fakeRunAgentDelegate{
		attachFn: func(_ context.Context, receive runs.RunAttachReceiver, send runs.RunAttachSender) error {
			first, err := receive()
			if err != nil {
				return err
			}
			received = append(received, first)
			if err := send(runs.RunAttachOutput{
				Kind:      runs.RunAttachOutputStarted,
				SandboxID: "sb-1",
				Run:       domain.ProjectRunRecord{RunID: "run-attach", Status: domain.ProjectRunStatusRunning},
			}); err != nil {
				return err
			}
			second, err := receive()
			if err != nil {
				return err
			}
			received = append(received, second)
			return send(runs.RunAttachOutput{
				Kind:    runs.RunAttachOutputResult,
				Success: true,
				Run:     domain.ProjectRunRecord{RunID: "run-attach", Status: domain.ProjectRunStatusSucceeded},
			})
		},
	}

	mux := http.NewServeMux()
	path, serviceHandler := agentcomposev2connect.NewRunServiceHandler(NewRunHandler(delegate, &apiProjectRunStore{}))
	mux.Handle(path, serviceHandler)
	server := httptest.NewUnstartedServer(mux)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	client := agentcomposev2connect.NewRunServiceClient(server.Client(), server.URL)

	stream := client.AttachAgentRun(context.Background())
	if err := stream.Send(&agentcomposev2.AttachAgentRunRequest{
		ClientFrameId: "frame-1",
		Frame: &agentcomposev2.AttachAgentRunRequest_Start{Start: &agentcomposev2.AttachAgentRunStart{
			Mode: agentcomposev2.AttachRunMode_ATTACH_RUN_MODE_PROMPT,
			Request: &agentcomposev2.RunAgentRequest{
				ProjectId: "project-1",
				AgentName: "worker",
				Prompt:    "hi",
			},
		}},
	}); err != nil {
		t.Fatalf("AttachAgentRun() send start error = %v", err)
	}
	startedFrame, err := stream.Receive()
	if err != nil {
		t.Fatalf("AttachAgentRun() receive started error = %v", err)
	}
	if startedFrame.GetStarted().GetRunId() != "run-attach" {
		t.Fatalf("started frame = %#v", startedFrame)
	}
	if err := stream.Send(&agentcomposev2.AttachAgentRunRequest{
		ClientFrameId: "frame-2",
		Frame: &agentcomposev2.AttachAgentRunRequest_HumanMessage{HumanMessage: &agentcomposev2.AttachHumanMessage{
			Text: "follow up",
		}},
	}); err != nil {
		t.Fatalf("AttachAgentRun() send human message error = %v", err)
	}
	if err := stream.CloseRequest(); err != nil {
		t.Fatalf("AttachAgentRun() CloseRequest error = %v", err)
	}
	resultFrame, err := stream.Receive()
	if err != nil {
		t.Fatalf("AttachAgentRun() receive result error = %v", err)
	}
	if !resultFrame.GetResult().GetSuccess() {
		t.Fatalf("result frame = %#v", resultFrame)
	}
	if _, err := stream.Receive(); !errors.Is(err, io.EOF) {
		t.Fatalf("AttachAgentRun() trailing receive = %v, want EOF", err)
	}
	if len(received) != 2 || received[0].Kind != runs.RunAttachInputStart || received[0].Request.ProjectID != "project-1" || received[1].Kind != runs.RunAttachInputHumanMessage || received[1].Text != "follow up" {
		t.Fatalf("AttachAgentRun() delegated inputs = %#v", received)
	}

	// Delegate error maps through runConnectError.
	delegate.attachFn = func(context.Context, runs.RunAttachReceiver, runs.RunAttachSender) error {
		return runs.ErrInvalidRequest
	}
	errStream := client.AttachAgentRun(context.Background())
	if err := errStream.CloseRequest(); err != nil {
		t.Fatalf("AttachAgentRun() err CloseRequest = %v", err)
	}
	if _, err := errStream.Receive(); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("AttachAgentRun() error code = %s, want invalid_argument (err: %v)", connect.CodeOf(err), err)
	}
}
