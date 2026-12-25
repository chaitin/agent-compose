package runs

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/chaitin/agent-compose/pkg/capabilities"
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
	if dir == "" || d.executionDir == "" {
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
	if req.SchedulerRunID == "" {
		ctx = domain.WithRootExecution(ctx, domain.ExecutionAgent, req.ClientRequestID)
	}
	return PrepareCapabilityExecution(ctx, CapabilityGuideDeps{
		Provider: c.cap, Store: c.store, Streams: c.streams, Config: c.config,
		WriteGuestFile: c.sandboxGuestFileWriter(sandbox),
	}, c.capTokens, sandbox)
}
