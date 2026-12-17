package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/chaitin/agent-compose/pkg/agentinput"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/execution"
	"github.com/chaitin/agent-compose/pkg/llms"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// preparedPromptInteraction is the resolved agent/runtime state
// preparePromptInteractionRuntime hands back to runPromptInteraction once
// dependencies are validated and the run's prompt/schema artifacts are
// written, ready to open the interactive runtime session.
type preparedPromptInteraction struct {
	Run                domain.ProjectRunRecord
	LogsPath           string
	AgentConfig        execution.AgentConfig
	Entrypoint         *execution.AgentEntrypointRun
	SchemaPath         string
	SkillNames         []string
	Env                map[string]string
	ManagedEnv         map[string]string
	VMState            domain.VMState
	InteractionRuntime InteractionRuntime
	// GuestFileWriter is non-nil for drivers without a shared filesystem
	// (K8s) and is reused for every turn's input files.
	GuestFileWriter execution.GuestFileWriterFunc
}

// promptAttachProviders lists the providers whose guest runner can drive the
// interactive `agent-compose-runtime stream` loop. Membership requires the
// runner to resume its provider session between turns, because each turn spawns
// a fresh runPrompt: a provider whose runner persists no resume thread id is
// absent, since it would silently lose the previous turn's context.
var promptAttachProviders = map[string]bool{
	"codex":    true,
	"claude":   true,
	"opencode": true,
	"pi":       true,
	"dsh":      true,
}

func (c *Controller) preparePromptInteractionRuntime(ctx context.Context, runCtx interactionRunContext) (preparedPromptInteraction, error) {
	run := runCtx.Run
	sandbox := runCtx.Sandbox
	req := runCtx.Request
	artifactsDir := projectRunCommandArtifactsDir(run, sandbox)
	logsPath := filepath.Join(artifactsDir, "transcript.txt")
	if c.store == nil || c.runtime == nil {
		return preparedPromptInteraction{}, fmt.Errorf("prompt runtime dependencies are required")
	}
	appconfig.ApplyDefaultGuestPaths(c.config)
	vmState, err := c.store.GetVMState(sandbox.Summary.ID)
	if err != nil {
		return preparedPromptInteraction{}, err
	}
	runtime, err := c.runtime(sandbox)
	if err != nil {
		return preparedPromptInteraction{}, err
	}
	interactionRuntime, ok := runtime.(InteractionRuntime)
	if !ok {
		return preparedPromptInteraction{}, fmt.Errorf("%w: prompt attach is unsupported by this runtime driver", domain.ErrUnsupported)
	}
	if err := os.MkdirAll(artifactsDir, 0o755); err != nil {
		return preparedPromptInteraction{}, err
	}
	run, err = markProjectRunInteractionArtifacts(ctx, runCtx, logsPath, artifactsDir)
	if err != nil {
		return preparedPromptInteraction{}, err
	}
	launch, err := c.prepareAgentLaunch(ctx, run, sandbox, runCtx.Definition, req.OutputSchemaJSON)
	if err != nil {
		return preparedPromptInteraction{}, err
	}
	agentConfig, entrypoint := launch.config, launch.entrypoint
	if entrypoint == nil && !promptAttachProviders[agentConfig.Provider] {
		return preparedPromptInteraction{}, fmt.Errorf("%w: prompt attach currently supports codex, claude, opencode, pi, and dsh providers only", domain.ErrUnsupported)
	}
	systemPrompt := strings.TrimSpace(runCtx.Definition.SystemPrompt)
	guestFileWriter := guestFileWriterFor(runtime, sandbox, vmState)
	if err := execution.WriteAgentSystemPromptFile(ctx, c.config, sandbox, systemPrompt, guestFileWriter); err != nil {
		return preparedPromptInteraction{}, err
	}
	var schemaPath string
	if entrypoint == nil {
		schemaPath, err = execution.WriteAgentOutputSchemaFile(ctx, execution.AgentOutputSchemaFileRequest{
			Config: c.config, Sandbox: sandbox, Agent: agentConfig.Provider, SchemaJSON: req.OutputSchemaJSON, WriteGuestFile: guestFileWriter,
		})
		if err != nil {
			return preparedPromptInteraction{}, err
		}
	}
	env := execution.BuildSandboxExecEnv(ctx, c.config, sandbox, c.config.GuestHomePath)
	env["AGENT_COMPOSE_RUN_ID"] = run.RunID
	env["AGENT_COMPOSE_PROJECT_ID"] = run.ProjectID
	managedEnv, err := c.ensurePromptAttachLLMFacadeEnv(ctx, sandbox, agentConfig, run.RunID)
	if err != nil {
		return preparedPromptInteraction{}, err
	}
	if len(managedEnv) > 0 {
		env = llms.MergeManagedExecEnv(env, managedEnv)
		agentConfig.Model = promptAttachRuntimeModel(agentConfig, managedEnv)
	}
	var skillNames []string
	if entrypoint != nil || providerNeedsNamedSkills(agentConfig.Provider) {
		skillNames, err = execution.PublishedAgentSkillNames(sandbox)
		if err != nil {
			// The session still starts, with whichever names could be
			// trusted; this warning is what makes the missing skills visible.
			slog.Warn("some published agent skills are unavailable to the interactive session", "run_id", run.RunID, "sandbox_id", sandbox.Summary.ID, "provider", agentConfig.Provider, "named_skills", skillNames, "error", err)
		}
	}
	if entrypoint != nil {
		entrypoint.Context.EffectiveConfig.Model = agentConfig.Model
		entrypoint.Context.EffectiveConfig.Skills = skillNames
	}
	return preparedPromptInteraction{
		Run:                run,
		LogsPath:           logsPath,
		AgentConfig:        agentConfig,
		Entrypoint:         entrypoint,
		SchemaPath:         schemaPath,
		SkillNames:         skillNames,
		Env:                env,
		ManagedEnv:         managedEnv,
		VMState:            vmState,
		GuestFileWriter:    guestFileWriter,
		InteractionRuntime: interactionRuntime,
	}, nil
}

func (c *Controller) runPromptInteraction(ctx context.Context, runCtx interactionRunContext, _ RunAttachInput, receive RunAttachReceiver, send RunAttachSender) (transitionResult TransitionRequest, returnErr error) {
	run := runCtx.Run
	sandbox := runCtx.Sandbox
	prepared, err := c.preparePromptInteractionRuntime(ctx, runCtx)
	if err != nil {
		logsPath := filepath.Join(projectRunCommandArtifactsDir(run, sandbox), "transcript.txt")
		return TransitionRequest{RunID: run.RunID, SandboxID: sandbox.Summary.ID, LogsPath: logsPath, ExitCode: 1, Error: fmt.Sprintf("agent execution failed: %v", err)}, err
	}
	if token := prepared.ManagedEnv["AGENT_COMPOSE_SANDBOX_TOKEN"]; token != "" {
		defer func() {
			// A disconnected detached session keeps running with its token; the
			// daemon that finishes it retires it.
			if !errors.Is(returnErr, domain.ErrExecTerminationUnconfirmed) && !errors.Is(returnErr, driverpkg.ErrExecTerminationUnconfirmed) && !errors.Is(returnErr, ErrRunDisconnected) {
				c.deletePromptAttachLLMFacadeToken(context.WithoutCancel(ctx), token)
			}
		}()
	}
	return c.runPromptInteractionSession(ctx, runCtx, prepared, receive, send)
}

func (c *Controller) runPromptInteractionSession(ctx context.Context, runCtx interactionRunContext, prepared preparedPromptInteraction, receive RunAttachReceiver, send RunAttachSender) (TransitionRequest, error) {
	run := prepared.Run
	sandbox := runCtx.Sandbox
	logsPath := prepared.LogsPath
	transition := TransitionRequest{RunID: run.RunID, SandboxID: sandbox.Summary.ID, LogsPath: logsPath}
	command := strings.Join([]string{
		"set -e",
		"cd " + execution.ShellQuote(c.config.GuestWorkspacePath),
		"mkdir -p " + execution.ShellQuote(c.config.GuestHomePath),
		"agent-compose-runtime stream",
	}, " && ")
	spec := driverpkg.RuntimeStartSpec{
		OperationID: run.RunID,
		Kind:        driverpkg.RuntimeOperationCommand,
		Origin:      "run_prompt_attach",
		Command: &driverpkg.RuntimeCommandSpec{
			Command: "sh",
			Args:    []string{"-lc", command},
			Env:     prepared.Env,
			Cwd:     c.config.GuestWorkspacePath,
		},
		Cwd:         c.config.GuestWorkspacePath,
		Env:         prepared.Env,
		AttachStdin: true,
		TTY:         false,
	}
	var interaction driverpkg.RuntimeInteraction
	var err error
	if runCtx.Detach != nil {
		runtime, runtimeErr := c.runtime(sandbox)
		if runtimeErr != nil {
			return transition, runtimeErr
		}
		interaction, err = c.startInteractiveDetached(runCtx, interactiveDetachStart{
			Runtime: runtime, Interaction: prepared.InteractionRuntime, VMState: prepared.VMState,
			ArtifactsDir: projectRunCommandArtifactsDir(run, sandbox), TaskArgs: []string{"stream"}, Env: prepared.Env, Origin: "run_prompt_attach",
		})
	} else {
		interaction, err = prepared.InteractionRuntime.OpenInteraction(ctx, sandbox, prepared.VMState, spec)
	}
	if err != nil {
		if errors.Is(err, ErrRunDisconnected) {
			return transition, err
		}
		transition.ExitCode = 1
		transition.Error = fmt.Sprintf("agent execution failed: %v", err)
		return transition, err
	}
	session, err := c.interactiveSessions.Get(run.RunID)
	if err != nil {
		return transition, err
	}
	interaction, err = c.interactiveSessions.BindRuntime(run.RunID, interaction)
	if err != nil {
		return transition, err
	}
	defer func() { _ = interaction.CloseSend() }()
	projector := newPersistentPromptAttachProjector(context.WithoutCancel(ctx), persistentPromptAttachProjectorDeps{Run: run, Sandbox: sandbox, LogsPath: logsPath, Hub: c.runLogs, EventStore: c.configDB})
	input := &promptWrapperInput{interaction: interaction}
	if err := input.Start(promptStartFrame{
		Agent:      prepared.AgentConfig,
		Config:     c.config,
		SchemaPath: prepared.SchemaPath,
		SkillNames: prepared.SkillNames,
		Entrypoint: prepared.Entrypoint,
	}); err != nil {
		transition.ExitCode = 1
		transition.Error = fmt.Sprintf("agent execution failed: %v", err)
		return transition, err
	}
	inputCtx, cancelInput := context.WithCancel(ctx)
	defer cancelInput()
	turnReady := make(chan struct{}, 1)
	materialize := c.promptMaterializer(inputCtx, run, sandbox, prepared.GuestFileWriter, 0)
	initialMessage, initialFiles, err := attachInitialMessage(runCtx.Request.Prompt, runCtx.Request.Input, materialize)
	if err != nil {
		transition.ExitCode = 1
		transition.Error = fmt.Sprintf("agent execution failed: %v", err)
		return transition, err
	}
	if prompt := strings.TrimSpace(initialMessage); prompt != "" {
		session.beginInitialPromptTurn()
		if err := input.HumanMessageWithFiles(prompt, initialFiles); err != nil {
			transition.ExitCode = 1
			transition.Error = fmt.Sprintf("agent execution failed: %v", err)
			return transition, err
		}
	} else {
		session.enablePromptTurns()
		releasePromptTurn(turnReady)
	}
	go pumpRunPromptAttachInput(inputCtx, receive, promptInputPump{Input: input, TurnReady: turnReady, Interrupt: session.interrupt, Materialize: materialize, OnHumanMessage: projector.AppendHumanMessageFrame})
	return receivePromptInteractionFrames(run, sandbox, transition, promptInteractionReceiveState{Interaction: interaction, Projector: projector, TurnReady: turnReady, Session: session}, send)
}

// promptInteractionReceiveState bundles the open interaction, log
// projector, and turn-ready gate receivePromptInteractionFrames needs as it
// pumps frames from the runtime until the interaction ends.
type promptInteractionReceiveState struct {
	Interaction driverpkg.RuntimeInteraction
	Projector   *promptAttachProjector
	TurnReady   chan struct{}
	Session     *InteractiveSession
}

func receivePromptInteractionFrames(run domain.ProjectRunRecord, sandbox *domain.Sandbox, transition TransitionRequest, state promptInteractionReceiveState, send RunAttachSender) (TransitionRequest, error) {
	interaction, projector, turnReady, session := state.Interaction, state.Projector, state.TurnReady, state.Session
	for {
		frame, err := interaction.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				result, waitErr := interaction.Wait()
				waitErr = errors.Join(waitErr, projector.projection.FlushRuntimeOutput())
				return projector.projection.CompleteExecution(domain.ExecResult{ExitCode: result.ExitCode, Success: result.Success}, errors.Join(waitErr, errorFromRuntimeResult(result)))
			}
			transition.ExitCode = 1
			transition.Error = fmt.Sprintf("agent execution failed: %v", err)
			_ = send(runAttachErrorResponse("runtime_recv_error", err.Error(), true))
			return transition, err
		}
		switch frame.Type {
		case driverpkg.RuntimeOutputStarted:
			if err := send(runAttachStartedResponse(run, sandbox, warningsFromRun(run), frame.StartedAt)); err != nil {
				transition.ExitCode = 1
				transition.Error = fmt.Sprintf("agent execution failed: %v", err)
				return transition, err
			}
		case driverpkg.RuntimeOutputStdout:
			responses, _, err := projector.ProjectChunk(domain.ExecChunk{Text: string(frame.Data), Journal: frame.Journal})
			if err != nil {
				_ = send(runAttachErrorResponse("runtime_stream_decode_error", err.Error(), true))
				transition.ExitCode = 1
				transition.Error = fmt.Sprintf("agent execution failed: %v", err)
				return transition, err
			}
			for _, resp := range responses {
				if resp.Kind == RunAttachOutputAgentTurnCompleted && session != nil {
					session.completePromptTurn()
				}
				if err := send(resp); err != nil {
					transition.ExitCode = 1
					transition.Error = fmt.Sprintf("agent execution failed: %v", err)
					return transition, err
				}
				if resp.Kind == RunAttachOutputAgentTurnCompleted {
					releasePromptTurn(turnReady)
				}
			}
		case driverpkg.RuntimeOutputStderr:
			if err := func() error {
				_, _, err := projector.ProjectChunk(domain.ExecChunk{Text: string(frame.Data), Stream: domain.StdioStderr, Journal: frame.Journal})
				return err
			}(); err != nil {
				transition.ExitCode = 1
				transition.Error = fmt.Sprintf("agent execution failed: %v", err)
				return transition, err
			}
			if err := send(runAttachOutputResponse(frame.Data, domain.StdioStderr, false)); err != nil {
				transition.ExitCode = 1
				transition.Error = fmt.Sprintf("agent execution failed: %v", err)
				return transition, err
			}
		case driverpkg.RuntimeOutputResult:
			if err := projector.projection.FlushRuntimeOutput(); err != nil {
				return transition, err
			}
			result := frame.Result
			if result == nil {
				result = &driverpkg.RuntimeResult{OperationID: run.RunID, Success: true}
			}
			return projector.projection.CompleteExecution(domain.ExecResult{ExitCode: result.ExitCode, Success: result.Success}, errorFromRuntimeResult(*result))
		case driverpkg.RuntimeOutputError:
			code := "runtime_error"
			message := "runtime interaction failed"
			if frame.Error != nil {
				code = firstNonEmpty(frame.Error.Code, code)
				message = firstNonEmpty(frame.Error.Message, message)
			}
			_ = send(runAttachErrorResponse(code, message, true))
			return projector.projection.CompleteExecution(domain.ExecResult{ExitCode: 1}, errors.New(message))
		}
	}
}

type promptWrapperInput struct {
	interaction driverpkg.RuntimeInteraction
	seq         int
}

// promptStartFrame bundles what the guest runner needs to open an interactive
// session: the agent, the guest paths, and the per-run schema and skills.
type promptStartFrame struct {
	Agent      execution.AgentConfig
	Config     *appconfig.Config
	SchemaPath string
	Entrypoint *execution.AgentEntrypointRun
	// SkillNames are the skills sandbox preparation published for this agent.
	// They reach the runner only for providers that need them; see
	// providerNeedsNamedSkills.
	SkillNames []string
}

// providerNeedsNamedSkills reports whether a provider's runner loads only the
// skills named for the session. pi and dsh do, so an attached session without
// names sees none. codex, claude and opencode discover the skills directory on
// their own; naming skills for them changes what they load and, for codex, the
// system context that decides whether a stored thread is resumed.
//
// This follows what the harness versions pinned in
// guest-images/Dockerfile.agent-compose-guest were observed to do
// (CODEX_VERSION 0.174.0, CLAUDE_CODE_VERSION 2.1.337, OPENCODE_VERSION 1.19.6).
// Nothing asserts it automatically: recheck when one of those is bumped.
func providerNeedsNamedSkills(provider string) bool {
	switch domain.NormalizeAgentKind(provider) {
	case "pi", "dsh":
		return true
	default:
		return false
	}
}

func (w *promptWrapperInput) Start(start promptStartFrame) error {
	agent, config, schemaPath := start.Agent, start.Config, start.SchemaPath
	if start.Entrypoint != nil {
		frame := map[string]any{
			"v":         1,
			"seq":       w.nextSeq(),
			"type":      "start",
			"mode":      "entrypoint",
			"command":   start.Entrypoint.Command,
			"context":   start.Entrypoint.Context,
			"stateRoot": config.GuestStateRoot,
			"workspace": config.GuestWorkspacePath,
			"home":      config.GuestHomePath,
		}
		if strings.TrimSpace(start.Entrypoint.Cwd) != "" {
			frame["cwd"] = strings.TrimSpace(start.Entrypoint.Cwd)
		}
		return w.send(frame)
	}
	frame := map[string]any{
		"v":         1,
		"seq":       w.nextSeq(),
		"type":      "start",
		"provider":  agent.Provider,
		"stateRoot": config.GuestStateRoot,
		"workspace": config.GuestWorkspacePath,
		"home":      config.GuestHomePath,
	}
	if strings.TrimSpace(agent.Model) != "" {
		frame["model"] = strings.TrimSpace(agent.Model)
	}
	if strings.TrimSpace(schemaPath) != "" {
		frame["outputSchemaFile"] = strings.TrimSpace(schemaPath)
	}
	if len(start.SkillNames) > 0 && providerNeedsNamedSkills(agent.Provider) {
		frame["skills"] = start.SkillNames
	}
	return w.send(frame)
}

func (w *promptWrapperInput) HumanMessage(message string) error {
	return w.HumanMessageWithFiles(message, nil)
}

func (w *promptWrapperInput) HumanMessageWithFiles(message string, files []execution.ResolvedFile) error {
	frame := map[string]any{
		"v":       1,
		"seq":     w.nextSeq(),
		"type":    "human_message",
		"message": message,
	}
	if len(files) > 0 {
		frame["files"] = files
	}
	return w.send(frame)
}

func (w *promptWrapperInput) EOF() error {
	return w.send(map[string]any{"v": 1, "seq": w.nextSeq(), "type": "eof"})
}

func (w *promptWrapperInput) Cancel(reason string) error {
	return w.send(map[string]any{"v": 1, "seq": w.nextSeq(), "type": "cancel", "message": reason})
}

func (w *promptWrapperInput) nextSeq() int {
	seq := w.seq
	w.seq++
	return seq
}

func (w *promptWrapperInput) send(frame map[string]any) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return w.interaction.Send(driverpkg.RuntimeInputFrame{Type: driverpkg.RuntimeInputStdin, Data: data})
}

type materializePrompt func(string, []agentinput.Part) (string, []execution.ResolvedFile, error)

// The same sandbox runs the same guest stream after daemon restart. Continue
// staging turn inputs without overwriting files from an earlier turn.
func (c *Controller) promptMaterializer(ctx context.Context, run domain.ProjectRunRecord, sandbox *domain.Sandbox, writeFile execution.GuestFileWriterFunc, turn int) materializePrompt {
	config := *c.config
	entrypoint := execution.SessionTagValue(sandbox.Summary.Tags, SandboxTagEntrypointDigest) != ""
	return func(text string, parts []agentinput.Part) (string, []execution.ResolvedFile, error) {
		normalized, _, err := agentinput.Normalize(text, parts)
		if err != nil {
			return "", nil, err
		}
		// A continuation turn references uploads for the first time here.
		// Resolving the admitted opening turn again only extends expiry.
		if err := c.resolveAgentInputUploads(ctx, run.ProjectID, normalized); err != nil {
			return "", nil, err
		}
		if err := agentinput.Validate(normalized, c.agentInputLimits()); err != nil {
			return "", nil, err
		}
		files, err := execution.WriteAgentInputFiles(ctx, execution.AgentInputFileRequest{
			Config: &config, Sandbox: sandbox, RunID: run.RunID, Turn: turn, Input: normalized,
			Limits:         c.agentInputLimits(),
			WriteGuestFile: writeFile,
		})
		if err != nil {
			return "", nil, err
		}
		turn++
		if entrypoint {
			return agentinput.Text(normalized), files, nil
		}
		return execution.AppendFileReferences(agentinput.Text(normalized), files), nil, nil
	}
}

// attachInitialMessage materializes the opening turn's files. parts normally
// come from the admitted request, where Normalize has already merged a
// non-empty prompt into the first text part, so the opening turn must not
// prepend it again. If the parts carry no text at all, the prompt is still
// prepended as a fallback. A text-only request bypasses materialization.
func attachInitialMessage(prompt string, parts []agentinput.Part, materialize materializePrompt) (string, []execution.ResolvedFile, error) {
	if len(parts) == 0 {
		return prompt, nil, nil
	}
	text := ""
	if strings.TrimSpace(agentinput.Text(parts)) == "" {
		text = prompt
	}
	return materialize(text, parts)
}

// promptInputPump groups the wrapper input stream, the gate that releases a
// turn, and the callback notified of each forwarded human message.
type promptInputPump struct {
	Interrupt <-chan RunAttachInput
	Input     *promptWrapperInput
	TurnReady <-chan struct{}
	// Materialize turns a human message with files into the text (and optional
	// structured entrypoint files) the guest receives. nil means the message
	// has no files.
	Materialize    materializePrompt
	OnHumanMessage func(string, string) error
}

func pumpRunPromptAttachInput(ctx context.Context, receive RunAttachReceiver, pump promptInputPump) {
	defer func() { _ = pump.Input.interaction.CloseSend() }()
	for {
		req, err := receive()
		if err != nil {
			_ = pump.Input.EOF()
			return
		}
		switch req.Kind {
		case RunAttachInputHumanMessage:
			if !forwardPromptHumanMessage(ctx, pump, req.Text, req.Parts, req.ClientFrameID) {
				return
			}
		case RunAttachInputStdin:
			if !forwardPromptHumanMessage(ctx, pump, string(req.Data), nil, req.ClientFrameID) {
				return
			}
		case RunAttachInputStdinEOF:
			_ = pump.Input.EOF()
			return
		case RunAttachInputCancel:
			_ = pump.Input.Cancel(req.Reason)
			return
		default:
			_ = pump.Input.Cancel("invalid run prompt attach frame")
			return
		}
	}
}

func forwardPromptHumanMessage(ctx context.Context, pump promptInputPump, text string, parts []agentinput.Part, clientFrameID string) bool {
	if pump.TurnReady != nil {
		select {
		case <-ctx.Done():
			return false
		case cancel := <-pump.Interrupt:
			_ = pump.Input.Cancel(cancel.Reason)
			return false
		case <-pump.TurnReady:
		}
	}
	var files []execution.ResolvedFile
	if len(parts) > 0 {
		if pump.Materialize == nil {
			_ = pump.Input.Cancel("human message input is unsupported")
			return false
		}
		materialized, resolvedFiles, err := pump.Materialize(text, parts)
		if err != nil {
			_ = pump.Input.Cancel("invalid human message input: " + err.Error())
			return false
		}
		text = materialized
		files = resolvedFiles
	}
	if pump.OnHumanMessage != nil {
		if err := pump.OnHumanMessage(text, clientFrameID); err != nil {
			return false
		}
	}
	return pump.Input.HumanMessageWithFiles(text, files) == nil
}

func releasePromptTurn(turnReady chan<- struct{}) {
	select {
	case turnReady <- struct{}{}:
	default:
	}
}
