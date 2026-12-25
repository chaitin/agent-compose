package runs

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/chaitin/agent-compose/pkg/capabilities"
	"github.com/chaitin/agent-compose/pkg/capability"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

type CapabilityExecutionBinder interface {
	BindExecution(context.Context, *domain.Sandbox) (token string, release func(), err error)
}

// PrepareCapabilityExecution gives just this exec a private view of the
// sandbox. Its directory name is independent of both credentials and caller
// input, so a failed read cannot select an older execution's files.
func PrepareCapabilityExecution(ctx context.Context, deps CapabilityGuideDeps, binder CapabilityExecutionBinder, sandbox *domain.Sandbox) (*domain.Sandbox, func(), error) {
	ids := capabilities.SandboxCapsets(sandbox)
	deps.executionDir = strings.ReplaceAll(uuid.NewString(), "-", "")
	vars := []domain.SandboxEnvVar{{Name: capabilities.ExecutionScopeEnvName, Value: deps.executionDir}}
	revoke := func() {}
	var token string
	if binder != nil && len(ids) != 0 && capabilities.SandboxToken(sandbox) != "" {
		var err error
		token, revoke, err = binder.BindExecution(ctx, sandbox)
		if err != nil {
			return nil, nil, err
		}
	}
	// An unbound exec must not inherit a credential from the sandbox or request.
	vars = append(vars, domain.SandboxEnvVar{Name: capabilities.SandboxTokenEnvName, Value: token, Secret: true})
	view := *sandbox
	view.RuntimeEnvItems = domain.MergeEnvItems(sandbox.RuntimeEnvItems, vars)
	WriteCapabilityGuide(ctx, deps, sandbox, ids)
	return &view, sync.OnceFunc(func() {
		revoke()
		deps.removeExecutionFiles(ctx, sandbox)
	}), nil
}

func (d CapabilityGuideDeps) removeExecutionFiles(ctx context.Context, sandbox *domain.Sandbox) {
	dir := capabilities.SandboxRuntimeDir(sandbox)
	if _, err := hex.DecodeString(d.executionDir); dir == "" || len(d.executionDir) != 32 || err != nil {
		return
	}
	if root, err := os.OpenRoot(filepath.Dir(dir)); err == nil {
		if err := root.RemoveAll(filepath.Join(filepath.Base(dir), "mpi", d.executionDir)); err != nil {
			slog.Warn("remove execution capability directory", "sandbox_id", sandbox.Summary.ID, "error", err)
		}
		if err := root.Close(); err != nil {
			slog.Warn("close execution sandbox after cleanup", "sandbox_id", sandbox.Summary.ID, "error", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		slog.Warn("open execution sandbox for cleanup", "sandbox_id", sandbox.Summary.ID, "error", err)
	}
	if d.WriteGuestFile != nil && d.Config != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		for _, name := range []string{"catalog.md", "capabilities.json"} {
			if err := d.WriteGuestFile(cleanup, d.guestFile(name), nil); err != nil {
				slog.Warn("remove guest capability file", "sandbox_id", sandbox.Summary.ID, "file", name, "error", err)
			}
		}
	}
}

func (c *Controller) prepareRunCapabilities(ctx context.Context, sandbox *domain.Sandbox, req RunAgentRequest) (*domain.Sandbox, func(), error) {
	// A scheduler child gets its own credential but keeps the scheduler's root
	// execution for callback correlation. The request key is not a credential.
	return PrepareCapabilityExecution(runCapabilityContext(ctx, req.SchedulerRunID, req.ClientRequestID), CapabilityGuideDeps{
		Provider: c.cap, Store: c.store, Streams: c.streams, Config: c.config,
		WriteGuestFile: c.sandboxGuestFileWriter(sandbox),
	}, c.capTokens, sandbox)
}

func runCapabilityContext(ctx context.Context, schedulerRunID, clientRequestID string) context.Context {
	if schedulerRunID != "" {
		return ctx
	}
	return domain.WithRootExecution(ctx, domain.ExecutionAgent, clientRequestID)
}

func detachedRunCapability(ctx context.Context, run domain.ProjectRunRecord, sandbox *domain.Sandbox, vmState domain.VMState) domain.DetachedRunCapability {
	var binding domain.DetachedRunCapability
	var token string
	for _, env := range sandbox.RuntimeEnvItems {
		switch env.Name {
		case capabilities.ExecutionScopeEnvName:
			binding.Scope = env.Value
		case capabilities.SandboxTokenEnvName:
			token = env.Value
		}
	}
	if token == "" || binding.Scope == "" {
		return binding
	}
	ctx = runCapabilityContext(ctx, run.SchedulerRunID, run.ClientRequestID)
	binding.TokenHash = capabilities.TokenDigest(token)
	scope := capabilities.GuideScopeFromSandbox(sandbox)
	binding.SandboxID, binding.ProjectID, binding.AgentID = sandbox.Summary.ID, scope.ProjectID, scope.AgentID
	binding.CapsetIDs = capabilities.SandboxCapsets(sandbox)
	binding.TrustedHeaders = capability.ExtensionHeaders(domain.TrustedHeadersFromContext(ctx))
	binding.Execution = domain.RootExecutionFromContext(ctx)
	binding.RuntimeID = vmState.BoxID
	binding.RuntimeStartedAt = vmState.StartedAt
	return binding
}

// reattachedCapabilityCleanup uses the original scope. The caller releases it
// before staging a terminal outcome (which discards the durable binding), but
// not when this daemon disconnects from the still-running guest.
func (c *Controller) reattachedCapabilityCleanup(ctx context.Context, run domain.ProjectRunRecord, sandbox *domain.Sandbox) func() {
	store, ok := c.configDB.(detachedRunStore)
	if !ok {
		return func() {}
	}
	scope, err := store.DetachedRunCapabilityScope(ctx, run.RunID, run.ExecutionID)
	if err != nil {
		slog.Warn("load detached run capability scope for cleanup", "run_id", run.RunID, "error", err)
	}
	if scope == "" {
		return func() {}
	}
	return sync.OnceFunc(func() {
		deps := CapabilityGuideDeps{Config: c.config, executionDir: scope}
		if sandbox.Summary.VMStatus == domain.VMStatusRunning {
			deps.WriteGuestFile = c.sandboxGuestFileWriter(sandbox)
		}
		deps.removeExecutionFiles(ctx, sandbox)
	})
}
