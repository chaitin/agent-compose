package adapters

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/chaitin/agent-compose/pkg/execution"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runlog"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/storage/sandboxstore"
)

type sdkCommandRuntime struct{ fakeSchedulerCommandRuntime }

func (sdkCommandRuntime) ExecStream(_ context.Context, _ *domain.Sandbox, _ domain.VMState, _ domain.ExecSpec, stream domain.ExecStreamWriter) (domain.ExecResult, error) {
	var rawStderr strings.Builder
	for _, id := range []string{"a1", "a2"} {
		frames := []map[string]any{
			{"type": "started", "prompt": "prompt " + id},
			{"type": "agent_event", "event": map[string]any{"kind": "tool_call", "id": "same", "name": "shell", "status": "completed", "input": map[string]string{"command": "pwd"}}},
			{"type": "agent_event", "event": map[string]any{"kind": "text_delta", "text": "answer " + id}},
			{"type": "agent_turn_completed", "stopReason": "stop", "finalText": "answer " + id},
		}
		for seq, frame := range frames {
			frame["v"], frame["seq"], frame["invocationId"] = 1, seq, id
			encoded, err := json.Marshal(frame)
			if err != nil {
				return domain.ExecResult{}, err
			}
			wire := execution.CommandAgentPrefix + string(encoded) + "\n"
			rawStderr.WriteString(wire)
			// Split inside both the marker and JSON, as runtime drivers may do.
			for _, chunk := range []string{wire[:3], wire[3:22], wire[22:]} {
				stream(domain.ExecChunk{Stream: domain.StdioStderr, Text: chunk})
			}
		}
	}
	const stdout = "shell continued\n"
	stream(domain.ExecChunk{Text: stdout})
	result := domain.RuntimeCommandResult{Stdout: stdout, Output: stdout, ExitCode: 0, Success: true}
	encoded, err := json.Marshal(result)
	if err != nil {
		return domain.ExecResult{}, err
	}
	payload := execution.CommandResultPrefix + string(encoded) + "\n"
	stream(domain.ExecChunk{Text: payload})
	return domain.ExecResult{Stdout: stdout + payload, Stderr: rawStderr.String(), Output: rawStderr.String() + stdout + payload, Success: true}, nil
}

func TestSchedulerSDKAgentsWriteStructuredCellLogs(t *testing.T) {
	ctx := context.Background()
	config := schedulerCommandFacadeTestConfig(t.TempDir())
	store, err := sandboxstore.NewWithConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	sandbox, err := store.CreateSandbox(ctx, "sdk commands", "", config.RuntimeDriver, "guest:latest", "", domain.SandboxTypeScript, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sandbox.Summary.VMStatus = domain.VMStatusRunning
	if err := store.UpdateSandbox(ctx, sandbox); err != nil {
		t.Fatal(err)
	}
	executor := NewSchedulerCommandExecutor(SchedulerCommandExecutorDeps{
		Config: config, Store: store, Runtimes: fakeRuntimeProvider{runtime: sdkCommandRuntime{}}, Streams: sandboxes.NewStreamBrokerForTest(),
	})
	result, err := executor.ExecuteSchedulerCommand(ctx, sandbox, domain.SchedulerCommandRequest{
		Mode: "shell", Script: "sdk agent script", SchedulerID: "scheduler", SchedulerRunID: "s1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Success || result.Stdout != "shell continued\n" || result.Stderr != "" || result.Output != result.Stdout {
		t.Fatalf("command result changed or leaked protocol: %#v", result)
	}
	path, err := runlog.SchedulerCellPath(config.DataRoot, "scheduler", "s1", result.CellID)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := runlog.ReadEntries(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, entry := range entries {
		counts[fmt.Sprintf("%s/%s", entry.InvocationID, entry.Type)]++
	}
	for _, id := range []string{"a1", "a2"} {
		for _, kind := range []string{"user", "text", "tool_call", "turn_end"} {
			if counts[id+"/"+kind] != 1 {
				t.Fatalf("missing or duplicated %s/%s: %v", id, kind, counts)
			}
		}
	}
	if got := runlog.RenderText(entries); strings.Count(got, "answer a1") != 1 || strings.Count(got, "answer a2") != 1 || !strings.HasSuffix(got, result.Stdout) {
		t.Fatalf("rendered cell log = %q", got)
	}
	cells, err := store.ListCells(ctx, sandbox.Summary.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cells) != 0 {
		t.Fatalf("command logs were duplicated in notebook history: %#v", cells)
	}
}

func TestSchedulerCommandLogIgnoresUnorderedOrUnknownCalls(t *testing.T) {
	for _, wire := range []string{
		`{"v":1,"seq":1,"invocationId":"a","type":"agent_event","event":{"kind":"text_delta","text":"bad"}}`,
		`{"v":1,"seq":1,"invocationId":"a","type":"started"}`,
	} {
		var problems int
		log := &schedulerCommandLog{
			visible: func(domain.ExecChunk) { t.Fatal("protocol became visible") },
			problem: func(string, error) { problems++ },
		}
		log.push(domain.ExecChunk{Stream: domain.StdioStderr, Text: execution.CommandAgentPrefix + wire + "\n"})
		log.finish()
		if problems != 1 {
			t.Fatalf("%s reported %d problems", wire, problems)
		}
	}
}

func commandAgentWire(t *testing.T, frame map[string]any) string {
	t.Helper()
	frame["v"] = 1
	encoded, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	return execution.CommandAgentPrefix + string(encoded) + "\n"
}

// Records from two processes sharing stderr interleave. The damaged
// invocation is closed as interrupted with its loss recorded, the other keeps
// its history, and nothing reaches the command's outcome.
func TestSchedulerCommandLogRecordsLostRecordsWithoutFailing(t *testing.T) {
	path, err := runlog.SchedulerCellPath(t.TempDir(), "scheduler", "s1", "cell")
	if err != nil {
		t.Fatal(err)
	}
	writer, err := runlog.Open(path, runlog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var visible strings.Builder
	log := &schedulerCommandLog{writer: writer, visible: func(chunk domain.ExecChunk) { visible.WriteString(chunk.Text) }}
	push := func(text string) { log.push(domain.ExecChunk{Stream: domain.StdioStderr, Text: text}) }
	event := func(id string, seq int, text string) map[string]any {
		return map[string]any{"invocationId": id, "seq": seq, "type": "agent_event", "event": map[string]any{"kind": "text_delta", "text": text}}
	}

	push(commandAgentWire(t, map[string]any{"invocationId": "a", "seq": 0, "type": "started", "prompt": "pa"}))
	push(commandAgentWire(t, event("a", 1, "from a ")))
	damaged := commandAgentWire(t, event("a", 2, "lost"))
	cut := len(damaged) - 10
	push(damaged[:cut] + commandAgentWire(t, map[string]any{"invocationId": "b", "seq": 0, "type": "started", "prompt": "pb"}) + damaged[cut:])
	push(commandAgentWire(t, map[string]any{"invocationId": "a", "seq": 3, "type": "agent_turn_completed", "stopReason": "stop", "finalText": "from a"}))
	push(commandAgentWire(t, event("b", 1, "from b")))
	push(commandAgentWire(t, map[string]any{"invocationId": "b", "seq": 2, "type": "agent_turn_completed", "stopReason": "stop", "finalText": "from b"}))
	push(commandAgentWire(t, event("c", 1, "start lost")))
	log.finish()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	if visible.String() != damaged[cut:] {
		t.Fatalf("visible output = %q, want the damaged tail %q", visible.String(), damaged[cut:])
	}
	entries, err := runlog.ReadEntries(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	stops := map[string]string{}
	for _, entry := range entries {
		key := entry.InvocationID + "/" + string(entry.Type)
		if entry.Type == runlog.EntryError {
			key += "/" + entry.Code
		}
		counts[key]++
		if entry.Type == runlog.EntryTurnEnd {
			stops[entry.InvocationID] = entry.StopReason
		}
	}
	want := map[string]int{
		"a/user": 1, "a/text": 1, "a/error/" + commandAgentEventsLost: 1, "a/turn_end": 1,
		"b/user": 1, "b/text": 1, "b/turn_end": 1,
		"/error/" + commandAgentEventsLost: 1,
	}
	for key, n := range want {
		if counts[key] != n {
			t.Fatalf("%s = %d, want %d; all %v", key, counts[key], n, counts)
		}
	}
	if stops["a"] != "interrupted" || stops["b"] != "stop" || counts["c/user"] != 0 {
		t.Fatalf("stops %v, counts %v", stops, counts)
	}
}

// A cell log that cannot be written is lost history, not a failed command:
// the decoder keeps validating and passing output through.
func TestSchedulerCommandLogWriteFailureDoesNotFailTheCommand(t *testing.T) {
	path, err := runlog.SchedulerCellPath(t.TempDir(), "scheduler", "s1", "cell")
	if err != nil {
		t.Fatal(err)
	}
	writer, err := runlog.Open(path, runlog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var visible strings.Builder
	var failures []error
	log := &schedulerCommandLog{
		writer:  writer,
		visible: func(chunk domain.ExecChunk) { visible.WriteString(chunk.Text) },
		problem: func(_ string, err error) { failures = append(failures, err) },
	}
	for _, wire := range []string{
		`{"v":1,"seq":0,"invocationId":"a","type":"started","prompt":"p"}`,
		`{"v":1,"seq":1,"invocationId":"a","type":"agent_event","event":{"kind":"text_delta","text":"t"}}`,
		`{"v":1,"seq":2,"invocationId":"a","type":"agent_turn_completed","stopReason":"stop","finalText":"t"}`,
		`{"v":1,"seq":0,"invocationId":"b","type":"started","prompt":"p"}`,
	} {
		log.push(domain.ExecChunk{Stream: domain.StdioStderr, Text: "out " + execution.CommandAgentPrefix + wire + "\n"})
	}
	log.finish()
	if len(failures) != 1 {
		t.Fatalf("write failures reported = %v, want exactly one", failures)
	}
	if visible.String() != strings.Repeat("out ", 4) {
		t.Fatalf("visible output = %q", visible.String())
	}
}

type markerStderrRuntime struct{ fakeSchedulerCommandRuntime }

const markerLikeStderr = "echoed " + execution.CommandAgentPrefix + "oops\nend\x1e"

func (markerStderrRuntime) ExecStream(_ context.Context, _ *domain.Sandbox, _ domain.VMState, _ domain.ExecSpec, stream domain.ExecStreamWriter) (domain.ExecResult, error) {
	stream(domain.ExecChunk{Stream: domain.StdioStderr, Text: markerLikeStderr})
	result := domain.RuntimeCommandResult{Stderr: markerLikeStderr, Output: markerLikeStderr, ExitCode: 0, Success: true}
	encoded, err := json.Marshal(result)
	if err != nil {
		return domain.ExecResult{}, err
	}
	payload := execution.CommandResultPrefix + string(encoded) + "\n"
	stream(domain.ExecChunk{Text: payload})
	return domain.ExecResult{Stdout: payload, Stderr: markerLikeStderr, Output: markerLikeStderr + payload, Success: true}, nil
}

// Without a cell log the daemon does not enable agent events, so stderr that
// happens to contain the reserved marker is ordinary output.
func TestSchedulerCommandWithoutCellLogLeavesMarkerStderrAlone(t *testing.T) {
	ctx := context.Background()
	config := schedulerCommandFacadeTestConfig(t.TempDir())
	store, err := sandboxstore.NewWithConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	sandbox, err := store.CreateSandbox(ctx, "plain command", "", config.RuntimeDriver, "guest:latest", "", domain.SandboxTypeScript, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sandbox.Summary.VMStatus = domain.VMStatusRunning
	if err := store.UpdateSandbox(ctx, sandbox); err != nil {
		t.Fatal(err)
	}
	executor := NewSchedulerCommandExecutor(SchedulerCommandExecutorDeps{
		Config: config, Store: store, Runtimes: fakeRuntimeProvider{runtime: markerStderrRuntime{}}, Streams: sandboxes.NewStreamBrokerForTest(),
	})
	result, err := executor.ExecuteSchedulerCommand(ctx, sandbox, domain.SchedulerCommandRequest{Mode: "shell", Script: "echo"})
	if err != nil {
		t.Fatalf("command failed on marker-like stderr: %v", err)
	}
	if !result.Success || result.Stderr != markerLikeStderr {
		t.Fatalf("result = %#v", result)
	}
}
