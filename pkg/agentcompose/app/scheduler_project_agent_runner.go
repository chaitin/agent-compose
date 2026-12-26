package app

import (
	"context"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runs"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

type schedulerProjectAgentRunner struct {
	controller interface {
		StartProjectRun(context.Context, runs.RunAgentRequest) (runs.StartedProjectRun, error)
	}
}

func (r schedulerProjectAgentRunner) RunProjectAgent(ctx context.Context, request schedulers.HostProjectAgentRequest) (domain.ProjectRunRecord, error, error) {
	// The scheduler prepared the sandbox under its own policy and stops it
	// afterwards; the run only uses it.
	started, err := r.controller.StartProjectRun(ctx, runs.RunAgentRequest{
		ProjectID:        request.ProjectID,
		AgentName:        request.AgentName,
		Prompt:           request.Prompt,
		Source:           domain.ProjectRunSourceScheduler,
		SchedulerID:      request.ProjectSchedulerID,
		SchedulerRunID:   request.SchedulerRunID,
		TriggerID:        request.TriggerID,
		CorrelationID:    request.CorrelationID,
		OutputSchemaJSON: request.OutputSchemaJSON,
		ClientRequestID:  request.ClientRequestID,
		SandboxID:        request.SandboxID,
		CleanupPolicy:    agentcomposev2.RunSandboxCleanupPolicy_RUN_SANDBOX_CLEANUP_POLICY_KEEP_RUNNING,
		Provider:         request.Provider,
		Timeout:          request.Timeout,
	})
	if err != nil {
		return domain.ProjectRunRecord{}, nil, err
	}
	if request.OnCreated != nil {
		request.OnCreated(ctx, started.Run)
	}
	return started.Execute(ctx, nil)
}
