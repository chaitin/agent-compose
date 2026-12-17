package runs

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/chaitin/agent-compose/pkg/agentinput"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/execution"
)

// A runner that only loads explicitly named skills sees none unless the start
// frame names them, so the frame must carry what sandbox preparation published.
// Providers that discover skills themselves keep a frame without names.
func TestPromptAttachStartFrameNamesPublishedSkills(t *testing.T) {
	config := &appconfig.Config{GuestStateRoot: "/state", GuestWorkspacePath: "/workspace", GuestHomePath: "/root"}
	startFrame := func(t *testing.T, provider string, skillNames []string) map[string]any {
		t.Helper()
		interaction := &closingRuntimeInteraction{}
		input := &promptWrapperInput{interaction: interaction}
		if err := input.Start(promptStartFrame{Agent: execution.AgentConfig{Provider: provider}, Config: config, SkillNames: skillNames}); err != nil {
			t.Fatal(err)
		}
		if len(interaction.sent) != 1 {
			t.Fatalf("sent frames = %d, want 1", len(interaction.sent))
		}
		var frame map[string]any
		if err := json.Unmarshal(interaction.sent[0].Data, &frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}

	published := []string{"review", "needs_underscore"}
	for _, provider := range []string{"dsh", "deepseek", "pi", "pi-agent"} {
		frame := startFrame(t, provider, published)
		skills, _ := frame["skills"].([]any)
		if len(skills) != 2 || skills[0] != "review" || skills[1] != "needs_underscore" {
			t.Fatalf("%s start frame skills = %#v, want the published names", provider, frame["skills"])
		}
	}
	for _, provider := range []string{"codex", "claude", "opencode", ""} {
		if _, ok := startFrame(t, provider, published)["skills"]; ok {
			t.Fatalf("%q start frame names skills, want none for a provider that discovers them", provider)
		}
	}
	if _, ok := startFrame(t, "dsh", nil)["skills"]; ok {
		t.Fatal("start frame names skills for an agent that declares none")
	}
}

func TestAttachInputPumpsCloseRuntimeInputOnReceiveError(t *testing.T) {
	receiveErr := errors.New("stream reset")

	t.Run("command", func(t *testing.T) {
		interaction := &closingRuntimeInteraction{}
		pumpRunAttachInput(func() (RunAttachInput, error) {
			return RunAttachInput{}, receiveErr
		}, interaction)
		if interaction.closeCalls != 1 {
			t.Fatalf("CloseSend calls = %d, want 1", interaction.closeCalls)
		}
	})

	t.Run("prompt", func(t *testing.T) {
		interaction := &closingRuntimeInteraction{}
		input := &promptWrapperInput{interaction: interaction}
		pumpRunPromptAttachInput(context.Background(), func() (RunAttachInput, error) {
			return RunAttachInput{}, receiveErr
		}, promptInputPump{Input: input})
		if interaction.closeCalls != 1 {
			t.Fatalf("CloseSend calls = %d, want 1", interaction.closeCalls)
		}
		if len(interaction.sent) != 1 || string(interaction.sent[0].Data) != "{\"seq\":0,\"type\":\"eof\",\"v\":1}\n" {
			t.Fatalf("sent frames = %#v, want prompt EOF", interaction.sent)
		}
	})
}

func TestPromptAttachInputWaitsForCompletedTurnBeforeForwardingQueuedMessages(t *testing.T) {
	requests := make(chan RunAttachInput, 2)
	received := make(chan struct{}, 2)
	interaction := newObservedRuntimeInteraction()
	input := &promptWrapperInput{interaction: interaction}
	turnReady := make(chan struct{}, 1)
	done := make(chan struct{})

	go func() {
		defer close(done)
		pumpRunPromptAttachInput(context.Background(), func() (RunAttachInput, error) {
			req, ok := <-requests
			if !ok {
				return RunAttachInput{}, io.EOF
			}
			received <- struct{}{}
			return req, nil
		}, promptInputPump{Input: input, TurnReady: turnReady})
	}()

	requests <- humanMessageAttachRequest("human-2")
	requests <- humanMessageAttachRequest("human-3")
	close(requests)
	<-received
	assertNoRuntimeInputFrame(t, interaction.sent)

	turnReady <- struct{}{}
	assertPromptRuntimeFrame(t, receiveRuntimeInputFrame(t, interaction.sent), "human_message", "human-2")
	<-received
	assertNoRuntimeInputFrame(t, interaction.sent)

	turnReady <- struct{}{}
	assertPromptRuntimeFrame(t, receiveRuntimeInputFrame(t, interaction.sent), "human_message", "human-3")
	assertPromptRuntimeFrame(t, receiveRuntimeInputFrame(t, interaction.sent), "eof", "")

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("prompt input pump did not exit after EOF")
	}
	if interaction.closeCallCount() != 1 {
		t.Fatalf("CloseSend calls = %d, want 1", interaction.closeCallCount())
	}
}

func TestPromptAttachInputCancellationUnblocksTurnWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan RunAttachInput, 1)
	received := make(chan struct{}, 1)
	interaction := newObservedRuntimeInteraction()
	input := &promptWrapperInput{interaction: interaction}
	done := make(chan struct{})

	go func() {
		defer close(done)
		pumpRunPromptAttachInput(ctx, func() (RunAttachInput, error) {
			req := <-requests
			received <- struct{}{}
			return req, nil
		}, promptInputPump{Input: input, TurnReady: make(chan struct{}, 1)})
	}()

	requests <- humanMessageAttachRequest("queued")
	<-received
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("prompt input pump did not exit after cancellation")
	}
	assertNoRuntimeInputFrame(t, interaction.sent)
	if interaction.closeCallCount() != 1 {
		t.Fatalf("CloseSend calls = %d, want 1", interaction.closeCallCount())
	}
}

func humanMessageAttachRequest(message string) RunAttachInput {
	return RunAttachInput{Kind: RunAttachInputHumanMessage, Text: message}
}

func receiveRuntimeInputFrame(t *testing.T, frames <-chan driverpkg.RuntimeInputFrame) driverpkg.RuntimeInputFrame {
	t.Helper()
	select {
	case frame := <-frames:
		return frame
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for runtime input frame")
	}
	return driverpkg.RuntimeInputFrame{}
}

func assertNoRuntimeInputFrame(t *testing.T, frames <-chan driverpkg.RuntimeInputFrame) {
	t.Helper()
	select {
	case frame := <-frames:
		t.Fatalf("unexpected runtime input frame: %s", frame.Data)
	default:
	}
}

func assertPromptRuntimeFrame(t *testing.T, frame driverpkg.RuntimeInputFrame, frameType, message string) {
	t.Helper()
	var payload struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(frame.Data, &payload); err != nil {
		t.Fatalf("decode runtime input frame: %v", err)
	}
	if payload.Type != frameType || payload.Message != message {
		t.Fatalf("runtime input frame = %#v, want type=%q message=%q", payload, frameType, message)
	}
}

type observedRuntimeInteraction struct {
	sent       chan driverpkg.RuntimeInputFrame
	closed     chan struct{}
	closeOnce  sync.Once
	mu         sync.Mutex
	closeCalls int
}

func newObservedRuntimeInteraction() *observedRuntimeInteraction {
	return &observedRuntimeInteraction{
		sent:   make(chan driverpkg.RuntimeInputFrame, 4),
		closed: make(chan struct{}),
	}
}

func (i *observedRuntimeInteraction) Send(frame driverpkg.RuntimeInputFrame) error {
	i.sent <- frame
	return nil
}

func (i *observedRuntimeInteraction) CloseSend() error {
	i.mu.Lock()
	i.closeCalls++
	i.mu.Unlock()
	i.closeOnce.Do(func() { close(i.closed) })
	return nil
}

func (*observedRuntimeInteraction) Recv() (driverpkg.RuntimeOutputFrame, error) {
	return driverpkg.RuntimeOutputFrame{}, errors.New("unused")
}

func (*observedRuntimeInteraction) Wait() (driverpkg.RuntimeResult, error) {
	return driverpkg.RuntimeResult{}, errors.New("unused")
}

func (i *observedRuntimeInteraction) closeCallCount() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.closeCalls
}

type closingRuntimeInteraction struct {
	sent       []driverpkg.RuntimeInputFrame
	closeCalls int
}

func (i *closingRuntimeInteraction) Send(frame driverpkg.RuntimeInputFrame) error {
	i.sent = append(i.sent, frame)
	return nil
}

func (i *closingRuntimeInteraction) CloseSend() error {
	i.closeCalls++
	return nil
}

func (*closingRuntimeInteraction) Recv() (driverpkg.RuntimeOutputFrame, error) {
	return driverpkg.RuntimeOutputFrame{}, errors.New("unused")
}

func (*closingRuntimeInteraction) Wait() (driverpkg.RuntimeResult, error) {
	return driverpkg.RuntimeResult{}, errors.New("unused")
}

func TestPromptAttachHumanMessageMaterializesFiles(t *testing.T) {
	interaction := newObservedRuntimeInteraction()
	pump := promptInputPump{
		Input: &promptWrapperInput{interaction: interaction},
		Materialize: func(text string, parts []agentinput.Part) (string, []execution.ResolvedFile, error) {
			if text != "look" || len(parts) != 1 || parts[0].File == nil {
				t.Fatalf("materialize(%q, %+v)", text, parts)
			}
			return "look\n\nAttached files:\n- /workspace/a.csv", nil, nil
		},
	}
	parts := []agentinput.Part{
		agentinput.FilePart(agentinput.File{Name: "a.csv", Source: agentinput.SourceInline, Data: []byte("a,b\n")}),
	}
	if !forwardPromptHumanMessage(context.Background(), pump, "look", parts, "f-1") {
		t.Fatal("forwardPromptHumanMessage returned false")
	}
	frame := receiveRuntimeInputFrame(t, interaction.sent)
	assertPromptRuntimeFrame(t, frame, "human_message", "look\n\nAttached files:\n- /workspace/a.csv")
}

func TestPromptAttachHumanMessageMaterializeFailureCancels(t *testing.T) {
	interaction := newObservedRuntimeInteraction()
	pump := promptInputPump{
		Input: &promptWrapperInput{interaction: interaction},
		Materialize: func(string, []agentinput.Part) (string, []execution.ResolvedFile, error) {
			return "", nil, errors.New("too large")
		},
	}
	parts := []agentinput.Part{
		agentinput.FilePart(agentinput.File{Name: "a.csv", Source: agentinput.SourceInline, Data: []byte("a,b\n")}),
	}
	if forwardPromptHumanMessage(context.Background(), pump, "look", parts, "f-2") {
		t.Fatal("forwardPromptHumanMessage returned true, want cancellation")
	}
	frame := receiveRuntimeInputFrame(t, interaction.sent)
	var payload struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(frame.Data, &payload); err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	if payload.Type != "cancel" {
		t.Fatalf("frame type = %q, want cancel", payload.Type)
	}
}

func TestAttachInitialMessageDoesNotDuplicateStoredText(t *testing.T) {
	parts := []agentinput.Part{
		agentinput.TextPart("already merged"),
		agentinput.FilePart(agentinput.File{Name: "a.csv", Source: agentinput.SourceInline, Data: []byte("a")}),
	}
	got, _, err := attachInitialMessage("prompt", parts, func(text string, got []agentinput.Part) (string, []execution.ResolvedFile, error) {
		if text != "" {
			t.Fatalf("materialize prefix = %q, want empty", text)
		}
		if len(got) != 2 {
			t.Fatalf("parts = %d, want 2", len(got))
		}
		return "merged", nil, nil
	})
	if err != nil || got != "merged" {
		t.Fatalf("got = %q, err = %v", got, err)
	}
}

func TestAttachInitialMessagePrefixesPromptWithoutTextParts(t *testing.T) {
	parts := []agentinput.Part{
		agentinput.FilePart(agentinput.File{Name: "a.csv", Source: agentinput.SourceInline, Data: []byte("a")}),
	}
	got, _, err := attachInitialMessage("look", parts, func(text string, got []agentinput.Part) (string, []execution.ResolvedFile, error) {
		if text != "look" {
			t.Fatalf("materialize prefix = %q, want look", text)
		}
		return "look\n\nAttached files", nil, nil
	})
	if err != nil || got != "look\n\nAttached files" {
		t.Fatalf("got = %q, err = %v", got, err)
	}
}

func TestAttachInitialMessageWithoutPartsIsPrompt(t *testing.T) {
	got, _, err := attachInitialMessage("plain", nil, func(string, []agentinput.Part) (string, []execution.ResolvedFile, error) {
		t.Fatal("materialize called without parts")
		return "", nil, nil
	})
	if err != nil || got != "plain" {
		t.Fatalf("got = %q, err = %v", got, err)
	}
}

// The start frame may carry prompt and input together. The attach path must
// execute the admitted request, where Normalize has already prepended the
// prompt, instead of the raw start frame that would drop it.
func TestPromptAttachStartFrameMergesPromptWithInput(t *testing.T) {
	controller, configDB, runtime := newTestRunAttachController(t, []driverpkg.RuntimeOutputFrame{
		{Type: driverpkg.RuntimeOutputStarted},
		{Type: driverpkg.RuntimeOutputStdout, Data: []byte(`{"v":1,"seq":0,"type":"started","provider":"claude","sessionId":"thread-1"}` + "\n")},
		{Type: driverpkg.RuntimeOutputStdout, Data: []byte(`{"v":1,"seq":1,"type":"result","provider":"claude","sessionId":"thread-1","stopReason":"eof","finalText":"done\n","transcript":"done\n"}` + "\n")},
		{Type: driverpkg.RuntimeOutputResult, Result: &driverpkg.RuntimeResult{OperationID: "run-attach", ExitCode: 0, Success: true}},
	})
	configDB.revision.SpecJSON = `{"agents":[{"name":"worker","provider":"claude"}]}`
	received := false
	receive := func() (RunAttachInput, error) {
		if received {
			return RunAttachInput{}, io.EOF
		}
		received = true
		return RunAttachInput{
			Kind: RunAttachInputStart,
			Mode: RunAttachModePrompt,
			Request: RunAgentRequest{
				ProjectID: "project-1",
				AgentName: "worker",
				Prompt:    "A",
				Input: []agentinput.Part{
					agentinput.TextPart("B"),
					agentinput.FilePart(agentinput.File{Name: "a.csv", Source: agentinput.SourceInline, Data: []byte("a,b\n")}),
				},
			},
		}, nil
	}
	if err := controller.RunProjectCommandAttach(context.Background(), receive, func(RunAttachOutput) error { return nil }); err != nil {
		t.Fatalf("RunProjectCommandAttach: %v", err)
	}
	if runtime.interaction == nil || len(runtime.interaction.sent) < 2 {
		t.Fatalf("runtime sent frames = %#v, want start and human message", runtime.interaction)
	}
	var frame struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(runtime.interaction.sent[1].Data, &frame); err != nil {
		t.Fatalf("decode human frame: %v", err)
	}
	if frame.Type != "human_message" {
		t.Fatalf("frame type = %q, want human_message", frame.Type)
	}
	if !strings.HasPrefix(frame.Message, "A\n\nB") {
		t.Fatalf("human message %q does not start with the merged prompt", frame.Message)
	}
	for _, want := range []string{"Attached files", ".agent-compose/uploads/", "a.csv"} {
		if !strings.Contains(frame.Message, want) {
			t.Fatalf("human message %q does not contain %q", frame.Message, want)
		}
	}
}

func TestPromptAttachCancelBypassesQueuedTurn(t *testing.T) {
	session := NewInteractiveSession("r")
	session.enablePromptInterrupt()
	session.beginInitialPromptTurn()
	interaction := newObservedRuntimeInteraction()
	done := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	defer session.Close(InteractiveSessionCanceled)
	go func() {
		defer close(done)
		pumpRunPromptAttachInput(ctx, session.Receive(), promptInputPump{
			Input: &promptWrapperInput{interaction: interaction}, TurnReady: make(chan struct{}), Interrupt: session.interrupt,
		})
	}()
	// One turn is held by the gate, the rest fill the input channel.
	for range cap(session.input) + 1 {
		if err := session.Send(ctx, humanMessageAttachRequest("queued")); err != nil {
			t.Fatal(err)
		}
	}
	if err := session.Send(ctx, RunAttachInput{Kind: RunAttachInputCancel, Reason: "stop"}); err != nil {
		t.Fatal(err)
	}
	assertPromptRuntimeFrame(t, receiveRuntimeInputFrame(t, interaction.sent), "cancel", "stop")
	<-done
	assertNoRuntimeInputFrame(t, interaction.sent)
}
