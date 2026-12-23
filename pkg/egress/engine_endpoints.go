package egress

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// EndpointPurpose identifies why the engine auto-allows an endpoint. The
// values are part of the audit surface, so they are stable strings.
type EndpointPurpose string

const (
	// PurposeLLMFacade is the runtime LLM facade the guest calls to reach a
	// model. Cutting it off under deny semantics makes the agent unable to
	// reason at all.
	PurposeLLMFacade EndpointPurpose = "llm-facade"
	// PurposeTelemetry is the OTLP endpoint the guest exports to. Cutting it
	// off under deny semantics silently removes observability and audit
	// evidence.
	PurposeTelemetry EndpointPurpose = "telemetry"
	// PurposeCapabilityProxy is the guest-reachable capability proxy the guest
	// calls for OctoBus capability gRPC. Cutting it off under deny semantics
	// silently removes the ability to use declared capsets.
	PurposeCapabilityProxy EndpointPurpose = "capability-proxy"
	// PurposePlatformResources is the platform runtime-resource/knowledge
	// archive origin the guest may download declared resources from. Cutting it
	// off under deny semantics breaks declared resources without any user rule
	// naming it.
	PurposePlatformResources EndpointPurpose = "platform-resources"
)

// Sources name where an engine-owned endpoint came from, so a report can point
// at the configuration that produced it.
const (
	SourceRuntimeBaseURL        = "runtime_base_url"
	SourceAgentTelemetryOTLPEnd = "agent_telemetry_otlp_endpoint"
	SourceCapabilityProxyTarget = "cap_grpc_target"
	SourceCapabilityGatewayAddr = "capability_gateway_addr"
)

// EngineEndpoint is one engine-owned endpoint the engine auto-allows once a
// sandbox declares deny semantics. It is engine-side data: a user cannot
// declare, remove, or override it.
type EngineEndpoint struct {
	Purpose  EndpointPurpose
	Endpoint Endpoint
	// Source names the configuration the endpoint was derived from.
	Source string
}

// Validate rejects an engine endpoint the policy could not act on. The engine
// builds these from its own configuration, so an invalid one is a programming
// error rather than user input.
func (e EngineEndpoint) Validate() error {
	switch e.Purpose {
	case PurposeLLMFacade, PurposeTelemetry, PurposeCapabilityProxy, PurposePlatformResources:
	default:
		return fmt.Errorf("engine endpoint purpose must be %q, %q, %q, or %q, got %q",
			PurposeLLMFacade, PurposeTelemetry, PurposeCapabilityProxy, PurposePlatformResources, e.Purpose)
	}
	if _, err := NewEndpoint(e.Endpoint.Host, e.Endpoint.Port, e.Endpoint.Protocol); err != nil {
		return fmt.Errorf("engine endpoint %s: %w", e.Purpose, err)
	}
	if strings.TrimSpace(e.Source) == "" {
		return fmt.Errorf("engine endpoint %s names no source", e.Purpose)
	}
	return nil
}

// EngineEndpointConfig names the daemon-supplied addresses the engine derives
// its own non-overridable endpoints from. An empty field contributes no
// endpoint, which is the correct behavior when that facility is not configured.
type EngineEndpointConfig struct {
	// RuntimeBaseURL is the guest-reachable runtime LLM facade base URL.
	RuntimeBaseURL string
	// TelemetryEndpoint is the guest-reachable OTLP endpoint.
	TelemetryEndpoint string
	// CapabilityProxyTarget is the guest-reachable capability proxy address,
	// either a bare host:port or an http(s) URL.
	CapabilityProxyTarget string
	// PlatformResourceBaseURL is the platform runtime-resource archive origin,
	// read from the daemon's stored capability gateway address.
	PlatformResourceBaseURL string
}

// EngineEndpoints derives the engine-owned endpoints from the addresses the
// daemon actually hands to a guest: the runtime LLM facade base URL, the OTLP
// telemetry endpoint, the capability proxy target (CAP_GRPC_TARGET), and the
// platform resource origin stored as the capability gateway address. An empty
// address contributes nothing, which is the correct behavior when that facility
// is not configured. It is pure so the auto-allow list can be tested without a
// live sandbox.
//
// The LLM facade and telemetry endpoints keep the scheme's protocol because the
// daemon configures the guest to address them that way and can inspect their
// traffic. The capability proxy and platform resource origin are reached over
// opaque guest transports (gRPC, arbitrary archive downloads) and the forward
// proxy classifies only ports 80 and 443 by scheme, so both endpoints cover the
// exact host and port for any protocol.
func EngineEndpoints(config EngineEndpointConfig) ([]EngineEndpoint, error) {
	endpoints := make([]EngineEndpoint, 0, 4)
	for _, declaration := range []struct {
		raw     string
		purpose EndpointPurpose
		source  string
		derive  func(string) (Endpoint, error)
	}{
		{raw: config.RuntimeBaseURL, purpose: PurposeLLMFacade, source: SourceRuntimeBaseURL, derive: EndpointFromURL},
		{raw: config.TelemetryEndpoint, purpose: PurposeTelemetry, source: SourceAgentTelemetryOTLPEnd, derive: EndpointFromURL},
		{raw: config.CapabilityProxyTarget, purpose: PurposeCapabilityProxy, source: SourceCapabilityProxyTarget, derive: capabilityProxyEndpoint},
		{raw: config.PlatformResourceBaseURL, purpose: PurposePlatformResources, source: SourceCapabilityGatewayAddr, derive: platformResourceEndpoint},
	} {
		raw := strings.TrimSpace(declaration.raw)
		if raw == "" {
			continue
		}
		endpoint, err := declaration.derive(raw)
		if err != nil {
			return nil, fmt.Errorf("derive %s endpoint from %s: %w", declaration.purpose, declaration.source, err)
		}
		candidate := EngineEndpoint{Purpose: declaration.purpose, Endpoint: endpoint, Source: declaration.source}
		if err := candidate.Validate(); err != nil {
			return nil, err
		}
		endpoints = append(endpoints, candidate)
	}
	return endpoints, nil
}

// capabilityProxyEndpoint derives the exact host and port of the guest-reachable
// capability proxy. CAP_GRPC_TARGET may be a bare host:port or an http(s) URL;
// a URL without an explicit port uses its scheme's default. The resulting
// endpoint matches any protocol over TCP because the guest connects with gRPC over an
// opaque proxy tunnel.
func capabilityProxyEndpoint(raw string) (Endpoint, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.Contains(trimmed, "://") {
		endpoint, err := EndpointFromURL(trimmed)
		if err != nil {
			return Endpoint{}, err
		}
		return NewEndpoint(endpoint.Host, endpoint.Port, ProtocolAny)
	}
	parsed, err := url.Parse("//" + trimmed)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return Endpoint{}, errors.New("address must be a bare host:port or an http(s) URL")
	}
	host := parsed.Hostname()
	if host == "" {
		return Endpoint{}, errors.New("address must name a host")
	}
	rawPort := parsed.Port()
	if rawPort == "" {
		return Endpoint{}, errors.New("bare host:port address must include a port")
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil {
		return Endpoint{}, errors.New("address port must be a number")
	}
	return NewEndpoint(host, port, ProtocolAny)
}

// platformResourceEndpoint derives the exact host and port of the platform
// runtime-resource origin from its http(s) URL. It covers any protocol over TCP on that
// endpoint because the guest may fetch resources with a client the proxy
// classifies as opaque TCP on a non-standard port.
func platformResourceEndpoint(raw string) (Endpoint, error) {
	endpoint, err := EndpointFromURL(raw)
	if err != nil {
		return Endpoint{}, err
	}
	return NewEndpoint(endpoint.Host, endpoint.Port, ProtocolAny)
}

// EngineAllowRules converts engine-owned endpoints into rules that precede
// every user rule, which is what makes them non-overridable: rules are
// first-match-wins, so no user declaration can deny them.
func EngineAllowRules(endpoints []EngineEndpoint) ([]Rule, error) {
	seen := make(map[string]struct{}, len(endpoints))
	rules := make([]Rule, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if err := endpoint.Validate(); err != nil {
			return nil, err
		}
		name := FormatEndpointPattern(endpoint.Endpoint.Host, endpoint.Endpoint.Port, endpoint.Endpoint.Protocol)
		if _, duplicate := seen[name]; duplicate {
			continue
		}
		seen[name] = struct{}{}
		rules = append(rules, Rule{
			ID:        "engine." + string(endpoint.Purpose),
			Match:     MatchEndpoint,
			Names:     []string{name},
			Action:    Allow,
			Transport: TransportTCP,
		})
	}
	return rules, nil
}
