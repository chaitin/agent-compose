package adapters

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/chaitin/agent-compose/pkg/capabilities"
	"github.com/chaitin/agent-compose/pkg/capability"
	"github.com/chaitin/agent-compose/pkg/capproxy"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

type CapabilitySandboxStore interface {
	ListSandboxes(context.Context, domain.SandboxListOptions) (domain.SandboxListResult, error)
}

type DetachedCapabilityStore interface {
	ResolveDetachedRunCapability(context.Context, string) (domain.DetachedRunCapability, error)
}

type CapabilitySandboxResolver struct {
	store    CapabilitySandboxStore
	detached DetachedCapabilityStore
	initMu   sync.Mutex

	mu              sync.RWMutex
	initialized     bool
	tokens          map[string]capproxy.SandboxBinding
	tokensBySandbox map[string]*sandboxTokens
}

type sandboxTokens struct {
	base   string
	active map[string]struct{}
}

func NewCapabilitySandboxResolver(store CapabilitySandboxStore, detached ...DetachedCapabilityStore) *CapabilitySandboxResolver {
	r := &CapabilitySandboxResolver{
		store:           store,
		tokens:          map[string]capproxy.SandboxBinding{},
		tokensBySandbox: map[string]*sandboxTokens{},
	}
	if len(detached) != 0 {
		r.detached = detached[0]
	}
	return r
}

func (r *CapabilitySandboxResolver) Rebuild(ctx context.Context) error {
	if r == nil || r.store == nil {
		return fmt.Errorf("capability sandbox store is required")
	}
	tokens := map[string]capproxy.SandboxBinding{}
	tokensBySandbox := map[string]*sandboxTokens{}
	offset := 0
	const pageSize = 200
	for {
		result, err := r.store.ListSandboxes(ctx, domain.SandboxListOptions{Offset: offset, Limit: pageSize})
		if err != nil {
			return err
		}
		for _, sandbox := range result.Sandboxes {
			indexCapabilitySandbox(tokens, tokensBySandbox, sandbox)
		}
		if !result.HasMore {
			break
		}
		offset = result.NextOffset
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tokens = tokens
	r.tokensBySandbox = tokensBySandbox
	r.initialized = true
	return nil
}

// IndexSandbox only refreshes the identity-free sandbox credential. Reusing
// a running sandbox must not replace another process's execution binding.
func (r *CapabilitySandboxResolver) IndexSandbox(_ context.Context, sandbox *domain.Sandbox) {
	if r == nil || sandbox == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureMapsLocked()
	if sandbox.Summary.VMStatus != domain.VMStatusRunning {
		r.revokeSandboxLocked(sandbox.Summary.ID)
		return
	}
	indexCapabilitySandbox(r.tokens, r.tokensBySandbox, sandbox)
}

// BindExecution issues an in-memory credential for exactly one guest exec.
// Project runs separately persist the binding only when launching a detached task.
func (r *CapabilitySandboxResolver) BindExecution(ctx context.Context, sandbox *domain.Sandbox) (string, func(), error) {
	if r == nil || sandbox == nil {
		return "", nil, fmt.Errorf("capability sandbox is required")
	}
	if err := r.ensureInitialized(ctx); err != nil {
		return "", nil, err
	}
	id := sandbox.Summary.ID
	r.mu.Lock()
	defer r.mu.Unlock()
	set := r.tokensBySandbox[id]
	if set == nil || set.base == "" || sandbox.Summary.VMStatus != domain.VMStatusRunning {
		return "", nil, fmt.Errorf("capability sandbox is not active")
	}
	binding := sandboxBinding(sandbox)
	if binding.ProjectID != r.tokens[set.base].ProjectID {
		return "", nil, fmt.Errorf("capability sandbox project changed")
	}
	binding.TrustedHeaders = capability.ExtensionHeaders(domain.TrustedHeadersFromContext(ctx))
	binding.Execution = domain.RootExecutionFromContext(ctx)
	token := uuid.NewString()
	set.active[token] = struct{}{}
	r.tokens[token] = binding
	return token, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.tokens, token)
		delete(set.active, token)
	}, nil
}

func (r *CapabilitySandboxResolver) RevokeSandbox(sandboxID string) {
	if r == nil {
		return
	}
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureMapsLocked()
	r.revokeSandboxLocked(sandboxID)
}

func (r *CapabilitySandboxResolver) ResolveCapabilitySandbox(ctx context.Context, token string) (capproxy.SandboxBinding, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return capproxy.SandboxBinding{}, fmt.Errorf("capability sandbox token is required")
	}
	if r == nil || r.store == nil {
		return capproxy.SandboxBinding{}, fmt.Errorf("capability sandbox store is required")
	}
	if err := r.ensureInitialized(ctx); err != nil {
		return capproxy.SandboxBinding{}, err
	}
	r.mu.RLock()
	binding, ok := r.tokens[token]
	r.mu.RUnlock()
	if ok {
		return binding, nil
	}
	return r.resolveDetachedExecution(ctx, token)
}

func (r *CapabilitySandboxResolver) resolveDetachedExecution(ctx context.Context, token string) (capproxy.SandboxBinding, error) {
	notFound := domain.ClassifyError(domain.ErrNotFound, "capability sandbox token not found", nil)
	vmStore, ok := r.store.(interface {
		GetVMState(string) (domain.VMState, error)
	})
	if r.detached == nil || !ok {
		return capproxy.SandboxBinding{}, notFound
	}
	// Execution and sandbox credentials are issued as UUIDs. Do not turn
	// arbitrary malformed guest input into persistent lookups.
	if _, err := uuid.Parse(token); len(token) != 36 || err != nil {
		return capproxy.SandboxBinding{}, notFound
	}
	persisted, err := r.detached.ResolveDetachedRunCapability(ctx, capabilities.TokenDigest(token))
	if errors.Is(err, domain.ErrNotFound) {
		return capproxy.SandboxBinding{}, notFound
	}
	if err != nil {
		return capproxy.SandboxBinding{}, fmt.Errorf("detached capability token lookup failed")
	}
	if persisted.RuntimeID == "" && persisted.RuntimeStartedAt.IsZero() {
		return capproxy.SandboxBinding{}, notFound
	}
	vm, err := vmStore.GetVMState(persisted.SandboxID)
	if err != nil || vm.BoxID != persisted.RuntimeID || !vm.StartedAt.Equal(persisted.RuntimeStartedAt) || !vm.StoppedAt.IsZero() {
		return capproxy.SandboxBinding{}, notFound
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	set := r.tokensBySandbox[persisted.SandboxID]
	if set == nil || set.base == "" {
		return capproxy.SandboxBinding{}, notFound
	}
	current := r.tokens[set.base]
	if current.ProjectID != persisted.ProjectID {
		return capproxy.SandboxBinding{}, notFound
	}
	// A surviving process keeps its original grants, never gains another
	// execution's grants, and cannot use a capset removed from the sandbox.
	var capsets []string
	for _, id := range persisted.CapsetIDs {
		if slices.Contains(current.CapsetIDs, id) {
			capsets = append(capsets, id)
		}
	}
	if len(capsets) == 0 {
		return capproxy.SandboxBinding{}, notFound
	}
	return capproxy.SandboxBinding{
		SandboxID: persisted.SandboxID, ProjectID: persisted.ProjectID, AgentID: persisted.AgentID,
		CapsetIDs: capsets, TrustedHeaders: persisted.TrustedHeaders, Execution: persisted.Execution,
	}, nil
}

func (r *CapabilitySandboxResolver) ensureInitialized(ctx context.Context) error {
	r.mu.RLock()
	initialized := r.initialized
	r.mu.RUnlock()
	if initialized {
		return nil
	}
	// Concurrent first uses must not rebuild over an already-issued token.
	r.initMu.Lock()
	defer r.initMu.Unlock()
	r.mu.RLock()
	initialized = r.initialized
	r.mu.RUnlock()
	if initialized {
		return nil
	}
	return r.Rebuild(ctx)
}

func (r *CapabilitySandboxResolver) ensureMapsLocked() {
	if r.tokens == nil {
		r.tokens = map[string]capproxy.SandboxBinding{}
	}
	if r.tokensBySandbox == nil {
		r.tokensBySandbox = map[string]*sandboxTokens{}
	}
}

func (r *CapabilitySandboxResolver) revokeSandboxLocked(sandboxID string) {
	tokenSet := r.tokensBySandbox[sandboxID]
	if tokenSet == nil {
		return
	}
	delete(r.tokens, tokenSet.base)
	for token := range tokenSet.active {
		delete(r.tokens, token)
	}
	delete(r.tokensBySandbox, sandboxID)
}

func indexCapabilitySandbox(tokens map[string]capproxy.SandboxBinding, tokensBySandbox map[string]*sandboxTokens, sandbox *domain.Sandbox) {
	if sandbox == nil || sandbox.Summary.VMStatus != domain.VMStatusRunning {
		return
	}
	id := sandbox.Summary.ID
	set := tokensBySandbox[id]
	if set != nil {
		delete(tokens, set.base)
		set.base = ""
	}
	token := capabilities.SandboxToken(sandbox)
	binding := sandboxBinding(sandbox)
	if token == "" || len(binding.CapsetIDs) == 0 {
		return
	}
	if set == nil {
		set = &sandboxTokens{active: make(map[string]struct{})}
		tokensBySandbox[id] = set
	}
	set.base = token
	tokens[token] = binding
}

func sandboxBinding(sandbox *domain.Sandbox) capproxy.SandboxBinding {
	scope := capabilities.GuideScopeFromSandbox(sandbox)
	return capproxy.SandboxBinding{
		SandboxID: sandbox.Summary.ID,
		ProjectID: scope.ProjectID,
		AgentID:   scope.AgentID,
		CapsetIDs: capabilities.SandboxCapsets(sandbox),
	}
}
