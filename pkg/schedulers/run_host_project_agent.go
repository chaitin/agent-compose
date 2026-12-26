package schedulers

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"

	"github.com/google/uuid"
)

type HostProjectAgentRequest struct {
	SchedulerRunID     string
	CorrelationID      string
	ProjectID          string
	AgentName          string
	Prompt             string
	ProjectSchedulerID string
	TriggerID          string
	OutputSchemaJSON   string
	ClientRequestID    string
	// SandboxID is the sandbox the scheduler prepared under its sandbox
	// policy; see ProjectAgent.
	SandboxID string
	// Provider and Timeout carry the script's agent and timeout options.
	Provider string
	Timeout  time.Duration
	// OnCreated is called synchronously after the Agent Run is persisted and
	// before execution or sandbox preparation. It records the log reference
	// even when execution later fails before the provider starts.
	OnCreated func(context.Context, domain.ProjectRunRecord)
}

type HostProjectAgentRunner interface {
	RunProjectAgent(ctx context.Context, request HostProjectAgentRequest) (domain.ProjectRunRecord, error, error)
}

// ProjectAgent runs one agent turn as an Agent Run of the scheduler's project
// agent, so every scheduler.agent call has a run record and a run log. The
// script's agent and timeout options become the run's provider and timeout.
// The sandbox comes from the scheduler under the same policy as commands, so
// a sticky agent call shares the sticky sandbox of the script's steps.
func (h *RuntimeHost) ProjectAgent(ctx context.Context, prompt string, request domain.SchedulerAgentRequest) (result domain.SchedulerAgentResult, err error) {
	var createdRunID string
	completed := false
	defer func() {
		if err != nil && !completed {
			result.ProjectRunID = firstHostNonEmpty(result.ProjectRunID, createdRunID)
			h.recordAgentExecutionEvent(ctx, "scheduler.agent.failed", "error", err.Error(), result)
		}
	}()
	if strings.TrimSpace(h.scheduler.Summary.ProjectID) == "" || strings.TrimSpace(h.scheduler.Summary.AgentName) == "" {
		return domain.SchedulerAgentResult{}, fmt.Errorf("scheduler.agent needs a scheduler of a project agent")
	}
	// The scheduler's sandbox policy picks the sandbox, as for commands: sticky
	// reuses (or resumes) the bound sandbox, while the new policy and sandbox
	// options create one. The run only uses it, so steps and agent calls share
	// one sticky binding, and the scheduler stops the sandbox afterwards.
	ctx = sandboxes.WithExecutionUse(ctx)
	session, eventType, err := h.deps.Sessions.Ensure(ctx, h.scheduler, request, true)
	if err != nil {
		sandboxes.ReleaseExecution(ctx)
		return domain.SchedulerAgentResult{}, err
	}
	defer h.shutdownSessionAndRecordEvent(ctx, session.Summary.ID, "scheduler sandbox after agent run", "scheduler sandbox stopped after agent run")
	defer sandboxes.ReleaseExecution(ctx)
	if eventType != "" {
		_ = h.addLinkedSchedulerEvent(ctx, SchedulerEventInput{
			EventType:       eventType,
			Level:           "info",
			Message:         "scheduler sandbox ready",
			Payload:         map[string]any{"sandboxId": session.Summary.ID},
			LinkedSandboxID: session.Summary.ID,
		})
	}
	schedulerRunID := ""
	if h.execution.Kind == ExecutionKindTrigger {
		schedulerRunID = h.execution.ID
	}
	run, execErr, err := h.deps.ProjectAgentRunner.RunProjectAgent(ctx, HostProjectAgentRequest{
		SchedulerRunID:     schedulerRunID,
		CorrelationID:      h.execution.CorrelationID,
		ProjectID:          h.scheduler.Summary.ProjectID,
		AgentName:          h.scheduler.Summary.AgentName,
		Prompt:             prompt,
		ProjectSchedulerID: h.scheduler.Summary.ProjectSchedulerID,
		TriggerID:          h.execution.TriggerID,
		OutputSchemaJSON:   request.OutputSchema,
		ClientRequestID:    h.nextProjectAgentRunID(),
		SandboxID:          session.Summary.ID,
		Provider:           domain.NormalizeAgentKind(request.Agent),
		Timeout:            request.Timeout,
		OnCreated: func(ctx context.Context, run domain.ProjectRunRecord) {
			createdRunID = run.RunID
			h.recordAgentExecutionEvent(ctx, "scheduler.agent.started", "info", "scheduler agent run created", domain.SchedulerAgentResult{
				ProjectRunID: run.RunID, SandboxID: firstHostNonEmpty(run.SandboxID, session.Summary.ID), Agent: run.AgentName,
			})
		},
	})
	createdRunID = firstHostNonEmpty(run.RunID, createdRunID)
	if err != nil {
		return domain.SchedulerAgentResult{}, err
	}
	var jsonErr error
	result, jsonErr = AgentResultFromProjectRun(run, request.OutputSchema)
	if jsonErr != nil && execErr == nil {
		execErr = jsonErr
	}
	level := "info"
	eventName := "scheduler.agent.completed"
	if execErr != nil || run.Status != domain.ProjectRunStatusSucceeded {
		level = "error"
		eventName = "scheduler.agent.failed"
		result.Text = firstHostNonEmpty(result.Text, run.Error, execErrString(execErr))
	}
	h.recordAgentExecutionEvent(ctx, eventName, level, firstHostNonEmpty(result.Text, fmt.Sprintf("%s completed", result.Agent)), result)
	completed = true
	h.publishAgentCompleted(ctx, result, run)
	if execErr != nil {
		return result, execErr
	}
	return result, nil
}

// Event persistence is best effort, as for the other scheduler host events.
// The Agent Run and its parent association remain the durable source of truth.
func (h *RuntimeHost) recordAgentExecutionEvent(ctx context.Context, eventType, level, message string, result domain.SchedulerAgentResult) {
	if err := h.addLinkedSchedulerEvent(ctx, SchedulerEventInput{
		EventType: eventType, Level: level, Message: message, Payload: result,
		LinkedSandboxID: result.SandboxID, LinkedCellID: result.CellID, LinkedAgentThreadID: result.AgentThreadID,
	}); err != nil {
		slog.WarnContext(ctx, "record scheduler agent event", "event_type", eventType, "scheduler_run_id", h.execution.ID, "project_run_id", result.ProjectRunID, "error", err)
	}
}

func (h *RuntimeHost) nextProjectAgentRunID() string {
	baseID := firstHostNonEmpty(h.execution.ID, uuid.NewString())
	return fmt.Sprintf("%s:agent:%d", baseID, h.projectAgentRunSequence.Add(1))
}
