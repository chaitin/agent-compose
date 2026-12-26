package adapters

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/capabilities"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/execution"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runs"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

func newTrustedHeaderSchedulerRunner(t *testing.T, status string) (*SchedulerSandboxRunner, *CapabilitySandboxResolver, *domain.Sandbox, string) {
	t.Helper()
	ctx := context.Background()
	bridge, driver := newTestSandboxRPCBridge(t)
	resolver := NewCapabilitySandboxResolver(bridge.store)
	resolver.initialized = true
	runner := NewSchedulerSandboxRunner(SchedulerSandboxRunnerDeps{
		Config:           bridge.config,
		Store:            bridge.store,
		ConfigDB:         bridge.configDB,
		WorkspaceEnsurer: bridge.workspaceEnsurer,
		Driver:           driver,
		Streams:          bridge.streams,
		CapTokens:        resolver,
		AgentExecutor:    bridge.agentExecutor,
	})

	const token = "capability-token"
	sandbox, err := bridge.store.CreateSandbox(ctx, "headers", "", driverpkg.RuntimeDriverBoxlite, "", "", "scheduler", nil,
		[]domain.SandboxEnvVar{{Name: capabilities.SandboxTokenEnvName, Value: token, Secret: true}},
		[]domain.SandboxTag{{Name: capabilities.CapsetTagName, Value: "dev"}},
	)
	if err != nil {
		t.Fatalf("CreateSandbox returned error: %v", err)
	}
	sandbox.Summary.VMStatus = status
	if err := bridge.store.UpdateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("UpdateSandbox returned error: %v", err)
	}
	if err := bridge.store.SaveVMState(sandbox.Summary.ID, domain.VMState{
		Driver:    driverpkg.RuntimeDriverBoxlite,
		StartedAt: time.Now().Add(-time.Minute).UTC(),
	}); err != nil {
		t.Fatalf("SaveVMState returned error: %v", err)
	}
	return runner, resolver, sandbox, token
}

func TestSchedulerSandboxRunnerResumeKeepsTrustedHeadersOffBaseToken(t *testing.T) {
	runner, resolver, sandbox, token := newTrustedHeaderSchedulerRunner(t, domain.VMStatusStopped)
	ctx := domain.NewContextWithTrustedHeaders(context.Background(), []domain.TrustedHeader{{Name: "x-mpi-user", Value: "bob"}})
	ctx = domain.WithRootExecution(ctx, domain.ExecutionScheduler, "s1")

	if _, eventType, err := runner.LoadOrResume(ctx, sandbox.Summary.ID); err != nil || eventType != "scheduler.sandbox.resumed" {
		t.Fatalf("LoadOrResume event=%q err=%v", eventType, err)
	}
	binding, ok := resolver.tokens[token]
	if !ok {
		t.Fatal("resumed sandbox token was not indexed")
	}
	if len(binding.TrustedHeaders) != 0 || binding.Execution != (domain.RootExecution{}) {
		t.Fatal("base token acquired execution metadata")
	}
}

type parallelCommandRuntime struct {
	fakeSchedulerCommandRuntime
	started chan activeCommand
}

type activeCommand struct {
	sandbox *domain.Sandbox
	env     map[string]string
	finish  chan struct{}
}

func (r parallelCommandRuntime) ExecStream(ctx context.Context, sandbox *domain.Sandbox, state domain.VMState, spec domain.ExecSpec, stream domain.ExecStreamWriter) (domain.ExecResult, error) {
	cmd := activeCommand{sandbox: sandbox, env: spec.Env, finish: make(chan struct{})}
	select {
	case r.started <- cmd:
	case <-ctx.Done():
		return domain.ExecResult{}, ctx.Err()
	}
	select {
	case <-cmd.finish:
		return r.fakeSchedulerCommandRuntime.ExecStream(ctx, sandbox, state, spec, stream)
	case <-ctx.Done():
		return domain.ExecResult{}, ctx.Err()
	}
}

// Both commands must reach the driver before either is allowed to finish.
// Exercise the real host, sticky binding, executor, file publisher and resolver.
func TestIntegrationStickyParallelCommandCredentials(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	bridge, driver := newTestSandboxRPCBridge(t)
	resolver := NewCapabilitySandboxResolver(bridge.store)
	provider := testCapabilityProvider{target: "http://capability-gateway.test", guide: func(ctx context.Context, _ string) ([]byte, error) {
		return []byte(domain.TrustedHeaderValue(ctx, "x-mpi-user")), nil
	}}
	runner := NewSchedulerSandboxRunner(SchedulerSandboxRunnerDeps{
		Config: bridge.config, Store: bridge.store, ConfigDB: bridge.configDB, Streams: bridge.streams,
		WorkspaceEnsurer: &recordingSchedulerWorkspaceEnsurer{}, Driver: driver, AgentExecutor: bridge.agentExecutor,
		Cap: provider, CapTokens: resolver,
	}, sandboxes.NewLifecycleLocks())
	runtime := parallelCommandRuntime{started: make(chan activeCommand)}
	executor := NewSchedulerCommandExecutor(SchedulerCommandExecutorDeps{
		Config: bridge.config, Store: bridge.store, Streams: bridge.streams, Runtimes: fakeRuntimeProvider{runtime: runtime},
		Cap: provider, CapTokens: resolver,
	})
	scheduler := createNativeTestScheduler(t, ctx, bridge.configDB, domain.Scheduler{Summary: domain.SchedulerSummary{
		ID: "parallel-sticky", Driver: driverpkg.RuntimeDriverDocker, SandboxPolicy: domain.SchedulerSandboxPolicySticky,
		ConcurrencyPolicy: domain.SchedulerConcurrencyPolicyParallel, CapsetIDs: []string{"dev"},
	}, Script: "function main() {}"})
	begin := func(user string) (activeCommand, <-chan error) {
		t.Helper()
		requestCtx := domain.WithRootExecution(ctx, domain.ExecutionScheduler, user+"-request")
		requestCtx = domain.NewContextWithTrustedHeaders(requestCtx, []domain.TrustedHeader{{Name: "x-mpi-user", Value: user}})
		host := schedulers.NewRuntimeHost(schedulers.RunHostDependencies{Sessions: runner, CommandExecutor: executor}, scheduler,
			schedulers.RuntimeExecutionContext{Kind: schedulers.ExecutionKindTrigger, ID: user + "-run", TriggerID: "shared"}, schedulers.TriggerEventMetadata{})
		done := make(chan error, 1)
		go func() {
			result, err := host.Command(requestCtx, domain.SchedulerCommandRequest{Mode: "shell", Script: "echo hello"})
			host.CleanupCommandSessions(requestCtx)
			if err == nil && !result.Success {
				err = errors.New("command failed")
			}
			done <- err
		}()
		select {
		case active := <-runtime.started:
			return active, done
		case err := <-done:
			t.Fatalf("command did not reach guest: %v", err)
		case <-ctx.Done():
			t.Fatal("shared commands did not execute concurrently")
		}
		return activeCommand{}, nil
	}
	a, doneA := begin("alice")
	b, doneB := begin("bob")
	id := a.sandbox.Summary.ID
	if id != b.sandbox.Summary.ID || len(driver.startCalls) != 1 {
		t.Fatal("parallel commands did not reuse sticky sandbox")
	}
	if a.env["CAP_TOKEN"] == b.env["CAP_TOKEN"] || a.env["AGENT_COMPOSE_MPI_SCOPE"] == b.env["AGENT_COMPOSE_MPI_SCOPE"] {
		t.Fatal("shared execution credential or directory")
	}
	check := func(cmd activeCommand, user string) {
		t.Helper()
		binding, err := resolver.ResolveCapabilitySandbox(ctx, cmd.env["CAP_TOKEN"])
		if err != nil || binding.Execution.ClientRequestID != user+"-request" || len(binding.TrustedHeaders) != 1 || binding.TrustedHeaders[0].Value != user {
			t.Fatal("wrong execution identity")
		}
		dir := filepath.Join(capabilities.SandboxRuntimeDir(cmd.sandbox), "mpi", cmd.env["AGENT_COMPOSE_MPI_SCOPE"])
		guide, err := os.ReadFile(filepath.Join(dir, "catalog.md"))
		if err != nil || !strings.Contains(string(guide), user) {
			t.Fatal("wrong scoped guide")
		}
	}
	check(a, "alice")
	check(b, "bob")
	files, err := filepath.Glob(filepath.Join(execution.HostSandboxDir(a.sandbox), "state", "cells", "*", "command-request.json"))
	if err != nil || len(files) != 2 {
		t.Fatalf("expected two command artifacts: %v", err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil || strings.Contains(string(data), a.env["CAP_TOKEN"]) || strings.Contains(string(data), b.env["CAP_TOKEN"]) {
			t.Fatal("could not verify credential-free command artifact")
		}
	}
	close(a.finish)
	if err := <-doneA; err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolveCapabilitySandbox(ctx, a.env["CAP_TOKEN"]); !errors.Is(err, domain.ErrNotFound) {
		t.Fatal("finished credential still valid")
	}
	if err := runner.Shutdown(ctx, id); !errors.Is(err, sandboxes.ErrSandboxInUse) || len(driver.stopCalls) != 0 {
		t.Fatalf("stopped busy sandbox: %v", err)
	}
	check(b, "bob")
	close(b.finish)
	if err := <-doneB; err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolveCapabilitySandbox(ctx, b.env["CAP_TOKEN"]); !errors.Is(err, domain.ErrNotFound) {
		t.Fatal("last credential still valid")
	}
	if err := runner.Shutdown(ctx, id); err != nil || len(driver.stopCalls) != 1 {
		t.Fatalf("idle sandbox did not stop: %v", err)
	}
}

func TestIntegrationSchedulerSandboxRunnerConcurrentExecutionScopes(t *testing.T) {
	runner, resolver, sandbox, token := newTrustedHeaderSchedulerRunner(t, domain.VMStatusRunning)
	provider := testCapabilityProvider{guide: func(ctx context.Context, _ string) ([]byte, error) {
		return []byte(domain.TrustedHeaderValue(ctx, "x-mpi-user")), nil
	}}
	begin := func(user string) (string, string, func()) {
		t.Helper()
		ctx := domain.WithRootExecution(t.Context(), domain.ExecutionScheduler, user+"-run")
		ctx = domain.NewContextWithTrustedHeaders(ctx, []domain.TrustedHeader{{Name: "x-mpi-user", Value: user}})
		loaded, event, err := runner.LoadOrResume(ctx, sandbox.Summary.ID)
		if err != nil || event != "" {
			t.Fatalf("reuse: %q, %v", event, err)
		}
		view, release, err := runs.PrepareCapabilityExecution(ctx, runs.CapabilityGuideDeps{Provider: provider}, resolver, loaded)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		env := execution.BuildSandboxExecEnv(ctx, runner.Config, view, "/root")
		if capabilities.SandboxToken(view) != token || env["AGENT_COMPOSE_MPI_SCOPE"] == "" {
			t.Fatal("execution changed the base credential or lacks a directory")
		}
		return env["CAP_TOKEN"], filepath.Join(capabilities.SandboxRuntimeDir(view), "mpi", env["AGENT_COMPOSE_MPI_SCOPE"]), release
	}
	check := func(user, credential, dir string) {
		t.Helper()
		binding, err := resolver.ResolveCapabilitySandbox(t.Context(), credential)
		if err != nil || len(binding.TrustedHeaders) != 1 || binding.TrustedHeaders[0].Value != user || binding.Execution.ClientRequestID != user+"-run" {
			t.Fatal("execution identity changed during reuse")
		}
		guide, err := os.ReadFile(filepath.Join(dir, "catalog.md"))
		if err != nil || !strings.Contains(string(guide), user) {
			t.Fatal("incorrect guide")
		}
		if _, err := os.Stat(filepath.Join(dir, "capabilities.json")); err != nil {
			t.Fatal(err)
		}
	}
	a, dirA, releaseA := begin("alice")
	b, dirB, _ := begin("bob")
	if a == b || a == token || b == token || dirA == dirB {
		t.Fatal("shared credential or directory")
	}
	check("alice", a, dirA)
	check("bob", b, dirB)
	releaseA()
	if _, err := resolver.ResolveCapabilitySandbox(t.Context(), a); err == nil {
		t.Fatal("ended execution is still authorized")
	}
	if _, err := os.Stat(dirA); !os.IsNotExist(err) {
		t.Fatal("execution directory was not removed")
	}
	check("bob", b, dirB)
	resolver.RevokeSandbox(sandbox.Summary.ID)
	if _, err := resolver.ResolveCapabilitySandbox(t.Context(), b); err == nil {
		t.Fatal("sandbox revocation left an active token")
	}
}
