package schedulers_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

const commandConfigSchedulerDriver = "microsandbox"
const commandConfigDefaultDriver = "docker"

// A scheduler run runs its shell/exec steps in a command sandbox of their own
// rather than in the scheduler's sticky sandbox. Steps may share that one
// sandbox, but only while they ask for the same effective sandbox
// configuration: a step that declares its own driver, guest image, workspace,
// sandbox environment, or volumes must run in the sandbox it asked for, not in
// the previous step's. Omitting an option and repeating the value it inherits
// from the scheduler must still share.
func TestRuntimeHostCommandSandboxReuseRequiresTheSameConfig(t *testing.T) {
	firstVolume := domain.VolumeMountSpec{Type: domain.VolumeMountTypeBind, Source: "./src", Target: "/workspace/src"}
	secondVolume := domain.VolumeMountSpec{Type: domain.VolumeMountTypeBind, Source: "./testdata", Target: "/workspace/testdata"}

	tests := []struct {
		name       string
		configure  func(*domain.Scheduler)
		first      domain.SchedulerCommandRequest
		second     domain.SchedulerCommandRequest
		wantEnsure int
	}{
		{
			name:       "same configuration shares the command sandbox",
			first:      commandSandboxRequest(nil),
			second:     commandSandboxRequest(nil),
			wantEnsure: 1,
		},
		{
			name: "same sandbox environment in another order still shares",
			first: commandSandboxRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxEnv = []domain.SandboxEnvVar{{Name: "B", Value: "2"}, {Name: "A", Value: "1"}}
			}),
			second: commandSandboxRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxEnv = []domain.SandboxEnvVar{{Name: "A", Value: "1"}, {Name: "B", Value: "2"}}
			}),
			wantEnsure: 1,
		},
		{
			name: "same volumes in another order still share",
			first: commandSandboxRequest(func(request *domain.SchedulerCommandRequest) {
				request.Volumes = []domain.VolumeMountSpec{firstVolume, secondVolume}
			}),
			second: commandSandboxRequest(func(request *domain.SchedulerCommandRequest) {
				request.Volumes = []domain.VolumeMountSpec{secondVolume, firstVolume}
			}),
			wantEnsure: 1,
		},
		{
			name:       "a different title still shares the command sandbox",
			first:      commandSandboxRequest(func(request *domain.SchedulerCommandRequest) { request.Title = "build" }),
			second:     commandSandboxRequest(func(request *domain.SchedulerCommandRequest) { request.Title = "test" }),
			wantEnsure: 1,
		},
		{
			name:      "a step that repeats the scheduler policy shares",
			configure: func(scheduler *domain.Scheduler) { scheduler.Summary.SandboxPolicy = domain.SchedulerSandboxPolicyNew },
			first:     plainCommandRequest(nil),
			second: plainCommandRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxPolicy = domain.SchedulerSandboxPolicyNew
			}),
			wantEnsure: 1,
		},
		{
			name:      "a step that names the inherited driver by alias shares",
			configure: func(scheduler *domain.Scheduler) { scheduler.Summary.SandboxPolicy = domain.SchedulerSandboxPolicyNew },
			first: plainCommandRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxPolicy = domain.SchedulerSandboxPolicyNew
			}),
			second: plainCommandRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxPolicy = domain.SchedulerSandboxPolicyNew
				request.Driver = "msb"
			}),
			wantEnsure: 1,
		},
		{
			name: "a step that repeats the scheduler guest image shares",
			configure: func(scheduler *domain.Scheduler) {
				scheduler.Summary.SandboxPolicy = domain.SchedulerSandboxPolicyNew
				scheduler.Summary.GuestImage = "guest:base"
			},
			first: plainCommandRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxPolicy = domain.SchedulerSandboxPolicyNew
			}),
			second: plainCommandRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxPolicy = domain.SchedulerSandboxPolicyNew
				request.GuestImage = "guest:base"
			}),
			wantEnsure: 1,
		},
		{
			name: "an explicit workspace stays distinct from the inherited one",
			configure: func(scheduler *domain.Scheduler) {
				scheduler.Summary.SandboxPolicy = domain.SchedulerSandboxPolicyNew
				scheduler.Summary.WorkspaceID = "workspace-base"
			},
			first: plainCommandRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxPolicy = domain.SchedulerSandboxPolicyNew
			}),
			second: plainCommandRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxPolicy = domain.SchedulerSandboxPolicyNew
				request.WorkspaceID = "workspace-base"
			}),
			wantEnsure: 2,
		},
		{
			name: "steps that declare the same workspace share",
			configure: func(scheduler *domain.Scheduler) {
				scheduler.Summary.SandboxPolicy = domain.SchedulerSandboxPolicyNew
				scheduler.Summary.WorkspaceID = "workspace-base"
			},
			first: plainCommandRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxPolicy = domain.SchedulerSandboxPolicyNew
				request.WorkspaceID = "workspace-base"
			}),
			second: plainCommandRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxPolicy = domain.SchedulerSandboxPolicyNew
				request.WorkspaceID = "workspace-base"
			}),
			wantEnsure: 1,
		},
		{
			name: "a step that repeats the scheduler environment shares",
			configure: func(scheduler *domain.Scheduler) {
				scheduler.Summary.SandboxPolicy = domain.SchedulerSandboxPolicyNew
				scheduler.EnvItems = []domain.SandboxEnvVar{{Name: "BASE", Value: "1"}}
			},
			first: plainCommandRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxPolicy = domain.SchedulerSandboxPolicyNew
			}),
			second: plainCommandRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxPolicy = domain.SchedulerSandboxPolicyNew
				request.SandboxEnv = []domain.SandboxEnvVar{{Name: "BASE", Value: "1"}}
			}),
			wantEnsure: 1,
		},
		{
			name: "a step that repeats the scheduler volumes shares",
			configure: func(scheduler *domain.Scheduler) {
				scheduler.Summary.SandboxPolicy = domain.SchedulerSandboxPolicyNew
				scheduler.Volumes = []domain.VolumeMountSpec{firstVolume}
			},
			first: plainCommandRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxPolicy = domain.SchedulerSandboxPolicyNew
			}),
			second: plainCommandRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxPolicy = domain.SchedulerSandboxPolicyNew
				request.Volumes = []domain.VolumeMountSpec{firstVolume}
			}),
			wantEnsure: 1,
		},
		{
			name:       "a step without the driver gets the scheduler driver's sandbox",
			first:      commandSandboxRequest(nil),
			second:     commandSandboxRequest(func(request *domain.SchedulerCommandRequest) { request.Driver = "" }),
			wantEnsure: 2,
		},
		{
			name: "a step that repeats the inherited daemon default driver shares",
			configure: func(scheduler *domain.Scheduler) {
				scheduler.Summary.Driver = ""
				scheduler.Summary.SandboxPolicy = domain.SchedulerSandboxPolicyNew
			},
			first:      plainCommandRequest(nil),
			second:     plainCommandRequest(func(request *domain.SchedulerCommandRequest) { request.Driver = commandConfigDefaultDriver }),
			wantEnsure: 1,
		},
		{
			name: "a step with another driver splits from the inherited daemon default",
			configure: func(scheduler *domain.Scheduler) {
				scheduler.Summary.Driver = ""
				scheduler.Summary.SandboxPolicy = domain.SchedulerSandboxPolicyNew
			},
			first:      plainCommandRequest(nil),
			second:     plainCommandRequest(func(request *domain.SchedulerCommandRequest) { request.Driver = "boxlite" }),
			wantEnsure: 2,
		},
		{
			name:       "different guest image",
			first:      commandSandboxRequest(nil),
			second:     commandSandboxRequest(func(request *domain.SchedulerCommandRequest) { request.GuestImage = "guest:v2" }),
			wantEnsure: 2,
		},
		{
			name:       "different workspace",
			first:      commandSandboxRequest(nil),
			second:     commandSandboxRequest(func(request *domain.SchedulerCommandRequest) { request.WorkspaceID = "workspace-2" }),
			wantEnsure: 2,
		},
		{
			name:  "different sandbox environment",
			first: commandSandboxRequest(nil),
			second: commandSandboxRequest(func(request *domain.SchedulerCommandRequest) {
				request.SandboxEnv = []domain.SandboxEnvVar{{Name: "A", Value: "1"}}
			}),
			wantEnsure: 2,
		},
		{
			name:       "different volumes",
			first:      commandSandboxRequest(nil),
			second:     commandSandboxRequest(func(request *domain.SchedulerCommandRequest) { request.Volumes = []domain.VolumeMountSpec{firstVolume} }),
			wantEnsure: 2,
		},
		{
			name:       "different pull policy",
			first:      commandSandboxRequest(nil),
			second:     commandSandboxRequest(func(request *domain.SchedulerCommandRequest) { request.PullPolicy = "always" }),
			wantEnsure: 2,
		},
		{
			name:       "different jupyter setting",
			first:      commandSandboxRequest(nil),
			second:     commandSandboxRequest(func(request *domain.SchedulerCommandRequest) { request.JupyterEnabled = true }),
			wantEnsure: 2,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			scheduler := commandConfigScheduler(domain.SchedulerSandboxPolicySticky)
			if test.configure != nil {
				test.configure(&scheduler)
			}
			sessions := &commandConfigSessionsFake{schedulerDriver: scheduler.Summary.Driver, defaultDriver: commandConfigDefaultDriver}
			executor := &commandConfigExecutorFake{}
			host := newCommandConfigHost(t, scheduler, sessions, executor)

			requests := []domain.SchedulerCommandRequest{test.first, test.second}
			for step, request := range requests {
				if _, err := host.Command(ctx, request); err != nil {
					t.Fatalf("step %d: %v", step+1, err)
				}
			}

			if sessions.ensureCalls != test.wantEnsure {
				t.Fatalf("Ensure calls after two commands = %d, want %d: a step must not run in a sandbox that does not match its configuration", sessions.ensureCalls, test.wantEnsure)
			}
			if len(executor.sandboxes) != len(requests) {
				t.Fatalf("executed commands = %d, want %d", len(executor.sandboxes), len(requests))
			}
			for step, request := range requests {
				if got, want := executor.sandboxes[step].Summary.Driver, commandSandboxDriver(scheduler, request, commandConfigDefaultDriver); got != want {
					t.Fatalf("step %d ran with driver %q, want %q", step+1, got, want)
				}
			}
			if same := executor.sandboxes[0].Summary.ID == executor.sandboxes[1].Summary.ID; same != (test.wantEnsure == 1) {
				t.Fatalf("both steps ran in the same sandbox = %t, want %t (sandboxes %q and %q)", same, test.wantEnsure == 1, executor.sandboxes[0].Summary.ID, executor.sandboxes[1].Summary.ID)
			}

			host.CleanupCommandSessions(ctx)
			if len(sessions.shutdowns) != test.wantEnsure {
				t.Fatalf("stopped sandboxes after the run = %#v, want %d", sessions.shutdowns, test.wantEnsure)
			}
		})
	}
}

// A command whose sandbox options cannot be resolved must fail before a sandbox
// is created instead of falling back to an earlier command's sandbox.
func TestRuntimeHostCommandRejectsAnUnresolvableSandboxConfig(t *testing.T) {
	tests := []struct {
		name    string
		request domain.SchedulerCommandRequest
		wantErr string
	}{
		{
			name: "invalid volumes",
			request: commandSandboxRequest(func(request *domain.SchedulerCommandRequest) {
				request.Volumes = []domain.VolumeMountSpec{{Type: domain.VolumeMountTypeBind, Target: "/workspace/src"}}
			}),
			wantErr: "bind mount source is required",
		},
		{
			name:    "unsupported driver",
			request: commandSandboxRequest(func(request *domain.SchedulerCommandRequest) { request.Driver = "bogus" }),
			wantErr: `unsupported agent-compose runtime driver "bogus"`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sessions := &commandConfigSessionsFake{schedulerDriver: commandConfigSchedulerDriver}
			executor := &commandConfigExecutorFake{}
			host := newCommandConfigHost(t, commandConfigScheduler(domain.SchedulerSandboxPolicySticky), sessions, executor)

			_, err := host.Command(context.Background(), test.request)
			if err == nil || !strings.Contains(err.Error(), "resolve command sandbox configuration") || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("Command error = %v, want %q", err, test.wantErr)
			}
			if sessions.ensureCalls != 0 || executor.calls != 0 {
				t.Fatalf("ensure/exec calls = %d/%d, want 0/0", sessions.ensureCalls, executor.calls)
			}
		})
	}
}

// A failed Ensure must not leave its sandbox key cached, or every later step in
// the run would reuse a sandbox that was never created.
func TestRuntimeHostCommandRetriesAfterAFailedEnsure(t *testing.T) {
	sessions := &commandConfigSessionsFake{
		schedulerDriver: commandConfigSchedulerDriver,
		ensureErr:       errors.New("sandbox host unavailable"),
	}
	executor := &commandConfigExecutorFake{}
	host := newCommandConfigHost(t, commandConfigScheduler(domain.SchedulerSandboxPolicySticky), sessions, executor)
	request := commandSandboxRequest(nil)

	if _, err := host.Command(context.Background(), request); err == nil || !strings.Contains(err.Error(), "sandbox host unavailable") {
		t.Fatalf("first Command error = %v, want the Ensure failure", err)
	}
	if sessions.ensureCalls != 1 {
		t.Fatalf("Ensure calls after the failed command = %d, want 1", sessions.ensureCalls)
	}

	sessions.ensureErr = nil
	if _, err := host.Command(context.Background(), request); err != nil {
		t.Fatalf("second Command: %v", err)
	}
	if sessions.ensureCalls != 2 {
		t.Fatalf("Ensure calls after the retry = %d, want 2: a failed Ensure must not be cached", sessions.ensureCalls)
	}
}

// A cached command sandbox that stopped must be replaced, not reused.
func TestRuntimeHostCommandReplacesAStoppedCachedSandbox(t *testing.T) {
	sessions := &commandConfigSessionsFake{schedulerDriver: commandConfigSchedulerDriver}
	executor := &commandConfigExecutorFake{}
	host := newCommandConfigHost(t, commandConfigScheduler(domain.SchedulerSandboxPolicySticky), sessions, executor)
	request := commandSandboxRequest(nil)

	first, err := host.Command(context.Background(), request)
	if err != nil {
		t.Fatalf("first Command: %v", err)
	}
	sessions.sessions[0].Summary.VMStatus = domain.VMStatusStopped

	second, err := host.Command(context.Background(), request)
	if err != nil {
		t.Fatalf("second Command: %v", err)
	}
	if sessions.ensureCalls != 2 || first.SandboxID == second.SandboxID {
		t.Fatalf("Ensure calls/sandboxes = %d/%q,%q, want a replacement sandbox", sessions.ensureCalls, first.SandboxID, second.SandboxID)
	}
}

func commandSandboxRequest(mutate func(*domain.SchedulerCommandRequest)) domain.SchedulerCommandRequest {
	request := domain.SchedulerCommandRequest{
		Mode: "exec", Command: "make", Args: []string{"test"},
		SandboxPolicy: domain.SchedulerSandboxPolicyNew, Driver: "boxlite",
	}
	if mutate != nil {
		mutate(&request)
	}
	return request
}

func plainCommandRequest(mutate func(*domain.SchedulerCommandRequest)) domain.SchedulerCommandRequest {
	request := domain.SchedulerCommandRequest{
		Mode: "exec", Command: "make", Args: []string{"test"},
	}
	if mutate != nil {
		mutate(&request)
	}
	return request
}

func commandSandboxDriver(scheduler domain.Scheduler, request domain.SchedulerCommandRequest, defaultDriver string) string {
	value := strings.TrimSpace(request.Driver)
	if value == "" {
		value = strings.TrimSpace(scheduler.Summary.Driver)
	}
	driver, err := driverpkg.ResolveSandboxRuntimeDriver(value, defaultDriver)
	if err != nil {
		return value
	}
	return driver
}

func commandConfigScheduler(policy string) domain.Scheduler {
	return domain.Scheduler{Summary: domain.SchedulerSummary{
		ID: "scheduler-1", Name: "Scheduler", Runtime: domain.SchedulerRuntimeScheduler,
		Driver: commandConfigSchedulerDriver, SandboxPolicy: policy,
	}}
}

func newCommandConfigHost(t *testing.T, scheduler domain.Scheduler, sessions schedulers.HostSandboxRunner, executor schedulers.HostCommandExecutor) *schedulers.RuntimeHost {
	t.Helper()
	return schedulers.NewRuntimeHost(schedulers.RunHostDependencies{
		Store: &hostStoreFake{}, Events: &hostEventsFake{}, Sessions: sessions, CommandExecutor: executor,
		DefaultRuntimeDriver: commandConfigDefaultDriver,
	}, scheduler, triggerExecution(&domain.SchedulerRunSummary{ID: "run-1", SchedulerID: scheduler.Summary.ID}), schedulers.TriggerEventMetadata{})
}

// commandConfigSessionsFake creates one running sandbox per Ensure call while
// applying the per-call driver, as the real scheduler sandbox runner does.
type commandConfigSessionsFake struct {
	schedulerDriver string
	defaultDriver   string
	ensureErr       error
	sessions        []*domain.Sandbox
	ensureCalls     int
	shutdowns       []string
}

func (s *commandConfigSessionsFake) Ensure(_ context.Context, _ domain.Scheduler, request domain.SchedulerAgentRequest, _ bool) (*domain.Sandbox, string, error) {
	s.ensureCalls++
	if s.ensureErr != nil {
		return nil, "", s.ensureErr
	}
	driver := request.Driver
	if driver == "" {
		driver = s.schedulerDriver
	}
	resolved, err := driverpkg.ResolveSandboxRuntimeDriver(driver, s.defaultDriver)
	if err != nil {
		return nil, "", err
	}
	driver = resolved
	session := &domain.Sandbox{Summary: domain.SandboxSummary{
		ID: fmt.Sprintf("command-sandbox-%d", s.ensureCalls), Driver: driver, VMStatus: domain.VMStatusRunning,
	}}
	s.sessions = append(s.sessions, session)
	return session, "scheduler.sandbox.created", nil
}

func (s *commandConfigSessionsFake) Load(_ context.Context, sessionID string) (*domain.Sandbox, error) {
	for _, session := range s.sessions {
		if session.Summary.ID == sessionID {
			return session, nil
		}
	}
	return nil, fmt.Errorf("sandbox %q not found", sessionID)
}

func (s *commandConfigSessionsFake) Shutdown(_ context.Context, sessionID string) error {
	s.shutdowns = append(s.shutdowns, sessionID)
	return nil
}

type commandConfigExecutorFake struct {
	sandboxes []*domain.Sandbox
	calls     int
}

func (e *commandConfigExecutorFake) ExecuteSchedulerCommand(_ context.Context, session *domain.Sandbox, _ domain.SchedulerCommandRequest) (domain.SchedulerCommandResult, error) {
	e.calls++
	e.sandboxes = append(e.sandboxes, session)
	return domain.SchedulerCommandResult{Success: true, SandboxID: session.Summary.ID}, nil
}
