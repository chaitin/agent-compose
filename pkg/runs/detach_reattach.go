package runs

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/chaitin/agent-compose/pkg/execution"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
)

// ReattachDetachedRun resumes following a detached run left running by a
// daemon shutdown or restart. It re-attaches to the guest journal, appends any
// output that arrived while the daemon was gone, and completes the run when the
// task exits. A run whose sandbox is no longer running is marked failed.
//
// ctx is the run context, owned by the caller (RunSupervisor): it must not be
// cancelled by daemon shutdown, only by a user stop, and it must carry the
// shutdown signal via WithDaemonShutdown so the follower disconnects instead
// of stopping the task. The persisted deadline is re-applied here.
func (c *Controller) ReattachDetachedRun(ctx context.Context, run domain.ProjectRunRecord) (_ domain.ProjectRunRecord, retErr error) {
	if !run.Detach || run.ExecutionID == "" {
		return run, nil
	}
	ctx = sandboxes.WithExecutionUse(ctx)
	defer sandboxes.ReleaseExecution(ctx)
	transitionCtx := context.WithoutCancel(ctx)
	unlock := c.lifecycleLocks.Lock(run.SandboxID)
	sandbox, err := c.store.GetSandbox(transitionCtx, run.SandboxID)
	if err == nil && sandbox.Summary.VMStatus == domain.VMStatusRunning {
		c.lifecycleLocks.TrackExecution(ctx, run.SandboxID)
	}
	unlock()
	if err != nil {
		return run, err
	}
	release := c.reattachedCapabilityCleanup(transitionCtx, run, sandbox)
	defer func() {
		if retErr != nil {
			release()
		}
	}()
	if finished, handled, err := c.completeCommittedAgentRun(transitionCtx, ctx, run, sandbox, release); handled {
		return finished, err
	}
	if sandbox.Summary.VMStatus != domain.VMStatusRunning {
		release()
		c.deleteRetainedFacadeTokens(transitionCtx, run)
		transition := TransitionRequest{
			RunID:        run.RunID,
			SandboxID:    run.SandboxID,
			ExitCode:     1,
			Output:       run.Output,
			ArtifactsDir: run.ArtifactsDir,
			LogsPath:     run.LogsPath,
			Error:        "detached execution sandbox is no longer running",
		}
		return c.completeProjectRunError(transitionCtx, ctx, transition, errors.New(transition.Error))
	}
	vmState, err := c.store.GetVMState(sandbox.Summary.ID)
	if err != nil {
		return run, err
	}
	runtime, err := c.runtime(sandbox)
	if err != nil {
		return run, err
	}

	runCtx := ctx
	if !run.Deadline.IsZero() {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithDeadline(runCtx, run.Deadline)
		defer cancel()
	}
	switch run.DetachKind {
	case domain.DetachKindAgent:
		return c.reattachDetachedAgentRun(transitionCtx, runCtx, run, sandbox, release)
	case domain.DetachKindInteractivePrompt, domain.DetachKindInteractiveCommand:
		return c.reattachInteractiveRun(transitionCtx, runCtx, run, sandbox, release)
	}

	artifactsDir := projectRunCommandArtifactsDir(run, sandbox)
	logsPath := run.LogsPath
	if logsPath == "" {
		// Match the runtime's transcript path so re-attach appends to the same
		// file the original run was writing, keeping pre-restart output intact.
		logsPath = projectRunCommandTranscriptPath(run, sandbox)
	}
	health := runLogHealthFor(transitionCtx, run, c.configDB)
	writer := func(chunk domain.ExecChunk) {
		filtered, visible := execution.FilterCommandStreamChunk(chunk)
		if !visible {
			return
		}
		health.appendOutput(c.runLogs, run, logsPath, filtered)
	}

	env := execution.BuildSandboxExecEnv(runCtx, c.config, sandbox, c.config.GuestHomePath)
	env["AGENT_COMPOSE_RUN_ID"] = run.RunID
	env["AGENT_COMPOSE_PROJECT_ID"] = run.ProjectID

	result := followDetachedCommand(runCtx, DetachedTask{
		Config:      c.config,
		Runtime:     runtime,
		Sandbox:     sandbox,
		VMState:     vmState,
		ExecutionID: run.ExecutionID,
		Env:         env,
		Cursor:      readDetachCursor(artifactsDir),
		Writer:      writer,
		PersistCursor: func(offset uint64) error {
			return writeDetachCursor(artifactsDir, offset)
		},
	})
	if errors.Is(result.Err, ErrRunDisconnected) {
		// Shut down again while following; leave the run running for the next
		// reconciliation.
		return run, nil
	}
	release()
	execErr := result.Err
	if pullErr := execution.SyncGuestDirToHost(transitionCtx, filepath.Join(c.config.GuestStateRoot, "runs", run.RunID), artifactsDir, guestDirReaderFor(runtime, sandbox, vmState)); pullErr != nil {
		execErr = errors.Join(execErr, fmt.Errorf("pull command artifacts: %w", pullErr))
	}

	transition, execErr := finishProjectRunCommand(projectRunCommandOutcome{
		Run:                run,
		Sandbox:            sandbox,
		CommandText:        readProjectRunCommandText(artifactsDir),
		ArtifactsDir:       artifactsDir,
		LogsPath:           logsPath,
		Result:             result.Result,
		ExecErr:            execErr,
		ResultFileFallback: true,
	})
	transition.LogIncomplete = transition.LogIncomplete || health.incomplete
	if execErr != nil || transition.ExitCode != 0 {
		return c.completeProjectRunError(transitionCtx, runCtx, transition, execErr)
	}
	transition.Status = domain.ProjectRunStatusSucceeded
	return c.completeProjectRun(transitionCtx, transition)
}

// agentResumer is the optional AgentExecutor capability to finish a detached
// agent run started by an earlier daemon.
type agentResumer interface {
	ResumeAgentRequest(context.Context, *domain.Sandbox, execution.ResumeAgentRequest) (domain.NotebookCell, domain.SandboxEvent, domain.SandboxEvent, error)
}

// reattachDetachedAgentRun resumes a detached agent run: the executor
// re-attaches to the journal, appends the missed output to the run's cell
// log, and finishes the cell; the run is then finished from the cell as a
// fresh run would be.
func (c *Controller) reattachDetachedAgentRun(transitionCtx, runCtx context.Context, run domain.ProjectRunRecord, sandbox *domain.Sandbox, release func()) (domain.ProjectRunRecord, error) {
	fail := func(reason string) (domain.ProjectRunRecord, error) {
		release()
		c.deleteRetainedFacadeTokens(transitionCtx, run)
		transition := TransitionRequest{RunID: run.RunID, SandboxID: run.SandboxID, ExitCode: 1, Output: run.Output, LogsPath: run.LogsPath, Error: reason}
		return c.completeProjectRunError(transitionCtx, runCtx, transition, errors.New(reason))
	}
	resumer, ok := c.executor.(agentResumer)
	if !ok {
		return fail("detached agent run cannot be resumed: executor does not support resume")
	}
	// Compatibility cell notifications identify a run-log Agent Run by run ID.
	cellID := run.RunID
	if !usesRunLog(run) {
		// Older runs persisted the cell identity only in their transcript path.
		cellID = agentCellIDFromLogsPath(run.LogsPath)
	}
	if cellID == "" {
		return fail("detached agent run cannot be resumed: run has no agent cell")
	}
	projector := newAgentRunProjector(transitionCtx, run, sandbox, run.LogsPath, c.runLogs)
	projector.bindStore(c.configDB)
	journalResume, err := projector.RestoreJournal()
	if err != nil {
		return fail(fmt.Sprintf("restore detached agent journal: %v", err))
	}
	agent := ""
	if usesRunLog(run) {
		config, err := c.projectRunAgentConfig(transitionCtx, run)
		if err != nil {
			return fail(fmt.Sprintf("resolve detached agent config: %v", err))
		}
		agent = config.Provider
	}
	cell, _, assistantEvent, execErr := resumer.ResumeAgentRequest(runCtx, sandbox, execution.ResumeAgentRequest{
		History: agentHistoryMode(run), Agent: agent, Message: run.Prompt,
		JournalResume: journalResume,
		RunID:         run.RunID,
		CellID:        cellID,
		ExecutionID:   run.ExecutionID,
		Stream: projectRunAgentExecutionStream(transitionCtx, agentExecutionStreamRequest{
			Projector: projector,
			Run:       run,
			Sandbox:   sandbox,
			Hub:       c.runLogs,
		}),
	})
	if errors.Is(execErr, ErrRunDisconnected) {
		// Shut down again while following; leave the run running.
		return run, nil
	}
	release()
	if execErr != nil && !errors.Is(execErr, domain.ErrExecTerminationUnconfirmed) {
		// The re-attach failed before ResumeAgentRun could retire the tokens,
		// and the run is finalized as failed below. An unconfirmed termination
		// may still leave the task running, so its tokens stay.
		c.deleteRetainedFacadeTokens(transitionCtx, run)
	}
	return c.finishProjectRunAgent(transitionCtx, runCtx, agentRunOutcome{
		Run: run, Sandbox: sandbox, Cell: cell, Assistant: assistantEvent, ExecErr: execErr, Projector: projector,
	})
}

// deleteRetainedFacadeTokens retires the per-run facade tokens a detached agent
// or prompt run kept across a daemon restart when the re-attach is abandoned
// and the run is finalized as failed instead. Command runs issue no per-run
// tokens, so this is a no-op for them.
func (c *Controller) deleteRetainedFacadeTokens(ctx context.Context, run domain.ProjectRunRecord) {
	switch run.DetachKind {
	case domain.DetachKindAgent, domain.DetachKindInteractivePrompt:
		c.deleteRunFacadeTokens(context.WithoutCancel(ctx), run.RunID)
	}
}

// agentCellIDFromLogsPath recovers the agent cell id from the run's log path,
// which an agent run points at its cell's output file
// (<sandbox>/state/cells/<cell-id>/output.txt) when the cell starts.
func agentCellIDFromLogsPath(logsPath string) string {
	logsPath = strings.TrimSpace(logsPath)
	if logsPath == "" || filepath.Base(logsPath) != "output.txt" {
		return ""
	}
	cellDir := filepath.Dir(logsPath)
	if filepath.Base(filepath.Dir(cellDir)) != "cells" {
		return ""
	}
	return filepath.Base(cellDir)
}
