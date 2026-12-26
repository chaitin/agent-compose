package runs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/chaitin/agent-compose/pkg/capabilities"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
)

type detachedCapabilityRuntime struct {
	attach func(context.Context, domain.ExecStreamWriter) error
}

func (r detachedCapabilityRuntime) ExecStream(ctx context.Context, _ *domain.Sandbox, _ domain.VMState, spec domain.ExecSpec, writer domain.ExecStreamWriter) (domain.ExecResult, error) {
	switch spec.Args[0] {
	case "capabilities":
		writer(domain.ExecChunk{Stream: domain.StdioStdout, Text: `{"detach":true}`})
	case "attach":
		return domain.ExecResult{}, r.attach(ctx, writer)
	}
	return domain.ExecResult{}, nil
}

type detachedRunTestStore struct {
	*fakeControllerStore
	binding domain.DetachedRunCapability
}

func (s *detachedRunTestStore) RecordDetachedProjectRun(ctx context.Context, run domain.ProjectRunRecord, binding domain.DetachedRunCapability) error {
	s.binding = binding
	_, err := s.UpdateProjectRun(ctx, run)
	return err
}

func (s *detachedRunTestStore) DetachedRunCapabilityScope(context.Context, string, string) (string, error) {
	return s.binding.Scope, nil
}

func (s *detachedRunTestStore) HasLiveDetachedProjectRun(ctx context.Context, id string) (bool, error) {
	run, err := s.GetProjectRun(ctx, "run-1")
	return run.SandboxID == id && run.Detach && run.Status == domain.ProjectRunStatusRunning, err
}

func TestIntegrationDetachedProjectRunRetainsCapabilityScopeAndSandbox(t *testing.T) {
	ctx := t.Context()
	first, run := newReattachTestController(t, nil)
	store := &detachedRunTestStore{fakeControllerStore: first.configDB.(*fakeControllerStore)}
	run.Detach, run.ExecutionID = false, ""
	run.ClientRequestID = "root-request"
	run, err := store.UpdateProjectRun(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	sandbox, err := first.store.GetSandbox(ctx, run.SandboxID)
	if err != nil {
		t.Fatal(err)
	}
	sandbox.Summary.Tags = append(sandbox.Summary.Tags, domain.SandboxTag{Name: "project", Value: run.ProjectID}, domain.SandboxTag{Name: capabilities.CapsetTagName, Value: "dev"})
	sandbox.EnvItems = append(sandbox.EnvItems, domain.SandboxEnvVar{Name: capabilities.SandboxTokenEnvName, Value: "base-token", Secret: true})
	first.configDB = store
	first.capTokens = &recordingCapabilitySandboxIndexer{}
	first.detachCache = &detachCapabilityCache{}
	shutdown := make(chan struct{})
	disconnect := func(signal chan struct{}) RuntimeProvider {
		return func(*domain.Sandbox) (Runtime, error) {
			return detachedCapabilityRuntime{attach: func(ctx context.Context, _ domain.ExecStreamWriter) error {
				close(signal)
				<-ctx.Done()
				return ctx.Err()
			}}, nil
		}
	}
	first.runtime = disconnect(shutdown)
	request := RunAgentRequest{ClientRequestID: run.ClientRequestID}
	ctx = domain.NewContextWithTrustedHeaders(ctx, []domain.TrustedHeader{{Name: "x-mpi-user-id", Value: "user-1"}})
	view, release, err := first.prepareRunCapabilities(ctx, sandbox, request)
	if err != nil {
		t.Fatal(err)
	}
	if _, execErr, err := first.completeProjectRunCommand(WithDaemonShutdown(ctx, shutdown), sandboxedProjectRun{
		Run: run, Request: request, Sandbox: view, Release: release, TransitionCtx: ctx,
	}, "echo hello"); execErr != nil || err != nil {
		t.Fatalf("disconnect = %v, %v", execErr, err)
	}
	run, err = store.GetProjectRun(ctx, run.RunID)
	if err != nil || !run.Detach || run.Status != domain.ProjectRunStatusRunning {
		t.Fatalf("after disconnect: %+v, %v", run, err)
	}
	binding := store.binding
	if binding.TokenHash != capabilities.TokenDigest("execution-test-token") || binding.Execution.ClientRequestID != request.ClientRequestID || len(binding.TrustedHeaders) != 1 || binding.TrustedHeaders[0].Name != "x-octobus-ext-user-id" {
		t.Fatalf("detached binding = %+v", binding)
	}
	catalog := filepath.Join(capabilities.SandboxRuntimeDir(sandbox), "mpi", binding.Scope, "capabilities.json")
	if _, err := os.Stat(catalog); err != nil {
		t.Fatalf("scoped catalog missing after disconnect: %v", err)
	}
	locks := sandboxes.NewLifecycleLocks()
	driver := &fakeControllerDriver{}
	fresh := &Controller{
		config:         first.config,
		configDB:       store,
		store:          first.store,
		lifecycleLocks: locks,
		driver:         driver,
		lifecycle: newTestRunLifecycle(testRunLifecycleDeps{
			Config:       first.config,
			Store:        first.store.(sandboxes.LifecycleStore),
			Driver:       driver,
			Locks:        locks,
			DetachedRuns: store,
		}),
	}
	// Even before the new follower obtains its reference, another run's
	// stop-on-completion must not stop the surviving detached task.
	if err := fresh.stopProjectRunSandbox(ctx, sandbox); !errors.Is(err, sandboxes.ErrSandboxInUse) || driver.stopped {
		t.Fatalf("automatic stop before reattach: stopped=%v err=%v", driver.stopped, err)
	}
	secondShutdown := make(chan struct{})
	fresh.runtime = disconnect(secondShutdown)
	if got, err := fresh.ReattachDetachedRun(WithDaemonShutdown(ctx, secondShutdown), run); err != nil || got.Status != domain.ProjectRunStatusRunning {
		t.Fatalf("second disconnect: %+v, %v", got, err)
	}
	if _, err := os.Stat(catalog); err != nil || locks.InUse(run.SandboxID) {
		t.Fatalf("second disconnect did not preserve catalog or release follower reference: %v", err)
	}
	payload := fakeRuntimeCommandPayload(domain.RuntimeCommandResult{Stdout: "hello\n", Output: "hello\n", Success: true})
	records := []string{attachOutRecord(t, payload, 0), `{"t":"exit","code":0,"reason":"completed"}`}
	fresh.runtime = func(*domain.Sandbox) (Runtime, error) {
		return detachedCapabilityRuntime{attach: func(_ context.Context, writer domain.ExecStreamWriter) error {
			if !locks.InUse(run.SandboxID) {
				t.Error("reattaching run did not acquire an execution reference")
			}
			for _, record := range records {
				writer(domain.ExecChunk{Stream: domain.StdioStdout, Text: record + "\n"})
			}
			return nil
		}}, nil
	}
	finished, err := fresh.ReattachDetachedRun(ctx, run)
	if err != nil || finished.Status != domain.ProjectRunStatusSucceeded {
		t.Fatalf("reattach: %+v, %v", finished, err)
	}
	if _, err := os.Stat(catalog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scoped catalog not removed at completion: %v", err)
	}
	if active, err := store.HasLiveDetachedProjectRun(ctx, run.SandboxID); err != nil || active || locks.InUse(run.SandboxID) {
		t.Fatalf("completed run still holds sandbox: active=%v err=%v", active, err)
	}
}
