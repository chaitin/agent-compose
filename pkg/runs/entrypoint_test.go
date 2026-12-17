package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/chaitin/agent-compose/pkg/agentinput"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/execution"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/storage/sandboxstore"
)

func TestValidateReusedSandboxEntrypoint(t *testing.T) {
	wsEntrypoint := &domain.AgentDefinition{
		Name:       "router",
		ConfigJSON: `{"entrypoint":{"command":["node","/workspace/scripts/router.mjs"]}}`,
	}
	wsSpec, err := execution.AgentEntrypointFromDefinition(wsEntrypoint)
	if err != nil {
		t.Fatalf("AgentEntrypointFromDefinition(ws): %v", err)
	}
	optEntrypoint := &domain.AgentDefinition{
		Name:       "router",
		ConfigJSON: `{"entrypoint":{"command":["node","/opt/agent/router.mjs"]}}`,
	}
	optSpec, err := execution.AgentEntrypointFromDefinition(optEntrypoint)
	if err != nil {
		t.Fatalf("AgentEntrypointFromDefinition(opt): %v", err)
	}
	optEntrypointV2 := &domain.AgentDefinition{
		Name:       "router",
		ConfigJSON: `{"entrypoint":{"command":["node","/opt/agent/router-v2.mjs"]}}`,
	}
	autonomous := &domain.AgentDefinition{
		Name:       "router",
		ConfigJSON: `{}`,
	}

	tests := []struct {
		name    string
		tags    []domain.SandboxTag
		rev     int64
		def     *domain.AgentDefinition
		wantErr bool
	}{
		{
			name:    "autonomous sandbox reused by autonomous agent",
			tags:    nil,
			rev:     2,
			def:     autonomous,
			wantErr: false,
		},
		{
			name:    "autonomous sandbox cannot switch to entrypoint",
			tags:    nil,
			rev:     2,
			def:     optEntrypoint,
			wantErr: true,
		},
		{
			name: "entrypoint sandbox cannot switch back to autonomous",
			tags: []domain.SandboxTag{
				{Name: SandboxTagEntrypointDigest, Value: optSpec.ConfigDigest()},
				{Name: SandboxTagEntrypointRevision, Value: "1"},
			},
			rev:     2,
			def:     autonomous,
			wantErr: true,
		},
		{
			name: "entrypoint digest change rejected",
			tags: []domain.SandboxTag{
				{Name: SandboxTagEntrypointDigest, Value: optSpec.ConfigDigest()},
				{Name: SandboxTagEntrypointRevision, Value: "1"},
			},
			rev:     2,
			def:     optEntrypointV2,
			wantErr: true,
		},
		{
			name: "workspace-backed entrypoint same revision allowed",
			tags: []domain.SandboxTag{
				{Name: SandboxTagEntrypointDigest, Value: wsSpec.ConfigDigest()},
				{Name: SandboxTagEntrypointRevision, Value: "10"},
			},
			rev:     10,
			def:     wsEntrypoint,
			wantErr: false,
		},
		{
			name: "workspace-backed entrypoint across revisions rejected",
			tags: []domain.SandboxTag{
				{Name: SandboxTagEntrypointDigest, Value: wsSpec.ConfigDigest()},
				{Name: SandboxTagEntrypointRevision, Value: "10"},
			},
			rev:     11,
			def:     wsEntrypoint,
			wantErr: true,
		},
		{
			name: "same opt path may refer to a different image after upgrade",
			tags: []domain.SandboxTag{
				{Name: SandboxTagEntrypointDigest, Value: optSpec.ConfigDigest()},
				{Name: SandboxTagEntrypointRevision, Value: "10"},
			},
			rev:     11,
			def:     optEntrypoint,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sb := &domain.Sandbox{
				Summary: domain.SandboxSummary{ID: "sb-1", Tags: tc.tags},
			}
			def := *tc.def
			def.ProjectRevision = tc.rev
			tags, err := EntrypointSandboxTags(&def)
			if err != nil {
				t.Fatal(err)
			}
			err = validateReusedSandboxEntrypoint(sb, tags)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if !errors.Is(err, domain.ErrFailedPrecondition) {
					t.Fatalf("error = %v, want ErrFailedPrecondition", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestRequireEntrypointSupportedFailClosed(t *testing.T) {
	ctx := context.Background()
	newFixture := func(t *testing.T, probeOutput string, probeErr error) (*Controller, *domain.Sandbox, *detachRecordingRuntime) {
		t.Helper()
		root := t.TempDir()
		cfg := &appconfig.Config{
			DataRoot:       root,
			SandboxRoot:    filepath.Join(root, "sandboxes"),
			RuntimeDriver:  driverpkg.RuntimeDriverDocker,
			DefaultImage:   "guest:latest",
			GuestStateRoot: "/state",
		}
		store, err := sandboxstore.NewWithConfig(cfg)
		if err != nil {
			t.Fatalf("NewWithConfig: %v", err)
		}
		sb, err := store.CreateSandbox(ctx, "entrypoint cap test", "", driverpkg.RuntimeDriverDocker, "guest:latest", "", domain.SandboxTypeManual, nil, nil, nil)
		if err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}
		if err := store.SaveVMState(sb.Summary.ID, domain.VMState{Driver: driverpkg.RuntimeDriverDocker, BoxID: "box-1"}); err != nil {
			t.Fatalf("SaveVMState: %v", err)
		}
		rt := &detachRecordingRuntime{probeOutput: probeOutput, probeErr: probeErr}
		ctrl := &Controller{
			config: cfg,
			store:  store,
			runtime: func(*domain.Sandbox) (Runtime, error) {
				return rt, nil
			},
		}
		return ctrl, sb, rt
	}

	t.Run("supported guest", func(t *testing.T) {
		ctrl, sb, _ := newFixture(t, `{"detach":true,"entrypoint":true}`, nil)
		if err := ctrl.requireEntrypointSupported(ctx, sb); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("legacy guest without entrypoint fails closed", func(t *testing.T) {
		ctrl, sb, _ := newFixture(t, `{"detach":true}`, nil)
		err := ctrl.requireEntrypointSupported(ctx, sb)
		if !errors.Is(err, domain.ErrUnsupported) {
			t.Fatalf("error = %v, want ErrUnsupported", err)
		}
	})

	t.Run("probe error fails closed", func(t *testing.T) {
		ctrl, sb, _ := newFixture(t, "", errors.New("probe failed"))
		err := ctrl.requireEntrypointSupported(ctx, sb)
		if !errors.Is(err, domain.ErrUnsupported) {
			t.Fatalf("error = %v, want ErrUnsupported", err)
		}
	})
}

func TestPromptWrapperInputEntrypointFrames(t *testing.T) {
	interaction := &fakeRunAttachInteraction{}
	wrapper := &promptWrapperInput{interaction: interaction}

	cfg := &appconfig.Config{
		GuestStateRoot:     "/state",
		GuestWorkspacePath: "/workspace",
		GuestHomePath:      "/root",
	}
	err := wrapper.Start(promptStartFrame{
		Config: cfg,
		Entrypoint: &execution.AgentEntrypointRun{
			AgentEntrypointSpec: execution.AgentEntrypointSpec{Command: []string{"node", "/opt/router.mjs"},
				Cwd: "/opt"},
			Context: execution.AgentEntrypointContext{
				RunID:           "run-1",
				ProjectID:       "proj-1",
				ProjectRevision: 4,
				AgentName:       "router",
				Source:          "manual",
				EffectiveConfig: &execution.AgentEntrypointEffectiveConfig{
					Provider: "codex",
					Model:    "gpt-5",
					Skills:   []string{"review"},
				},
			},
		}})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	err = wrapper.HumanMessageWithFiles("check release", []execution.ResolvedFile{
		{Name: "notes.txt", GuestPath: "/workspace/.agent-compose/uploads/run-1/turn-1/notes.txt", SizeBytes: 12},
	})
	if err != nil {
		t.Fatalf("HumanMessageWithFiles() error = %v", err)
	}

	if len(interaction.sent) != 2 {
		t.Fatalf("sent %d frames, want 2", len(interaction.sent))
	}

	var startFrame map[string]any
	if err := json.Unmarshal(interaction.sent[0].Data, &startFrame); err != nil {
		t.Fatalf("unmarshal start frame: %v", err)
	}
	if startFrame["mode"] != "entrypoint" || startFrame["cwd"] != "/opt" {
		t.Fatalf("startFrame = %#v", startFrame)
	}
	if _, hasProvider := startFrame["provider"]; hasProvider {
		t.Fatalf("entrypoint startFrame must not carry top-level provider: %#v", startFrame)
	}
	if !reflect.DeepEqual(startFrame["command"], []any{"node", "/opt/router.mjs"}) {
		t.Fatalf("startFrame.command = %#v", startFrame["command"])
	}

	var msgFrame map[string]any
	if err := json.Unmarshal(interaction.sent[1].Data, &msgFrame); err != nil {
		t.Fatalf("unmarshal human_message frame: %v", err)
	}
	if msgFrame["type"] != "human_message" || msgFrame["message"] != "check release" {
		t.Fatalf("msgFrame = %#v", msgFrame)
	}
	rawFiles, ok := msgFrame["files"].([]any)
	if !ok || len(rawFiles) != 1 {
		t.Fatalf("msgFrame.files = %#v, want 1 file", msgFrame["files"])
	}
}

func TestIntegrationRunEntrypointCapability(t *testing.T) {
	for _, supported := range []bool{false, true} {
		t.Run(fmt.Sprintf("supported=%t", supported), func(t *testing.T) {
			ctrl, db, _ := newTestRunAttachController(t, nil)
			db.revision.SpecJSON = `{"agents":[{"name":"worker","provider":"codex","entrypoint":{"command":["node","router.mjs"]}}]}`
			rt := &detachRecordingRuntime{probeOutput: fmt.Sprintf(`{"entrypoint":%t}`, supported)}
			ctrl.runtime = func(*domain.Sandbox) (Runtime, error) { return rt, nil }
			executor := &fakeControllerExecutor{}
			ctrl.executor = executor
			got, execErr, err := ctrl.RunProjectAgent(t.Context(), RunAgentRequest{ProjectID: "project-1", AgentName: "worker", Prompt: "hello"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !supported {
				if !errors.Is(execErr, domain.ErrUnsupported) || got.Status != domain.ProjectRunStatusFailed || executor.request.RunID != "" {
					t.Fatalf("unsupported guest: status=%s error=%v invoked=%q", got.Status, execErr, executor.request.RunID)
				}
				return
			}
			if def := executor.request.Definition; def == nil || def.ProjectRevision != got.ProjectRevision || def.ID != got.AgentID {
				t.Fatal("executor did not receive the prepared revision")
			}
			ep := executor.request.Entrypoint
			if execErr != nil || got.Status != domain.ProjectRunStatusSucceeded || ep == nil || ep.Context.RunID != got.RunID || !reflect.DeepEqual(ep.Command, []string{"node", "router.mjs"}) {
				t.Fatalf("run: status=%s error=%v entrypoint=%+v", got.Status, execErr, ep)
			}
		})
	}
}

func TestEntrypointResultSurvivesCompletionAndRecovery(t *testing.T) {
	run := domain.ProjectRunRecord{RunID: "run-1", SandboxID: "sb-1"}
	p := newAgentRunProjector(t.Context(), run, nil, "", nil)
	frame := execution.AgentFrame{Type: "result", Provider: "codex", FinalText: "report ready", FinalTextSource: domain.AgentFinalTextSourceProviderMessage, Result: json.RawMessage(`{"report":42}`)}
	effect, err := p.ProjectFrame(frame)
	if err != nil {
		t.Fatal(err)
	}
	transition := p.CompleteCell(domain.NotebookCell{ID: run.RunID, Agent: frame.Provider, Success: true}, domain.SandboxEvent{Message: frame.FinalText}, nil)
	for _, raw := range []string{transition.ResultJSON, recoveredAgentResultJSON(run, *effect.Terminal, true)} {
		var got struct {
			FinalText string
			CellID    string
			Result    struct{ Report int }
		}
		if err := json.Unmarshal([]byte(raw), &got); err != nil || got.FinalText != frame.FinalText || got.Result.Report != 42 || got.CellID != run.RunID {
			t.Fatalf("reply not preserved: %s (%v)", raw, err)
		}
	}
}

type entrypointAttachRuntime struct {
	*fakeRunAttachRuntime
}

func (r entrypointAttachRuntime) ExecStream(ctx context.Context, s *domain.Sandbox, state domain.VMState, spec domain.ExecSpec, writer domain.ExecStreamWriter) (domain.ExecResult, error) {
	if len(spec.Args) > 0 && spec.Args[0] == "capabilities" {
		writer(domain.ExecChunk{Stream: domain.StdioStdout, Text: `{"entrypoint":true}`})
		return domain.ExecResult{Success: true}, nil
	}
	return r.fakeRunAttachRuntime.ExecStream(ctx, s, state, spec, writer)
}

func TestIntegrationEntrypointAttachWithAttachment(t *testing.T) {
	ctrl, db, rt := newTestRunAttachController(t, nil)
	db.revision.SpecJSON = `{"agents":[{"name":"worker","provider":"claude","entrypoint":{"command":["node","router.mjs"]}}]}`
	ctrl.runtime = func(*domain.Sandbox) (Runtime, error) { return entrypointAttachRuntime{rt}, nil }
	interaction := newScriptedRunAttachInteraction()
	rt.interactionOverride = interaction
	interaction.frames <- driverpkg.RuntimeOutputFrame{Type: driverpkg.RuntimeOutputStarted}
	interaction.frames <- driverpkg.RuntimeOutputFrame{Type: driverpkg.RuntimeOutputStdout, Data: []byte(`{"v":1,"seq":0,"type":"started","mode":"entrypoint"}
{"v":1,"seq":1,"type":"agent_turn_completed","finalText":"done","finalTextSource":"provider_message","result":{"ok":true}}
{"v":1,"seq":2,"type":"result","finalText":"done","finalTextSource":"provider_message","result":{"ok":true}}
`)}
	interaction.frames <- driverpkg.RuntimeOutputFrame{Type: driverpkg.RuntimeOutputResult, Result: &driverpkg.RuntimeResult{Success: true}}
	start := RunAttachInput{Kind: RunAttachInputStart, Mode: RunAttachModePrompt, Request: RunAgentRequest{ProjectID: "project-1", AgentName: "worker", Prompt: "review", Input: []agentinput.Part{agentinput.FilePart(agentinput.File{Source: agentinput.SourceInline, Name: "a.csv", Data: []byte("id")})}}}
	var completed []string
	err := ctrl.RunProjectCommandAttach(t.Context(), func() (RunAttachInput, error) {
		if start.Kind == "" {
			return RunAttachInput{}, io.EOF
		}
		first := start
		start = RunAttachInput{}
		return first, nil
	}, func(out RunAttachOutput) error {
		if out.Kind == RunAttachOutputAgentTurnCompleted {
			completed = append(completed, out.ResultJSON)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(completed) != 1 || !strings.Contains(completed[0], `"result":{"ok":true}`) {
		t.Fatalf("completed: %v", completed)
	}
	var launch struct {
		Mode    string
		Context execution.AgentEntrypointContext
	}
	if err := json.Unmarshal(receiveRuntimeInputFrame(t, interaction.sent).Data, &launch); err != nil || launch.Mode != "entrypoint" || launch.Context.EffectiveConfig == nil || launch.Context.EffectiveConfig.Provider != "claude" {
		t.Fatalf("start: %+v, %v", launch, err)
	}
	var input struct {
		Message string
		Files   []execution.ResolvedFile
	}
	if err := json.Unmarshal(receiveRuntimeInputFrame(t, interaction.sent).Data, &input); err != nil || input.Message != "review" || len(input.Files) != 1 || input.Files[0].Name != "a.csv" {
		t.Fatalf("input: %+v, %v", input, err)
	}
}

func TestEntrypointResumeTurnWithFile(t *testing.T) {
	ctrl, _, _ := newTestRunAttachController(t, nil)
	sb := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sb", WorkspacePath: t.TempDir(), Tags: []domain.SandboxTag{{Name: SandboxTagEntrypointDigest, Value: "digest"}}}}
	run := domain.ProjectRunRecord{RunID: "run-1", ProjectID: "project-1"}
	interaction := newScriptedRunAttachInteraction()
	receive := make(chan RunAttachInput, 1)
	receive <- RunAttachInput{Kind: RunAttachInputHumanMessage, Text: "read", Parts: []agentinput.Part{agentinput.FilePart(agentinput.File{Name: "report.txt", Source: agentinput.SourceInline, Data: []byte("a")})}}
	close(receive)
	projector := newPromptAttachProjector(run, sb, filepath.Join(t.TempDir(), "log"), nil)
	projector.projection.humanIndex = 1
	projector.projection.turnEnded = true
	done := make(chan error, 1)
	go func() {
		_, err := ctrl.resumePromptInteraction(t.Context(), commandResume{Run: run, Sandbox: sb, Interaction: interaction, PromptProjector: projector}, func() (RunAttachInput, error) {
			req, ok := <-receive
			if !ok {
				return RunAttachInput{}, io.EOF
			}
			return req, nil
		}, func(RunAttachOutput) error { return nil })
		done <- err
	}()
	defer close(interaction.frames)
	frame := receiveRuntimeInputFrame(t, interaction.sent)
	var input struct {
		Type    string
		Message string
		Files   []execution.ResolvedFile
	}
	if err := json.Unmarshal(frame.Data, &input); err != nil || input.Type != "human_message" || input.Message != "read" || len(input.Files) != 1 || !strings.HasSuffix(input.Files[0].GuestPath, "/turn-2/report.txt") {
		t.Fatalf("resumed input: %s (%v)", frame.Data, err)
	}
	interaction.frames <- driverpkg.RuntimeOutputFrame{Type: driverpkg.RuntimeOutputStdout, Data: []byte(`{"v":1,"seq":0,"type":"result","finalText":"ok"}` + "\n")}
	interaction.frames <- driverpkg.RuntimeOutputFrame{Type: driverpkg.RuntimeOutputResult, Result: &driverpkg.RuntimeResult{Success: true}}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if projector.projection.humanIndex != 2 {
		t.Fatal("turn did not reopen the projector")
	}
}
