package app

import (
	"context"
	"errors"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runs"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

type schedulerAgentStarterFake struct {
	start func(context.Context, runs.RunAgentRequest) (runs.StartedProjectRun, error)
}

func (f schedulerAgentStarterFake) StartProjectRun(ctx context.Context, req runs.RunAgentRequest) (runs.StartedProjectRun, error) {
	return f.start(ctx, req)
}

func TestSchedulerProjectAgentRunnerAnnouncesPersistedRunBeforeExecution(t *testing.T) {
	failure := errors.New("completion store failed")
	for _, creationFails := range []bool{false, true} {
		t.Run(map[bool]string{false: "persisted run", true: "rejected creation"}[creationFails], func(t *testing.T) {
			announced := false
			ctx := context.Background()
			child := domain.ProjectRunRecord{RunID: "child", SchedulerRunID: "parent", CorrelationID: "corr-parent", Status: domain.ProjectRunStatusPending}
			runner := schedulerProjectAgentRunner{controller: schedulerAgentStarterFake{start: func(gotCtx context.Context, req runs.RunAgentRequest) (runs.StartedProjectRun, error) {
				if gotCtx != ctx || req.SchedulerRunID != "parent" || req.CorrelationID != "corr-parent" || req.Source != domain.ProjectRunSourceScheduler || req.Provider != "claude" || req.Prompt != "review" {
					t.Fatalf("request = %#v", req)
				}
				if creationFails {
					return runs.StartedProjectRun{}, failure
				}
				return runs.StartedProjectRun{Run: child, Execute: func(execCtx context.Context, sink *runs.StreamSink) (domain.ProjectRunRecord, error, error) {
					if !announced || execCtx != ctx || sink != nil {
						t.Fatal("execution began before the persisted run was announced")
					}
					return child, nil, failure
				}}, nil
			}}}
			run, _, err := runner.RunProjectAgent(ctx, schedulers.HostProjectAgentRequest{
				SchedulerRunID: "parent", CorrelationID: "corr-parent", Provider: "claude", Prompt: "review",
				OnCreated: func(gotCtx context.Context, got domain.ProjectRunRecord) {
					if gotCtx != ctx || got.RunID != child.RunID || got.SchedulerRunID != "parent" {
						t.Fatalf("created run = %#v", got)
					}
					announced = true
				},
			})
			if !errors.Is(err, failure) || announced == creationFails {
				t.Fatalf("run/announced/error = %#v/%v/%v", run, announced, err)
			}
			if !creationFails && run.RunID != "child" {
				t.Fatalf("lost run after execution failure: %#v", run)
			}
		})
	}
}
