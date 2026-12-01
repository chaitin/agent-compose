package schedulers_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

type agentEventRunnerFunc func(context.Context, schedulers.HostProjectAgentRequest) (domain.ProjectRunRecord, error, error)

func (f agentEventRunnerFunc) RunProjectAgent(ctx context.Context, req schedulers.HostProjectAgentRequest) (domain.ProjectRunRecord, error, error) {
	return f(ctx, req)
}

func schedulerSandbox() *hostSessionsFake {
	return &hostSessionsFake{session: &domain.Sandbox{Summary: domain.SandboxSummary{ID: "scheduler-sandbox"}}}
}

// agentEvents leaves out the scheduler's sandbox lifecycle events around each
// call.
func agentEvents(events *hostEventsFake) []domain.SchedulerEvent {
	var items []domain.SchedulerEvent
	for _, item := range events.items {
		if strings.HasPrefix(item.Type, "scheduler.agent.") {
			items = append(items, item)
		}
	}
	return items
}

func lastAgentEvent(t *testing.T, events *hostEventsFake) domain.SchedulerEvent {
	t.Helper()
	items := agentEvents(events)
	if len(items) == 0 {
		t.Fatalf("no scheduler.agent events in %#v", events.items)
	}
	return items[len(items)-1]
}

func TestSchedulerAgentEventsIdentifyEachChildBeforeExecution(t *testing.T) {
	parent := &domain.SchedulerRunSummary{ID: "parent", SchedulerID: "scheduler", TriggerID: "trigger"}
	events := &hostEventsFake{}
	calls := 0
	runner := agentEventRunnerFunc(func(ctx context.Context, req schedulers.HostProjectAgentRequest) (domain.ProjectRunRecord, error, error) {
		calls++
		run := domain.ProjectRunRecord{RunID: fmt.Sprintf("child-%d", calls), SchedulerRunID: req.SchedulerRunID, Status: domain.ProjectRunStatusPending}
		if req.OnCreated == nil || req.SchedulerRunID != parent.ID {
			t.Fatalf("missing lifecycle callback or parent: %#v", req)
		}
		req.OnCreated(ctx, run)
		// The event is visible while the runner has not yet produced any output.
		started := lastAgentEvent(t, events)
		if started.Type != "scheduler.agent.started" || started.RunID != parent.ID {
			t.Fatalf("started event = %#v", started)
		}
		var payload domain.SchedulerAgentResult
		if err := json.Unmarshal([]byte(started.PayloadJSON), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.ProjectRunID != run.RunID || payload.SandboxID != "scheduler-sandbox" || started.LinkedSandboxID != "scheduler-sandbox" {
			t.Fatalf("started event/payload = %#v/%#v", started, payload)
		}
		run.Status, run.Output, run.ResultJSON = domain.ProjectRunStatusSucceeded, "tool transcript", `{"finalText":"final reply","cellId":"compat-cell"}`
		return run, nil, nil
	})
	host := schedulers.NewRuntimeHost(schedulers.RunHostDependencies{Events: events, Sessions: schedulerSandbox(), ProjectAgentRunner: runner}, domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler", ProjectID: "project", AgentName: "worker"}}, triggerExecution(parent), schedulers.TriggerEventMetadata{})
	for i := 1; i <= 2; i++ {
		result, err := host.Agent(context.Background(), "prompt", domain.SchedulerAgentRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if result.ProjectRunID != fmt.Sprintf("child-%d", i) || result.Text != "final reply" || result.Output != "tool transcript" {
			t.Fatalf("result = %#v", result)
		}
		completed := lastAgentEvent(t, events)
		var payload domain.SchedulerAgentResult
		if err := json.Unmarshal([]byte(completed.PayloadJSON), &payload); err != nil {
			t.Fatal(err)
		}
		if completed.Type != "scheduler.agent.completed" || completed.RunID != parent.ID || completed.Message != "final reply" || completed.LinkedCellID != "compat-cell" || payload.ProjectRunID != result.ProjectRunID {
			t.Fatalf("completed event/payload = %#v/%#v", completed, payload)
		}
	}
	if len(agentEvents(events)) != 4 {
		t.Fatalf("events = %#v", events.items)
	}
}

func TestSchedulerAgentFailureEventsRetainOnlyPersistedChildIDs(t *testing.T) {
	failure := errors.New("execution failed")
	for _, stage := range []string{"creation", "execution", "completion persistence", "cancellation"} {
		t.Run(stage, func(t *testing.T) {
			events := &hostEventsFake{}
			runner := agentEventRunnerFunc(func(ctx context.Context, req schedulers.HostProjectAgentRequest) (domain.ProjectRunRecord, error, error) {
				if stage == "creation" {
					return domain.ProjectRunRecord{}, nil, failure
				}
				run := domain.ProjectRunRecord{RunID: "child", Status: domain.ProjectRunStatusPending}
				req.OnCreated(ctx, run)
				if stage == "completion persistence" {
					return run, nil, failure
				}
				run.Status, run.Error = domain.ProjectRunStatusFailed, failure.Error()
				if stage == "cancellation" {
					run.Status = domain.ProjectRunStatusCanceled
					return run, context.Canceled, nil
				}
				return run, failure, nil
			})
			host := schedulers.NewRuntimeHost(schedulers.RunHostDependencies{Events: events, Sessions: schedulerSandbox(), ProjectAgentRunner: runner}, domain.Scheduler{Summary: domain.SchedulerSummary{ID: "scheduler", ProjectID: "project", AgentName: "worker"}}, schedulers.RuntimeExecutionContext{ID: "parent", Kind: schedulers.ExecutionKindTrigger}, schedulers.TriggerEventMetadata{})
			result, err := host.Agent(context.Background(), "prompt", domain.SchedulerAgentRequest{})
			if err == nil {
				t.Fatal("expected failure")
			}
			wantID, wantEvents := "child", 2
			if stage == "creation" {
				wantID, wantEvents = "", 1
			}
			if len(agentEvents(events)) != wantEvents || result.ProjectRunID != wantID {
				t.Fatalf("events/result = %#v/%#v", events.items, result)
			}
			failed := lastAgentEvent(t, events)
			var payload domain.SchedulerAgentResult
			if err := json.Unmarshal([]byte(failed.PayloadJSON), &payload); err != nil {
				t.Fatal(err)
			}
			if failed.Type != "scheduler.agent.failed" || failed.RunID != "parent" || payload.ProjectRunID != wantID || failed.Message == "" {
				t.Fatalf("failed event/payload = %#v/%#v", failed, payload)
			}
		})
	}
}
