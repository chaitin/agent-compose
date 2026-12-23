package egress

import (
	"errors"
	"strings"
	"testing"
)

func TestAssembleEffectiveNetworkDeclarationSkipsDerivationUnlessRestricting(t *testing.T) {
	calls := 0
	derive := func() ([]AllowEntry, error) {
		calls++
		return nil, errors.New("should not be derived")
	}
	if got, err := AssembleEffectiveNetworkDeclaration(nil, nil, derive, false); err != nil || got != nil {
		t.Fatalf("AssembleEffectiveNetworkDeclaration(no policy) = %+v, %v; want nil, nil", got, err)
	}
	permissive := &NetworkDeclaration{Default: Allow}
	got, err := AssembleEffectiveNetworkDeclaration(nil, permissive, derive, false)
	if err != nil {
		t.Fatalf("AssembleEffectiveNetworkDeclaration(permissive) error = %v", err)
	}
	if got == nil || got.Default != Allow || len(got.DerivedAllow) != 0 {
		t.Fatalf("AssembleEffectiveNetworkDeclaration(permissive) = %+v, want the permissive declaration without derived entries", got)
	}
	if calls != 0 {
		t.Fatalf("derive called %d times for a non-restricting policy, want 0", calls)
	}
}

func TestAssembleEffectiveNetworkDeclarationFailsClosedOnDerivationError(t *testing.T) {
	failure := errors.New(`remote MCP server "docs": url is empty`)
	_, err := AssembleEffectiveNetworkDeclaration(
		nil,
		&NetworkDeclaration{Default: Deny},
		func() ([]AllowEntry, error) { return nil, failure },
		false,
	)
	if err == nil || !strings.Contains(err.Error(), "url is empty") {
		t.Fatalf("AssembleEffectiveNetworkDeclaration() error = %v, want the derivation failure", err)
	}
}

func TestAssembleEffectiveNetworkDeclarationAppliesDefaultDenyAndDerivedLayer(t *testing.T) {
	got, err := AssembleEffectiveNetworkDeclaration(
		nil,
		nil,
		func() ([]AllowEntry, error) {
			return []AllowEntry{{Host: "mcp.example", Port: 443, Protocol: ProtocolAny}}, nil
		},
		true,
	)
	if err != nil {
		t.Fatalf("AssembleEffectiveNetworkDeclaration() error = %v", err)
	}
	if got == nil || got.Default != Deny || len(got.DerivedAllow) != 1 {
		t.Fatalf("AssembleEffectiveNetworkDeclaration() = %+v, want default deny with the derived allowance", got)
	}
	policy, err := EffectiveNetworkPolicy(got, nil)
	if err != nil {
		t.Fatalf("EffectiveNetworkPolicy() error = %v", err)
	}
	if decision := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "mcp.example", Port: 443, Protocol: ProtocolHTTPS})); !decision.Allowed() || decision.RuleID != DerivedAllowRuleID {
		t.Fatalf("derived decision = %+v, want an allow by %s", decision, DerivedAllowRuleID)
	}
	if decision := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "other.example", Port: 443, Protocol: ProtocolHTTPS})); decision.Allowed() {
		t.Fatalf("undeclared destination decision = %+v, want denied", decision)
	}
}

func TestCompileNetworkPolicyEngineEndpointsBeatingDenials(t *testing.T) {
	capEndpoint, err := NewEndpoint("agent-compose", 7420, ProtocolAny)
	if err != nil {
		t.Fatal(err)
	}
	platformEndpoint, err := NewEndpoint("server", 8080, ProtocolAny)
	if err != nil {
		t.Fatal(err)
	}
	engine := []EngineEndpoint{
		{Purpose: PurposeCapabilityProxy, Endpoint: capEndpoint, Source: SourceCapabilityProxyTarget},
		{Purpose: PurposePlatformResources, Endpoint: platformEndpoint, Source: SourceCapabilityGatewayAddr},
	}
	declaration := NetworkDeclaration{
		Default: Deny,
		Deny: []DenyEntry{
			{Host: "agent-compose", Port: 7420, Protocol: ProtocolAny},
			{Host: "server", Port: 8080, Protocol: ProtocolAny},
		},
	}
	policy, err := CompileNetworkPolicy(declaration, engine)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy returned error: %v", err)
	}
	for purpose, endpoint := range map[EndpointPurpose]Endpoint{
		PurposeCapabilityProxy:   capEndpoint,
		PurposePlatformResources: platformEndpoint,
	} {
		got := Decide(policy, NetworkRequest("sandbox-1", endpoint))
		if !got.Allowed() || got.RuleID != "engine."+string(purpose) {
			t.Fatalf("%s decision = %+v, want an allow by engine.%s ahead of the denial", purpose, got, purpose)
		}
	}
}

func TestCompileNetworkPolicyDerivedAllowLayerOrdering(t *testing.T) {
	facade, err := NewEndpoint("facade.internal", 7410, ProtocolHTTP)
	if err != nil {
		t.Fatal(err)
	}
	engine := []EngineEndpoint{{Purpose: PurposeLLMFacade, Endpoint: facade, Source: SourceRuntimeBaseURL}}
	declaration := NetworkDeclaration{
		Default: Deny,
		Allow: []AllowEntry{
			{Host: "declared.example", Port: 443, Protocol: ProtocolAny},
		},
		Deny: []DenyEntry{
			{Host: "denied-mcp.example", Port: 443, Protocol: ProtocolAny},
			{Host: "facade.internal", Port: 7410, Protocol: ProtocolAny},
		},
		DerivedAllow: []AllowEntry{
			{Host: "mcp.example", Port: 443, Protocol: ProtocolAny},
			{Host: "denied-mcp.example", Port: 443, Protocol: ProtocolAny},
			{Host: "declared.example", Port: 443, Protocol: ProtocolAny},
			{Host: "facade.internal", Port: 7410, Protocol: ProtocolAny},
		},
	}
	policy, err := CompileNetworkPolicy(declaration, engine)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy returned error: %v", err)
	}
	tests := []struct {
		name       string
		endpoint   Endpoint
		wantAction Action
		wantRuleID string
	}{
		{name: "declared allowance", endpoint: Endpoint{Host: "declared.example", Port: 443, Protocol: ProtocolHTTPS}, wantAction: Allow, wantRuleID: "network.allow"},
		{name: "derived allowance", endpoint: Endpoint{Host: "mcp.example", Port: 443, Protocol: ProtocolHTTPS}, wantAction: Allow, wantRuleID: DerivedAllowRuleID},
		{name: "explicit denial beats derived allowance", endpoint: Endpoint{Host: "denied-mcp.example", Port: 443, Protocol: ProtocolHTTPS}, wantAction: Deny, wantRuleID: "network.deny"},
		{name: "engine endpoint beats explicit denial and derived allowance", endpoint: facade, wantAction: Allow, wantRuleID: "engine." + string(PurposeLLMFacade)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := Decide(policy, NetworkRequest("sandbox-1", test.endpoint))
			if got.Action != test.wantAction || got.RuleID != test.wantRuleID {
				t.Fatalf("decision = %+v, want action=%q rule=%q", got, test.wantAction, test.wantRuleID)
			}
		})
	}
	// A derived allowance that duplicates a declared one does not produce a
	// second rule: the declared rule is the one that decides it. The entry that
	// names an engine endpoint remains a derived rule after the engine rule,
	// which wins first.
	derivedRules := 0
	for _, rule := range policy.Rules() {
		if rule.ID == DerivedAllowRuleID {
			derivedRules++
		}
	}
	if derivedRules != 3 {
		t.Fatalf("derived rules = %d, want the three non-duplicate derived entries", derivedRules)
	}
}

func TestCompileNetworkPolicyIgnoresDerivedAllowancesWhenPermissive(t *testing.T) {
	declaration := NetworkDeclaration{
		Default:      Allow,
		DerivedAllow: []AllowEntry{{Host: "mcp.example", Port: 443, Protocol: ProtocolAny}},
	}
	policy, err := CompileNetworkPolicy(declaration, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy returned error: %v", err)
	}
	got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "mcp.example", Port: 443, Protocol: ProtocolHTTPS}))
	if !got.Allowed() || got.RuleID != "" {
		t.Fatalf("decision = %+v, want the allow default rather than a derived rule under a permissive policy", got)
	}
	report, err := ReportNetworkPolicy(&declaration, nil)
	if err != nil {
		t.Fatalf("ReportNetworkPolicy returned error: %v", err)
	}
	if len(report.Allow) != 0 {
		t.Fatalf("report allowances = %+v, want none for a permissive declaration", report.Allow)
	}
}

func TestReportNetworkPolicyIncludesDerivedAllowancesAndEngineSources(t *testing.T) {
	engine, err := EngineEndpoints(EngineEndpointConfig{
		CapabilityProxyTarget:   "agent-compose:7420",
		PlatformResourceBaseURL: "http://server:8080",
	})
	if err != nil {
		t.Fatalf("EngineEndpoints returned error: %v", err)
	}
	declaration := &NetworkDeclaration{
		Default: Deny,
		Allow:   []AllowEntry{{Host: "declared.example", Port: 443, Protocol: ProtocolAny}},
		DerivedAllow: []AllowEntry{
			{Host: "mcp.example", Port: 8443, Protocol: ProtocolAny},
			{Host: "declared.example", Port: 443, Protocol: ProtocolAny},
		},
	}
	report, err := ReportNetworkPolicy(declaration, engine)
	if err != nil {
		t.Fatalf("ReportNetworkPolicy returned error: %v", err)
	}
	if len(report.Allow) != 2 {
		t.Fatalf("report allowances = %+v, want declared plus one unique derived entry", report.Allow)
	}
	if report.Allow[0].Endpoint != "declared.example:443/*" || report.Allow[1].Endpoint != "mcp.example:8443/*" {
		t.Fatalf("report allowances = %+v, want declared then derived", report.Allow)
	}
	if len(report.EngineAutoAllowed) != 2 {
		t.Fatalf("engine auto-allowed = %+v, want the capability proxy and platform resource endpoints", report.EngineAutoAllowed)
	}
	purposes := map[EndpointPurpose]bool{}
	for _, endpoint := range report.EngineAutoAllowed {
		purposes[endpoint.Purpose] = true
	}
	if !purposes[PurposeCapabilityProxy] || !purposes[PurposePlatformResources] {
		t.Fatalf("engine auto-allowed purposes = %+v, want capability proxy and platform resources", purposes)
	}
}

func TestLayerNetworkDeclarationsCarriesDerivedAllowancesPastOuterBound(t *testing.T) {
	outer := &NetworkDeclaration{
		Default: Deny,
		Allow:   []AllowEntry{{Host: "api.example", Port: 443, Protocol: ProtocolAny}},
		Deny:    []DenyEntry{{Host: "blocked-mcp.example", Port: 443, Protocol: ProtocolAny}},
	}
	inner := &NetworkDeclaration{
		Default: Deny,
		Allow:   []AllowEntry{{Host: "api.example", Port: 443, Protocol: ProtocolAny}},
		DerivedAllow: []AllowEntry{
			{Host: "mcp.example", Port: 8443, Protocol: ProtocolAny},
			{Host: "blocked-mcp.example", Port: 443, Protocol: ProtocolAny},
		},
	}
	layered, err := LayerNetworkDeclarations(outer, inner)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations returned error: %v", err)
	}
	if len(layered.Allow) != 1 || layered.Allow[0].Host != "api.example" {
		t.Fatalf("layered allow = %+v, want only the daemon-bounded declared allowance", layered.Allow)
	}
	if len(layered.DerivedAllow) != 2 {
		t.Fatalf("layered derived = %+v, want the carried derived layer", layered.DerivedAllow)
	}
	policy, err := CompileNetworkPolicy(*layered, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy returned error: %v", err)
	}
	// The derived destination is outside the daemon allowlist, yet it is
	// engine-derived and never subject to the daemon outer bound.
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "mcp.example", Port: 8443, Protocol: ProtocolHTTPS})); !got.Allowed() || got.RuleID != DerivedAllowRuleID {
		t.Fatalf("derived destination decision = %+v, want an allow by %s", got, DerivedAllowRuleID)
	}
	// An explicit daemon denial still wins over the derived allowance.
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "blocked-mcp.example", Port: 443, Protocol: ProtocolHTTPS})); got.Allowed() {
		t.Fatalf("explicitly denied derived destination = %+v, want deny", got)
	}
}

func TestNetworkDeclarationValidateDerivedAllowances(t *testing.T) {
	tests := []struct {
		name string
		host string
	}{
		{name: "empty host", host: ""},
		{name: "wildcard host", host: "*.*.*"},
		{name: "partial wildcard host", host: "*.example.com"},
		{name: "wildcard address label", host: "10.0.*.1"},
		{name: "cidr host", host: "10.0.0.0/8"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			declaration := NetworkDeclaration{
				Default:      Deny,
				DerivedAllow: []AllowEntry{{Host: test.host, Port: 443, Protocol: ProtocolAny}},
			}
			if err := declaration.Validate(); err == nil {
				t.Fatalf("Validate accepted derived allowance host %q", test.host)
			}
			if _, err := CompileNetworkPolicy(declaration, nil); err == nil {
				t.Fatalf("CompileNetworkPolicy accepted derived allowance host %q", test.host)
			}
		})
	}
	exact := NetworkDeclaration{
		Default:      Deny,
		DerivedAllow: []AllowEntry{{Host: "mcp.example", Port: 443, Protocol: ProtocolAny}},
	}
	if err := exact.Validate(); err != nil {
		t.Fatalf("Validate rejected an exact derived allowance: %v", err)
	}
}
