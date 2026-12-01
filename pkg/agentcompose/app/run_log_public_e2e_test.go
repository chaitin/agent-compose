package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/samber/do/v2"

	"github.com/chaitin/agent-compose/pkg/agentcompose/adapters"
	"github.com/chaitin/agent-compose/pkg/cleanup"
	"github.com/chaitin/agent-compose/pkg/execution"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runhistory"
	"github.com/chaitin/agent-compose/pkg/runlog"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

// The run log is written by the daemon, so this public-service E2E drives it
// through the production HTTP routes and service graph: an Agent Run and a
// scheduler with shell, exec and SDK-agent steps, read back as structured
// entries, text and messages, and again after retention archived the logs.
// Only the external sandbox runtime is a controlled substitute: it plays a
// guest that streams agent events and a command that calls the SDK.
const runLogPublicE2EScript = `
function main() {
  const shell = scheduler.shell("printf shell-step-output", { sandboxPolicy: "sticky" });
  if (!shell.success) throw new Error("shell failed");
  const exec = scheduler.exec({ command: "sdk-step", sandboxPolicy: "sticky" });
  if (!exec.success) throw new Error("exec failed");
  const agent = scheduler.agent("scheduled question", { sandboxPolicy: "sticky" });
  return { shell: shell.output, exec: exec.output, answer: agent.text };
}
scheduler.cron("manual", "0 0 1 1 *", main);
`

func TestE2EPublicRunLogHistoryAndArchive(t *testing.T) {
	// Retention is enabled but only reached when the cleaner's clock is moved
	// past it below, so nothing is archived while the runs are written.
	t.Setenv("RUN_LOG_RETENTION_TTL", "1h")
	t.Setenv("CLEANUP_INTERVAL", "1h")
	runtime := &runLogPublicE2ERuntime{alive: make(map[string]bool)}
	s := newPublicE2EService(t, runtime)
	source := filepath.Join(s.root, "project")
	writeSkillsPublicE2EFile(t, filepath.Join(source, "workspace", "README.md"), "run log e2e")
	projectID := s.apply(t, &agentcomposev2.ProjectSpec{Name: "run-log-e2e", Agents: []*agentcomposev2.AgentSpec{{
		Name: "worker", Provider: "codex", Image: "guest:e2e",
		Workspace: &agentcomposev2.WorkspaceSpec{Provider: "file", Path: "./workspace"},
		Scheduler: &agentcomposev2.SchedulerSpec{Enabled: true, Script: runLogPublicE2EScript},
	}}}, source)

	first := s.runLogAgent(t, projectID, "", "first question")
	sandboxID := first.GetSummary().GetSandboxId()
	second := s.runLogAgent(t, projectID, sandboxID, "second question")
	for _, run := range []*agentcomposev2.RunDetail{first, second} {
		s.assertRunLog(t, run.GetSummary().GetRunId(), runLogPublicE2EAnswer(run))
	}
	s.assertRunMessages(t, first, second)

	schedulerRun, cells := s.runLogScheduler(t, projectID)

	// Move the cleaner past retention. The logs leave the data root for the
	// archive: reading them in place is then refused as a precondition, while
	// the messages and the run summary stay available.
	runner := do.MustInvoke[*cleanup.Runner](s.di)
	runner.Now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	runner.Start(s.ctx)
	runArchives := map[string]string{}
	for _, run := range []*agentcomposev2.RunDetail{first, second} {
		runArchives[runhistory.RunLogArchivePath(s.config.RunLogArchiveRoot, run.GetSummary().GetRunId())] = runLogPublicE2EAnswer(run)
	}
	cellsArchive := runhistory.SchedulerCellsArchivePath(s.config.RunLogArchiveRoot, schedulerRun.GetSchedulerId(), schedulerRun.GetRunId())
	waitForRunLogPublicE2E(t, "run and step logs archived", func() bool {
		for path := range runArchives {
			if _, err := os.Stat(path); err != nil {
				return false
			}
		}
		_, err := os.Stat(cellsArchive)
		return err == nil
	})
	if err := runner.Shutdown(s.ctx); err != nil {
		t.Fatal(err)
	}
	for path, answer := range runArchives {
		assertRunLogPublicE2EArchive(t, path, answer)
	}
	assertRunLogPublicE2EArchive(t, cellsArchive, "shell-step-output", "sdk-step-output", "sdk answer")
	for _, run := range []*agentcomposev2.RunDetail{first, second} {
		s.assertArchivedLog(t, &agentcomposev2.FollowRunLogsRequest{RunId: run.GetSummary().GetRunId(), Structured: true})
		response, err := s.runs.GetRun(s.ctx, connect.NewRequest(&agentcomposev2.GetRunRequest{RunId: run.GetSummary().GetRunId()}))
		if err != nil {
			t.Fatalf("GetRun after archive: %v", err)
		}
		if response.Msg.GetRun().GetSummary().GetLogSummary().GetToolCalls() != 1 {
			t.Fatalf("archived run lost its log summary: %v", response.Msg.GetRun().GetSummary())
		}
	}
	s.assertRunMessages(t, first, second)
	for cellID := range cells {
		s.assertArchivedLog(t, &agentcomposev2.FollowRunLogsRequest{SchedulerRunId: schedulerRun.GetRunId(), CellId: cellID})
	}
}

func (s skillsPublicE2EService) assertArchivedLog(t *testing.T, request *agentcomposev2.FollowRunLogsRequest) {
	t.Helper()
	if _, _, err := s.readRunLog(request); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "archived") {
		t.Fatalf("archived log %v: %v", request, err)
	}
}

func assertRunLogPublicE2EArchive(t *testing.T, path string, want ...string) {
	t.Helper()
	content, err := runlog.ReadArchivedLog(path)
	if err != nil {
		t.Fatalf("read archive %s: %v", path, err)
	}
	for _, text := range want {
		if !strings.Contains(string(content), text) {
			t.Fatalf("archive %s lost %q", path, text)
		}
	}
}

func (s skillsPublicE2EService) runLogAgent(t *testing.T, projectID, sandboxID, prompt string) *agentcomposev2.RunDetail {
	t.Helper()
	response, err := s.runs.RunAgent(s.ctx, connect.NewRequest(&agentcomposev2.RunAgentRequest{
		ProjectId: projectID, AgentName: "worker", SandboxId: sandboxID, Prompt: prompt,
		Source:        agentcomposev2.RunSource_RUN_SOURCE_API,
		CleanupPolicy: agentcomposev2.RunSandboxCleanupPolicy_RUN_SANDBOX_CLEANUP_POLICY_KEEP_RUNNING,
	}))
	if err != nil {
		t.Fatalf("RunAgent: %v", err)
	}
	run := response.Msg.GetRun()
	if run.GetSummary().GetStatus() != agentcomposev2.RunStatus_RUN_STATUS_SUCCEEDED {
		t.Fatalf("agent run did not succeed: %v", run)
	}
	return run
}

// runLogPublicE2EAnswer is what the substitute guest answers for the run's
// prompt; it ends the turn with the same text it streamed.
func runLogPublicE2EAnswer(run *agentcomposev2.RunDetail) string {
	return "answer to " + run.GetPrompt()
}

func (s skillsPublicE2EService) followRunLog(t *testing.T, request *agentcomposev2.FollowRunLogsRequest) ([]*agentcomposev2.RunLogEntry, string) {
	t.Helper()
	entries, text, err := s.readRunLog(request)
	if err != nil {
		t.Fatalf("FollowRunLogs %v: %v", request, err)
	}
	return entries, text
}

func (s skillsPublicE2EService) readRunLog(request *agentcomposev2.FollowRunLogsRequest) ([]*agentcomposev2.RunLogEntry, string, error) {
	stream, err := s.runs.FollowRunLogs(s.ctx, connect.NewRequest(request))
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = stream.Close() }()
	var entries []*agentcomposev2.RunLogEntry
	var text strings.Builder
	for stream.Receive() {
		entries = append(entries, stream.Msg().GetEntries()...)
		text.WriteString(stream.Msg().GetData())
	}
	if err := stream.Err(); err != nil && !errors.Is(err, io.EOF) {
		return nil, "", err
	}
	return entries, text.String(), nil
}

func (s skillsPublicE2EService) assertRunLog(t *testing.T, runID, answer string) {
	t.Helper()
	entries, _ := s.followRunLog(t, &agentcomposev2.FollowRunLogsRequest{RunId: runID, Structured: true})
	var prompt, tool, result, finalText bool
	for _, entry := range entries {
		switch {
		case entry.GetUserInput() != nil:
			prompt = true
		case entry.GetToolCall() != nil:
			tool = entry.GetToolCall().GetName() == "shell"
		case entry.GetToolResult() != nil:
			result = strings.Contains(entry.GetToolResult().GetOutput(), "/workspace")
		case entry.GetTurnEnd() != nil:
			finalText = entry.GetTurnEnd().GetFinalText() == answer
		}
	}
	if !prompt || !tool || !result || !finalText {
		t.Fatalf("run %s structured log: prompt=%t tool=%t result=%t final=%t entries=%v", runID, prompt, tool, result, finalText, entries)
	}
	_, text := s.followRunLog(t, &agentcomposev2.FollowRunLogsRequest{RunId: runID})
	if strings.Count(text, answer) != 1 {
		t.Fatalf("run %s text view must hold the answer once: %q", runID, text)
	}
}

func (s skillsPublicE2EService) assertRunMessages(t *testing.T, first, second *agentcomposev2.RunDetail) {
	t.Helper()
	response, err := s.runs.ListRunMessages(s.ctx, connect.NewRequest(&agentcomposev2.ListRunMessagesRequest{RunId: first.GetSummary().GetRunId()}))
	if err != nil {
		t.Fatalf("ListRunMessages by run: %v", err)
	}
	if got := runLogPublicE2EMessageTexts(response.Msg.GetMessages()); got != first.GetPrompt()+"|"+runLogPublicE2EAnswer(first) {
		t.Fatalf("run messages = %s", got)
	}
	// One message per page walks both runs of the sandbox in order.
	var texts []string
	token := ""
	for page := 0; ; page++ {
		if page > 8 {
			t.Fatal("sandbox message pages did not end")
		}
		response, err := s.runs.ListRunMessages(s.ctx, connect.NewRequest(&agentcomposev2.ListRunMessagesRequest{SandboxId: first.GetSummary().GetSandboxId(), Limit: 1, PageToken: token}))
		if err != nil {
			t.Fatalf("ListRunMessages by sandbox: %v", err)
		}
		texts = append(texts, runLogPublicE2EMessageTexts(response.Msg.GetMessages()))
		if token = response.Msg.GetNextPageToken(); token == "" {
			break
		}
	}
	// Runs are ordered by creation time, then ID; both may share a second.
	older, newer := first, second
	if a, b := first.GetSummary(), second.GetSummary(); b.GetCreatedAt().AsTime().Before(a.GetCreatedAt().AsTime()) ||
		b.GetCreatedAt().AsTime().Equal(a.GetCreatedAt().AsTime()) && b.GetRunId() < a.GetRunId() {
		older, newer = second, first
	}
	want := []string{older.GetPrompt(), runLogPublicE2EAnswer(older), newer.GetPrompt(), runLogPublicE2EAnswer(newer)}
	if strings.Join(texts, "|") != strings.Join(want, "|") {
		t.Fatalf("sandbox messages = %q, want %q", texts, want)
	}
	if _, err := s.runs.ListRunMessages(s.ctx, connect.NewRequest(&agentcomposev2.ListRunMessagesRequest{RunId: first.GetSummary().GetRunId(), PageToken: "not-a-token"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid page token: %v", err)
	}
}

func runLogPublicE2EMessageTexts(messages []*agentcomposev2.RunMessage) string {
	texts := make([]string, 0, len(messages))
	for _, message := range messages {
		texts = append(texts, message.GetText())
	}
	return strings.Join(texts, "|")
}

// runLogScheduler runs the scheduler once and returns its run and the step
// output each command cell logged.
func (s skillsPublicE2EService) runLogScheduler(t *testing.T, projectID string) (*agentcomposev2.SchedulerRun, map[string]string) {
	t.Helper()
	project := &agentcomposev2.ProjectRef{Selector: &agentcomposev2.ProjectRef_ProjectId{ProjectId: projectID}}
	response, err := s.projects.RunScheduler(s.ctx, connect.NewRequest(&agentcomposev2.RunSchedulerRequest{Project: project, AgentName: "worker", TriggerId: "manual"}))
	if err != nil {
		t.Fatalf("RunScheduler: %v", err)
	}
	run := response.Msg.GetRun()
	if run.GetStatus() != agentcomposev2.SchedulerRunStatus_SCHEDULER_RUN_STATUS_SUCCEEDED {
		t.Fatalf("scheduler run did not succeed: %v", run)
	}
	events, err := s.projects.ListProjectSchedulerEvents(s.ctx, connect.NewRequest(&agentcomposev2.ListProjectSchedulerEventsRequest{Project: project, AgentName: "worker", Limit: 100}))
	if err != nil {
		t.Fatalf("ListProjectSchedulerEvents: %v", err)
	}
	cells := map[string]string{}
	for _, event := range events.Msg.GetEvents() {
		if event.GetRunId() == run.GetRunId() && event.GetType() == "scheduler.command.completed" {
			cells[event.GetLinkedCellId()] = ""
		}
	}
	if len(cells) != 2 {
		t.Fatalf("scheduler command cells = %v", cells)
	}
	for cellID := range cells {
		_, text := s.followRunLog(t, &agentcomposev2.FollowRunLogsRequest{SchedulerRunId: run.GetRunId(), CellId: cellID})
		cells[cellID] = text
		s.assertCellLog(t, run.GetRunId(), cellID, text)
	}
	var outputs []string
	for _, text := range cells {
		outputs = append(outputs, text)
	}
	joined := strings.Join(outputs, "\n")
	if !strings.Contains(joined, "shell-step-output") || !strings.Contains(joined, "sdk-step-output") || !strings.Contains(joined, "sdk answer") {
		t.Fatalf("scheduler step logs = %q", outputs)
	}
	children, err := s.runs.ListRuns(s.ctx, connect.NewRequest(&agentcomposev2.ListRunsRequest{ProjectId: projectID, SchedulerRunId: run.GetRunId(), Limit: 10}))
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(children.Msg.GetRuns()) != 1 || children.Msg.GetRuns()[0].GetStatus() != agentcomposev2.RunStatus_RUN_STATUS_SUCCEEDED {
		t.Fatalf("scheduler agent child runs = %v", children.Msg.GetRuns())
	}
	if !strings.Contains(run.GetResultJson(), "answer to scheduled question") {
		t.Fatalf("scheduler result = %s", run.GetResultJson())
	}
	return run, cells
}

// assertCellLog checks that a step's structured log renders to the text view:
// the SDK call is recorded as an agent invocation, not as raw frame bytes.
func (s skillsPublicE2EService) assertCellLog(t *testing.T, schedulerRunID, cellID, want string) {
	t.Helper()
	entries, _ := s.followRunLog(t, &agentcomposev2.FollowRunLogsRequest{SchedulerRunId: schedulerRunID, CellId: cellID, Structured: true})
	_, text := s.followRunLog(t, &agentcomposev2.FollowRunLogsRequest{SchedulerRunId: schedulerRunID, CellId: cellID})
	if text != want || len(entries) == 0 || strings.Contains(text, "__AC_AGENT_FRAME__") {
		t.Fatalf("cell %s log: text=%q want=%q entries=%v", cellID, text, want, entries)
	}
	if !strings.Contains(text, "sdk-step-output") {
		return
	}
	var invocation bool
	for _, entry := range entries {
		if entry.GetInvocationId() != "" {
			invocation = true
		}
	}
	if !invocation {
		t.Fatalf("SDK step lost its agent invocation: %v", entries)
	}
}

func waitForRunLogPublicE2E(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// runLogPublicE2ERuntime stands in for a sandbox runtime. A prompt streams
// the frames a current guest writes; "sdk-step" is a command whose SDK call
// reports its agent on stderr; other commands print their printf argument.
type runLogPublicE2ERuntime struct {
	mu    sync.Mutex
	alive map[string]bool
}

func (r *runLogPublicE2ERuntime) ForDriver(string) (adapters.SandboxRuntime, error) { return r, nil }
func (r *runLogPublicE2ERuntime) ForSession(*domain.Sandbox) (adapters.SandboxRuntime, error) {
	return r, nil
}

func (r *runLogPublicE2ERuntime) EnsureSandbox(_ context.Context, sandbox *domain.Sandbox, _ domain.VMState, _ domain.ProxyState) (domain.SandboxVMInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.alive[sandbox.Summary.ID] = true
	return domain.SandboxVMInfo{BoxID: "e2e-" + sandbox.Summary.ID}, nil
}

func (r *runLogPublicE2ERuntime) StopSandbox(_ context.Context, sandbox *domain.Sandbox, _ domain.VMState) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.alive[sandbox.Summary.ID] = false
	return false, nil
}

func (r *runLogPublicE2ERuntime) RemoveSandbox(_ context.Context, sandbox *domain.Sandbox, _ domain.VMState) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.alive, sandbox.Summary.ID)
	return nil
}

func (r *runLogPublicE2ERuntime) Exec(ctx context.Context, sandbox *domain.Sandbox, state domain.VMState, spec domain.ExecSpec) (domain.ExecResult, error) {
	return r.ExecStream(ctx, sandbox, state, spec, nil)
}

func (r *runLogPublicE2ERuntime) ExecStream(_ context.Context, sandbox *domain.Sandbox, state domain.VMState, spec domain.ExecSpec, stream domain.ExecStreamWriter) (domain.ExecResult, error) {
	r.mu.Lock()
	alive := r.alive[sandbox.Summary.ID]
	r.mu.Unlock()
	if !alive || state.BoxID != "e2e-"+sandbox.Summary.ID {
		return domain.ExecResult{}, fmt.Errorf("executed without its persisted running runtime")
	}
	var result domain.ExecResult
	write := func(stdio domain.StdioStream, text string) {
		if stdio == domain.StdioStderr {
			result.Stderr += text
		} else {
			result.Stdout += text
		}
		result.Output += text
		if stream != nil {
			stream(domain.ExecChunk{Text: text, Stream: stdio})
		}
	}
	command := strings.Join(append([]string{spec.Command}, spec.Args...), " ")
	// A scheduler step reaches the guest runtime as a request file; the
	// runtime streams the step's output and ends with its result payload.
	runtimeExec := strings.Contains(command, "agent-compose-runtime exec ")
	if runtimeExec {
		request, err := runLogPublicE2EGuestFile(sandbox, command, "--request-file")
		if err != nil {
			return domain.ExecResult{}, err
		}
		command = request
	}
	seq := 0
	switch {
	case spec.Env[execution.AgentOutputEnv] != "":
		prompt, err := runLogPublicE2EGuestFile(sandbox, command, "--message-file")
		if err != nil {
			return domain.ExecResult{}, err
		}
		answer := "answer to " + prompt
		for _, frame := range []map[string]any{
			{"type": "agent_event", "event": map[string]any{"kind": "tool_call", "id": "tool", "name": "shell", "command": "pwd"}},
			{"type": "agent_event", "event": map[string]any{"kind": "tool_result", "id": "tool", "output": "/workspace\n", "ok": true}},
			{"type": "agent_event", "event": map[string]any{"kind": "text_delta", "text": answer}},
			{"type": "agent_event", "event": map[string]any{"kind": "usage", "inputTokens": 3, "outputTokens": 5}},
			{"type": "result", "provider": "codex", "threadId": "thread-" + sandbox.Summary.ID, "finalText": answer, "finalTextSource": "provider_message", "stopReason": "completed"},
		} {
			seq++
			write(domain.StdioStdout, runLogPublicE2EWire("", seq, frame))
		}
	case strings.Contains(command, "sdk-step"):
		for _, frame := range []map[string]any{
			{"type": "started", "prompt": "sdk question"},
			{"type": "agent_event", "event": map[string]any{"kind": "text_delta", "text": "sdk answer"}},
			{"type": "agent_turn_completed", "stopReason": "completed", "finalText": "sdk answer"},
		} {
			frame["invocationId"] = "sdk-call"
			write(domain.StdioStderr, runLogPublicE2EWire(execution.CommandAgentPrefix, seq, frame))
			seq++
		}
		write(domain.StdioStdout, "sdk-step-output")
	case strings.Contains(command, "printf "):
		write(domain.StdioStdout, command[strings.LastIndex(command, "printf ")+len("printf "):])
	default:
		return domain.ExecResult{}, fmt.Errorf("unexpected runtime command %q", command)
	}
	if runtimeExec {
		payload, err := json.Marshal(domain.RuntimeCommandResult{Stdout: result.Stdout, Output: result.Stdout, Success: true})
		if err != nil {
			return domain.ExecResult{}, err
		}
		write(domain.StdioStdout, "\n"+execution.CommandResultPrefix+string(payload)+"\n")
	}
	result.Success = true
	return result, nil
}

func runLogPublicE2EWire(prefix string, seq int, frame map[string]any) string {
	frame["v"], frame["seq"] = 1, seq
	encoded, err := json.Marshal(frame)
	if err != nil {
		panic(err)
	}
	return prefix + string(encoded) + "\n"
}

// runLogPublicE2EGuestFile reads the file the daemon handed the guest runtime
// with flag, from the sandbox's state directory on the host.
func runLogPublicE2EGuestFile(sandbox *domain.Sandbox, command, flag string) (string, error) {
	_, rest, found := strings.Cut(command, flag+" '")
	guestPath, _, closed := strings.Cut(rest, "'")
	if !found || !closed || !strings.HasPrefix(guestPath, "/data/") {
		return "", fmt.Errorf("runtime command without %s: %q", flag, command)
	}
	content, err := os.ReadFile(filepath.Join(execution.HostSandboxDir(sandbox), strings.TrimPrefix(guestPath, "/data/")))
	return strings.TrimSpace(string(content)), err
}
