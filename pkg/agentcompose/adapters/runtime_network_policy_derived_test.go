package adapters

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/egress"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

type stubCapabilityGatewayStore struct {
	settings domain.CapabilityGatewaySettings
	err      error
}

func (s stubCapabilityGatewayStore) GetCapabilityGateway(context.Context) (domain.CapabilityGatewaySettings, error) {
	if s.err != nil {
		return domain.CapabilityGatewaySettings{}, s.err
	}
	return s.settings, nil
}

func TestDriverSandboxNetworkPolicyAllowsEngineAndDerivedEndpointsUnderDenyAll(t *testing.T) {
	config := networkPolicyTestConfig()
	config.CapGRPCTarget = "agent-compose:7420"
	gateway := stubCapabilityGatewayStore{settings: domain.CapabilityGatewaySettings{Addr: "http://server:8080", Token: "token"}}
	resolver := stubNetworkDeclarationResolver{
		declaration: &egress.NetworkDeclaration{
			Default: egress.Deny,
			Deny: []egress.DenyEntry{{
				Host: "blocked-mcp.example", Port: 443, Protocol: egress.ProtocolAny,
			}},
		},
		derived: []egress.AllowEntry{
			{Host: "mcp.example", Port: 8443, Protocol: egress.ProtocolAny},
			{Host: "blocked-mcp.example", Port: 443, Protocol: egress.ProtocolAny},
		},
	}
	policies := driverSandboxNetworkPolicy{config: config, declarations: resolver, gateway: gateway}
	session := networkPolicyTestSession()
	ctx := context.Background()

	effective, err := policies.effectivePolicy(ctx, session)
	if err != nil {
		t.Fatalf("effectivePolicy returned error: %v", err)
	}
	tests := []struct {
		name       string
		endpoint   egress.Endpoint
		wantAction egress.Action
		wantRuleID string
	}{
		{name: "LLM facade", endpoint: egress.Endpoint{Host: "172.16.0.1", Port: 7410, Protocol: egress.ProtocolHTTP}, wantAction: egress.Allow, wantRuleID: "engine." + string(egress.PurposeLLMFacade)},
		{name: "telemetry", endpoint: egress.Endpoint{Host: "127.0.0.1", Port: 4318, Protocol: egress.ProtocolHTTP}, wantAction: egress.Allow, wantRuleID: "engine." + string(egress.PurposeTelemetry)},
		{name: "capability proxy target", endpoint: egress.Endpoint{Host: "agent-compose", Port: 7420, Protocol: egress.ProtocolTCP}, wantAction: egress.Allow, wantRuleID: "engine." + string(egress.PurposeCapabilityProxy)},
		{name: "platform resource origin", endpoint: egress.Endpoint{Host: "server", Port: 8080, Protocol: egress.ProtocolTCP}, wantAction: egress.Allow, wantRuleID: "engine." + string(egress.PurposePlatformResources)},
		{name: "derived remote MCP", endpoint: egress.Endpoint{Host: "mcp.example", Port: 8443, Protocol: egress.ProtocolTCP}, wantAction: egress.Allow, wantRuleID: egress.DerivedAllowRuleID},
		{name: "explicit deny beats derived", endpoint: egress.Endpoint{Host: "blocked-mcp.example", Port: 443, Protocol: egress.ProtocolHTTPS}, wantAction: egress.Deny, wantRuleID: "network.deny"},
		{name: "undeclared destination", endpoint: egress.Endpoint{Host: "other.example", Port: 443, Protocol: egress.ProtocolHTTPS}, wantAction: egress.Deny},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := egress.Decide(effective, egress.NetworkRequest("sandbox-1", test.endpoint))
			if got.Action != test.wantAction || got.RuleID != test.wantRuleID {
				t.Fatalf("decision = %+v, want action=%q rule=%q", got, test.wantAction, test.wantRuleID)
			}
		})
	}

	driverPolicy, _, err := policies.resolve(ctx, session)
	if err != nil {
		t.Fatalf("resolve returned error: %v", err)
	}
	if driverPolicy == nil {
		t.Fatal("resolve returned a nil driver policy")
	}
	if len(driverPolicy.EngineEndpoints) != 4 {
		t.Fatalf("driver engine endpoints = %+v, want facade, telemetry, capability proxy, and platform resources", driverPolicy.EngineEndpoints)
	}
	if !containsAllowEndpoint(driverPolicy.Allow, "mcp.example:8443", egress.ProtocolAny) {
		t.Fatalf("driver allow entries = %+v, want the derived remote MCP destination", driverPolicy.Allow)
	}
	if got, err := driverpkg.DecideSandboxNetworkEgress(*driverPolicy, egress.Endpoint{Host: "mcp.example", Port: 8443, Protocol: egress.ProtocolTCP}); err != nil || !got.Allowed() {
		t.Fatalf("driver decision for derived remote MCP = %+v, %v; want allowed", got, err)
	}
	if got, err := driverpkg.DecideSandboxNetworkEgress(*driverPolicy, egress.Endpoint{Host: "blocked-mcp.example", Port: 443, Protocol: egress.ProtocolHTTPS}); err != nil || got.Allowed() {
		t.Fatalf("driver decision for explicitly denied derived destination = %+v, %v; want denied", got, err)
	}
	if got, err := driverpkg.DecideSandboxNetworkEgress(*driverPolicy, egress.Endpoint{Host: "agent-compose", Port: 7420, Protocol: egress.ProtocolTCP}); err != nil || !got.Allowed() {
		t.Fatalf("driver decision for capability proxy = %+v, %v; want allowed", got, err)
	}
	if got, err := driverpkg.DecideSandboxNetworkEgress(*driverPolicy, egress.Endpoint{Host: "server", Port: 8080, Protocol: egress.ProtocolHTTP}); err != nil || !got.Allowed() {
		t.Fatalf("driver decision for platform resources = %+v, %v; want allowed", got, err)
	}
}

func containsAllowEndpoint(entries []egress.AllowEntry, hostPort string, protocol egress.Protocol) bool {
	for _, entry := range entries {
		if entry.Host+":"+strconv.Itoa(entry.Port) == hostPort && entry.Protocol == protocol {
			return true
		}
	}
	return false
}

func TestDriverSandboxNetworkPolicyGlobalDenyAllAllowsDerivedRemoteMCP(t *testing.T) {
	config := networkPolicyTestConfig()
	config.GlobalNetworkPolicy = &egress.NetworkDeclaration{
		Default: egress.Deny,
		Deny:    []egress.DenyEntry{{Host: "blocked-mcp.example", Port: 443, Protocol: egress.ProtocolAny}},
	}
	session := networkPolicyTestSession()
	for name, declaration := range map[string]*egress.NetworkDeclaration{
		"agent undeclared": nil,
		"agent allow-all":  {Default: egress.Allow},
	} {
		t.Run(name, func(t *testing.T) {
			resolver := stubNetworkDeclarationResolver{
				declaration: declaration,
				derived: []egress.AllowEntry{
					{Host: "mcp.example", Port: 443, Protocol: egress.ProtocolAny},
					{Host: "blocked-mcp.example", Port: 443, Protocol: egress.ProtocolAny},
				},
			}
			policies := driverSandboxNetworkPolicy{config: config, declarations: resolver}
			effective, err := policies.effectivePolicy(context.Background(), session)
			if err != nil {
				t.Fatalf("effectivePolicy returned error: %v", err)
			}
			if got := egress.Decide(effective, egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "mcp.example", Port: 443, Protocol: egress.ProtocolHTTPS})); !got.Allowed() || got.RuleID != egress.DerivedAllowRuleID {
				t.Fatalf("derived remote MCP decision = %+v, want allow by %s under global deny-all", got, egress.DerivedAllowRuleID)
			}
			if got := egress.Decide(effective, egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "blocked-mcp.example", Port: 443, Protocol: egress.ProtocolHTTPS})); got.Allowed() {
				t.Fatalf("explicit global deny decision = %+v, want deny over the derived allowance", got)
			}
			if got := egress.Decide(effective, egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "other.example", Port: 443, Protocol: egress.ProtocolHTTPS})); got.Allowed() {
				t.Fatalf("other destination decision = %+v, want global deny-all to hold", got)
			}
		})
	}
}

func TestDriverSandboxNetworkPolicyDerivedFailureFailsClosedOnlyWhenRestricting(t *testing.T) {
	failure := errors.New(`remote MCP server "docs": url is empty`)
	tests := []struct {
		name        string
		config      func() *appconfig.Config
		declaration *egress.NetworkDeclaration
		wantErr     bool
	}{
		{
			name:        "restricting agent declaration",
			config:      func() *appconfig.Config { return networkPolicyTestConfig() },
			declaration: &egress.NetworkDeclaration{Default: egress.Deny},
			wantErr:     true,
		},
		{
			name: "global deny-all with agent undeclared",
			config: func() *appconfig.Config {
				c := networkPolicyTestConfig()
				c.GlobalNetworkPolicy = &egress.NetworkDeclaration{Default: egress.Deny}
				return c
			},
			wantErr: true,
		},
		{
			name: "enforce mode without declaration",
			config: func() *appconfig.Config {
				c := networkPolicyTestConfig()
				c.SandboxInitEgress = "enforce"
				return c
			},
			wantErr: true,
		},
		{
			name:        "permissive agent declaration keeps legacy behavior",
			config:      func() *appconfig.Config { return networkPolicyTestConfig() },
			declaration: &egress.NetworkDeclaration{Default: egress.Allow},
			wantErr:     false,
		},
		{
			name:        "undeclared agent with no daemon policy keeps legacy behavior",
			config:      func() *appconfig.Config { return networkPolicyTestConfig() },
			declaration: nil,
			wantErr:     false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolver := stubNetworkDeclarationResolver{declaration: test.declaration, derivedErr: failure}
			policies := driverSandboxNetworkPolicy{config: test.config(), declarations: resolver}
			effective, err := policies.effectivePolicy(context.Background(), networkPolicyTestSession())
			if test.wantErr {
				if err == nil {
					t.Fatalf("effectivePolicy() = %+v, want the derivation failure", effective)
				}
				if !strings.Contains(err.Error(), "url is empty") {
					t.Fatalf("error = %v, want the derivation failure preserved", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("effectivePolicy returned error: %v", err)
			}
			// Unrestricted behavior is unchanged: undeclared or permissive
			// policies still allow anything without needing the derived layer.
			got := egress.Decide(effective, egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "anything.example", Port: 443, Protocol: egress.ProtocolHTTPS}))
			if !got.Allowed() {
				t.Fatalf("permissive policy denied a destination: %+v", got)
			}
		})
	}
}

func TestDriverSandboxNetworkPolicyGatewayFailuresFailClosed(t *testing.T) {
	baseDeclaration := &egress.NetworkDeclaration{Default: egress.Deny}
	tests := []struct {
		name       string
		configure  func(*appconfig.Config)
		gateway    CapabilityGatewayStore
		wantErr    string
		wantEngine int
	}{
		{
			name:      "gateway store read error",
			configure: func(*appconfig.Config) {},
			gateway:   stubCapabilityGatewayStore{err: errors.New("store unavailable")},
			wantErr:   "read capability gateway settings",
		},
		{
			name:      "invalid stored gateway address",
			configure: func(*appconfig.Config) {},
			gateway:   stubCapabilityGatewayStore{settings: domain.CapabilityGatewaySettings{Addr: "not-a-url"}},
			wantErr:   "platform-resources",
		},
		{
			name:      "invalid capability proxy target",
			configure: func(c *appconfig.Config) { c.CapGRPCTarget = "missing-port" },
			gateway:   stubCapabilityGatewayStore{},
			wantErr:   "capability-proxy",
		},
		{
			name:       "empty gateway address contributes no platform endpoint",
			configure:  func(c *appconfig.Config) { c.CapGRPCTarget = "agent-compose:7420" },
			gateway:    stubCapabilityGatewayStore{settings: domain.CapabilityGatewaySettings{Addr: "  "}},
			wantEngine: 3,
		},
		{
			name:       "nil gateway contributes no platform endpoint",
			configure:  func(c *appconfig.Config) { c.CapGRPCTarget = "agent-compose:7420" },
			gateway:    nil,
			wantEngine: 3,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := networkPolicyTestConfig()
			test.configure(config)
			policies := driverSandboxNetworkPolicy{
				config:       config,
				declarations: stubNetworkDeclarationResolver{declaration: baseDeclaration},
				gateway:      test.gateway,
			}
			declaration, engineEndpoints, err := policies.inputs(context.Background(), networkPolicyTestSession())
			if test.wantErr != "" {
				if err == nil {
					t.Fatalf("inputs() = %+v/%+v, want error containing %q", declaration, engineEndpoints, test.wantErr)
				}
				if !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("inputs() error = %v, want it to contain %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("inputs() error = %v", err)
			}
			if len(engineEndpoints) != test.wantEngine {
				t.Fatalf("engine endpoints = %+v, want %d", engineEndpoints, test.wantEngine)
			}
			for _, endpoint := range engineEndpoints {
				if endpoint.Purpose == egress.PurposePlatformResources {
					t.Fatalf("engine endpoints = %+v, want no platform endpoint for an empty address", engineEndpoints)
				}
			}
		})
	}
}

func TestSandboxEgressProxyPolicyUsesStoredPlatformAndDerivedAllowances(t *testing.T) {
	config := networkPolicyTestConfig()
	config.CapGRPCTarget = "agent-compose:7420"
	session := networkPolicyTestSession()
	resolver := stubNetworkDeclarationResolver{
		declaration: &egress.NetworkDeclaration{Default: egress.Deny},
		derived:     []egress.AllowEntry{{Host: "mcp.example", Port: 443, Protocol: egress.ProtocolAny}},
	}
	gateway := stubCapabilityGatewayStore{settings: domain.CapabilityGatewaySettings{Addr: "http://server:8080"}}
	mediation := NewSandboxEgressProxy(config, newEgressProxyTestStore(), egressProxyTestSandboxes{session: session}, resolver, gateway)

	policy, err := mediation.EgressProxyPolicy(context.Background(), "sandbox-1")
	if err != nil {
		t.Fatalf("EgressProxyPolicy returned error: %v", err)
	}
	for _, endpoint := range []egress.Endpoint{
		{Host: "agent-compose", Port: 7420, Protocol: egress.ProtocolTCP},
		{Host: "server", Port: 8080, Protocol: egress.ProtocolTCP},
		{Host: "mcp.example", Port: 443, Protocol: egress.ProtocolHTTPS},
	} {
		if got := egress.Decide(policy, egress.NetworkRequest("sandbox-1", endpoint)); !got.Allowed() {
			t.Fatalf("proxied decision for %s = %+v, want allowed", endpoint.Name(), got)
		}
	}
	if got := egress.Decide(policy, egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "other.example", Port: 443, Protocol: egress.ProtocolHTTPS})); got.Allowed() {
		t.Fatalf("proxied decision for undeclared destination = %+v, want denied", got)
	}

	failing := NewSandboxEgressProxy(config, newEgressProxyTestStore(), egressProxyTestSandboxes{session: session}, resolver, stubCapabilityGatewayStore{err: errors.New("store unavailable")})
	if _, err := failing.EgressProxyPolicy(context.Background(), "sandbox-1"); err == nil {
		t.Fatal("EgressProxyPolicy() succeeded despite the capability gateway read failure")
	}
}

func TestNewRuntimeProviderCarriesCapabilityGatewayToPolicySeam(t *testing.T) {
	missingRoot := filepath.Join(t.TempDir(), "intentionally-missing")
	config := &appconfig.Config{
		RuntimeDriver:       driverpkg.RuntimeDriverDocker,
		BoxliteHome:         filepath.Join(missingRoot, "boxlite-home"),
		BoxliteRuntimeDir:   filepath.Join(missingRoot, "boxlite-runtime"),
		MicrosandboxHome:    filepath.Join(missingRoot, "microsandbox-home"),
		MicrosandboxMSBPath: filepath.Join(missingRoot, "bin", "msb"),
		MicrosandboxLibPath: filepath.Join(missingRoot, "lib", "libmicrosandbox_go_ffi.so"),
	}
	gateway := stubCapabilityGatewayStore{settings: domain.CapabilityGatewaySettings{Addr: "http://server:8080"}}
	provider, err := NewRuntimeProvider(config, nil, nil, WithCapabilityGatewayStore(gateway))
	if err != nil {
		t.Fatalf("NewRuntimeProvider returned error: %v", err)
	}
	resolved, ok := provider.(*runtimeProvider)
	if !ok {
		t.Fatalf("NewRuntimeProvider() = %T, want *runtimeProvider", provider)
	}
	adapter, ok := resolved.runtimes[driverpkg.RuntimeDriverDocker].(driverRuntimeAdapter)
	if !ok {
		t.Fatalf("docker runtime = %T, want driverRuntimeAdapter", resolved.runtimes[driverpkg.RuntimeDriverDocker])
	}
	if adapter.networkPolicies.gateway == nil {
		t.Fatal("runtime provider did not carry the capability gateway into the network policy seam")
	}
	if resolved.egressProxy.networkPolicies.gateway == nil {
		t.Fatal("runtime provider did not carry the capability gateway into the egress proxy policy seam")
	}
}
