package api

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/llms"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

// LLMProviderStore supplies persistent API-owned upstream provider management
// and the effective default model reference.
type LLMProviderStore interface {
	CreateLLMProvider(context.Context, llms.ProviderReplacement) (llms.Provider, error)
	GetManagedLLMProvider(context.Context, string) (llms.Provider, error)
	ListManagedLLMProviders(context.Context) ([]llms.Provider, error)
	UpdateLLMProvider(context.Context, llms.ProviderReplacement) (llms.Provider, error)
	DeleteLLMProvider(context.Context, string) error
	ListLLMProviderModelConfigs(context.Context) ([]llms.ProviderModelBinding, error)
	DefaultLLMModelReference(context.Context) (string, string, bool, error)
	SetDefaultLLMModel(context.Context, llms.ModelReference) (llms.ModelReference, error)
	ClearDefaultLLMModel(context.Context) error
}

// CreateProvider creates an API-owned upstream model provider.
func (h *LLMHandler) CreateProvider(ctx context.Context, req *connect.Request[agentcomposev2.CreateProviderRequest]) (*connect.Response[agentcomposev2.CreateProviderResponse], error) {
	input, err := providerReplacementFromV2(req.Msg.GetProvider())
	if err != nil {
		return nil, apierror.NotApplied(err)
	}
	provider, err := h.providers.CreateLLMProvider(ctx, input)
	if err != nil {
		return nil, err
	}
	response := h.writtenProviderResponse(ctx, provider)
	return connect.NewResponse(&agentcomposev2.CreateProviderResponse{Provider: response}), nil
}

// GetProvider returns public configuration for an API-owned provider.
func (h *LLMHandler) GetProvider(ctx context.Context, req *connect.Request[agentcomposev2.GetProviderRequest]) (*connect.Response[agentcomposev2.GetProviderResponse], error) {
	provider, err := h.providers.GetManagedLLMProvider(ctx, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	response, err := h.providerResponse(ctx, provider)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&agentcomposev2.GetProviderResponse{Provider: response}), nil
}

// ListProviders lists API-owned providers, including disabled entries.
func (h *LLMHandler) ListProviders(ctx context.Context, req *connect.Request[agentcomposev2.ListProvidersRequest]) (*connect.Response[agentcomposev2.ListProvidersResponse], error) {
	providers, err := h.providers.ListManagedLLMProviders(ctx)
	if err != nil {
		return nil, err
	}
	bindings, err := h.providers.ListLLMProviderModelConfigs(ctx)
	if err != nil {
		return nil, err
	}
	page, total, err := paginateList(providers, req.Msg.GetOffset(), req.Msg.GetLimit())
	if err != nil {
		return nil, err
	}
	result := make([]*agentcomposev2.LLMProvider, 0, len(page))
	for _, provider := range page {
		target, _ := h.probeTarget(ctx, provider, bindings)
		converted, err := providerToV2(provider, bindings, h.cachedCapabilities(target))
		if err != nil {
			return nil, err
		}
		result = append(result, converted)
	}
	return connect.NewResponse(&agentcomposev2.ListProvidersResponse{Providers: result, Total: total}), nil
}

// UpdateProvider applies explicit fields and preserves omitted values.
func (h *LLMHandler) UpdateProvider(ctx context.Context, req *connect.Request[agentcomposev2.UpdateProviderRequest]) (*connect.Response[agentcomposev2.UpdateProviderResponse], error) {
	input, err := providerReplacementFromV2(req.Msg.GetProvider())
	if err != nil {
		return nil, apierror.NotApplied(err)
	}
	provider, err := h.providers.UpdateLLMProvider(ctx, input)
	if err != nil {
		return nil, err
	}
	response := h.writtenProviderResponse(ctx, provider)
	return connect.NewResponse(&agentcomposev2.UpdateProviderResponse{Provider: response}), nil
}

// writtenProviderResponse converts a connection this handler just wrote, reading
// the declared models once for both the response and the post-write probe.
//
// The write is committed before this runs, so a description failure must not be
// reported as a failed mutation: a client that retried a Create would hit
// ErrAlreadyExists for configuration that was applied, and a connection that
// exists would read like one that does not. Either failure — the read, or a
// stored model the response cannot carry — is logged and the connection is
// reported without its model list, which is how a connection that declares no
// models looks on the wire; a later read answers the same question exactly.
func (h *LLMHandler) writtenProviderResponse(ctx context.Context, provider llms.Provider) *agentcomposev2.LLMProvider {
	bindings, err := h.providers.ListLLMProviderModelConfigs(ctx)
	if err != nil {
		slog.Warn("llm connection model list is unavailable", "connection", provider.ID, "error", err)
		bindings = nil
	}
	target, _ := h.probeUpstream(ctx, provider, bindings)
	converted, err := providerToV2(provider, bindings, h.cachedCapabilities(target))
	if err == nil {
		return converted
	}
	slog.Warn("llm connection model list could not be reported", "connection", provider.ID, "error", err)
	// The model list is the only part of the conversion that carries an error, so
	// describing the connection without it cannot fail.
	summary, _ := providerToV2(provider, nil, h.cachedCapabilities(target))
	return summary
}

// probeUpstream runs the synchronous post-write protocol check, bounded by the
// configured probe timeout. A connection that declares models is probed with one
// of them; otherwise the probe names one the endpoint advertises. The bindings
// are the ones the response is built from, so a write reads the catalog once.
//
// A disabled connection is not probed: it serves nothing until it is enabled
// again, so the operator who just turned it off does not wait out a probe budget
// for it, and the startup sweep skips it for the same reason.
//
// It returns the connection and model the probe was aimed at, which is also the
// cache key the response reads its verdict under.
func (h *LLMHandler) probeUpstream(ctx context.Context, provider llms.Provider, bindings []llms.ProviderModelBinding) (llms.Provider, string) {
	target, model := h.probeTarget(ctx, provider, bindings)
	if h == nil || h.prober == nil || !provider.Enabled {
		return target, model
	}
	h.prober.ProbeConnection(ctx, target, model)
	return target, model
}

// probeTarget resolves the connection and model a probe of provider uses. The model
// is the one the startup sweep picks (llms.ProbeModelFor), so the write and the
// sweep cache their verdict under one endpoint and a capability read finds it.
//
// A catalog read that fails falls back to the model the connection declares: probing
// is advisory, so neither a committed write nor a response fails on it, and the
// fallback keeps the read and the write on the same endpoint.
func (h *LLMHandler) probeTarget(ctx context.Context, provider llms.Provider, bindings []llms.ProviderModelBinding) (llms.Provider, string) {
	model := ""
	if h != nil && h.providers != nil {
		defaultProvider, defaultModel, hasDefault, err := h.providers.DefaultLLMModelReference(ctx)
		if err != nil {
			slog.Warn("llm probe could not read the default model", "connection", provider.ID, "error", err)
		} else {
			model = llms.ProbeModelFor(provider.ID, bindings, defaultProvider, defaultModel, hasDefault)
		}
	}
	if model == "" {
		model = declaredProbeModel(bindings, provider.ID)
	}
	return llms.ProviderForModel(provider, bindings, model), model
}

// declaredProbeModel returns the first declared model id in stable order, or ""
// when the connection declares none. An unnamed model only costs the probe the
// endpoint's own model lookup, so a missing list still produces a usable probe.
func declaredProbeModel(bindings []llms.ProviderModelBinding, providerID string) string {
	model := ""
	for _, binding := range bindings {
		if binding.ProviderID != providerID {
			continue
		}
		if model == "" || binding.ModelID < model {
			model = binding.ModelID
		}
	}
	return model
}

// DeleteProvider removes API-owned configuration and its facade credentials.
func (h *LLMHandler) DeleteProvider(ctx context.Context, req *connect.Request[agentcomposev2.DeleteProviderRequest]) (*connect.Response[agentcomposev2.DeleteProviderResponse], error) {
	if err := h.providers.DeleteLLMProvider(ctx, req.Msg.GetId()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&agentcomposev2.DeleteProviderResponse{}), nil
}
