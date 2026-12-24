package egress

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseTransport(t *testing.T) {
	tests := []struct {
		raw     string
		want    Transport
		wantErr bool
	}{
		{raw: "", want: TransportTCP},
		{raw: "tcp", want: TransportTCP},
		{raw: " TCP ", want: TransportTCP},
		{raw: "udp", want: TransportUDP},
		{raw: "UDP", want: TransportUDP},
		{raw: "any", want: TransportAny},
		{raw: " Any ", want: TransportAny},
		{raw: "sctp", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.raw, func(t *testing.T) {
			got, err := ParseTransport(test.raw)
			if test.wantErr {
				if err == nil || !strings.Contains(err.Error(), "transport must be one of") {
					t.Fatalf("ParseTransport(%q) error = %v, want a validation error", test.raw, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseTransport(%q) error = %v", test.raw, err)
			}
			if got != test.want {
				t.Fatalf("ParseTransport(%q) = %q, want %q", test.raw, got, test.want)
			}
		})
	}
}

func TestTransportForProtocol(t *testing.T) {
	for protocol, want := range map[Protocol]Transport{
		ProtocolHTTP:  TransportTCP,
		ProtocolHTTPS: TransportTCP,
		ProtocolTCP:   TransportTCP,
		ProtocolAny:   TransportTCP,
		ProtocolUDP:   TransportUDP,
	} {
		if got := TransportForProtocol(protocol); got != want {
			t.Fatalf("TransportForProtocol(%q) = %q, want %q", protocol, got, want)
		}
	}
}

func TestTransportHeaderConstants(t *testing.T) {
	if TransportHeader != "X-Agent-Compose-Transport" {
		t.Fatalf("TransportHeader = %q, want the negotiated request header", TransportHeader)
	}
	if TransportHeaderUDP != "udp" {
		t.Fatalf("TransportHeaderUDP = %q, want udp", TransportHeaderUDP)
	}
}

func TestNetworkDeclarationValidatesTransport(t *testing.T) {
	base := func(entry AllowEntry) NetworkDeclaration {
		return NetworkDeclaration{Default: Deny, Allow: []AllowEntry{entry}}
	}
	invalidAllow := []NetworkDeclaration{
		base(AllowEntry{Host: "api.example.com", Port: 443, Transport: "sctp"}),
		{Default: Deny, Deny: []DenyEntry{{Host: "api.example.com", Port: 443, Transport: "sctp"}}},
		base(AllowEntry{Host: "dns.example.com", Port: 53, Transport: TransportUDP, L7: L7Constraint{Methods: []string{"GET"}}}),
		base(AllowEntry{Host: "dns.example.com", Port: 53, Transport: TransportUDP, L7: L7Constraint{Paths: []string{"/v1/*"}}}),
		base(AllowEntry{Host: "dns.example.com", Port: 53, Transport: TransportUDP, InjectHeaders: map[string]string{"Authorization": "Bearer ${TOKEN}"}}),
		base(AllowEntry{Host: "dns.example.com", Port: 53, Transport: TransportAny, L7: L7Constraint{Methods: []string{"GET"}}}),
		base(AllowEntry{Host: "dns.example.com", Port: 53, Transport: TransportAny, L7: L7Constraint{Paths: []string{"/v1/*"}}}),
		base(AllowEntry{Host: "dns.example.com", Port: 53, Transport: TransportAny, InjectHeaders: map[string]string{"Authorization": "Bearer ${TOKEN}"}}),
	}
	for index, declaration := range invalidAllow {
		if err := declaration.Validate(); err == nil {
			t.Fatalf("invalid declaration %d was accepted: %+v", index, declaration)
		}
		if _, err := CompileNetworkPolicy(declaration, nil); err == nil {
			t.Fatalf("CompileNetworkPolicy accepted invalid declaration %d: %+v", index, declaration)
		}
	}

	valid := []NetworkDeclaration{
		base(AllowEntry{Host: "dns.example.com", Port: 53, Transport: TransportUDP}),
		base(AllowEntry{Host: "dns.example.com", Port: 53, Transport: TransportUDP, AllowedIPs: []string{"198.51.100.7"}, Binaries: []string{"/usr/bin/dig"}}),
		base(AllowEntry{Host: "dns.example.com", Port: 53, Transport: TransportAny}),
		{Default: Deny, Deny: []DenyEntry{{Host: "dns.example.com", Port: 53, Transport: TransportUDP}}},
		{Default: Deny, Deny: []DenyEntry{{Host: "dns.example.com", Port: 53, Transport: TransportAny}}},
		base(AllowEntry{Host: "api.example.com", Port: 443, L7: L7Constraint{Methods: []string{"GET"}}}),
		base(AllowEntry{Host: "api.example.com", Port: 443, Transport: TransportTCP, L7: L7Constraint{Methods: []string{"GET"}}}),
	}
	for index, declaration := range valid {
		if err := declaration.Validate(); err != nil {
			t.Fatalf("valid declaration %d was rejected: %v", index, err)
		}
	}
}

func TestCompileNetworkPolicyMatchesTransport(t *testing.T) {
	declaration := NetworkDeclaration{
		Default: Deny,
		Allow: []AllowEntry{
			{Host: "tcp.example.com", Port: 443, Protocol: ProtocolAny},
			{Host: "udp.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP},
			{Host: "any.example.com", Port: 8080, Protocol: ProtocolAny, Transport: TransportAny},
		},
	}
	policy, err := CompileNetworkPolicy(declaration, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	rules := policy.Rules()
	if len(rules) != 3 {
		t.Fatalf("rules = %+v, want three allowances", rules)
	}
	if rules[0].Transport != TransportTCP || rules[1].Transport != TransportUDP || rules[2].Transport != TransportAny {
		t.Fatalf("rule transports = %q, %q, %q, want tcp, udp, any", rules[0].Transport, rules[1].Transport, rules[2].Transport)
	}

	tests := []struct {
		name        string
		request     Request
		wantAllowed bool
	}{
		{
			name:        "HTTP counts as TCP and matches the default-traffic allowance",
			request:     NetworkRequest("sandbox-1", Endpoint{Host: "tcp.example.com", Port: 443, Protocol: ProtocolHTTP}),
			wantAllowed: true,
		},
		{
			name:        "HTTPS counts as TCP and matches the default-traffic allowance",
			request:     NetworkRequest("sandbox-1", Endpoint{Host: "tcp.example.com", Port: 443, Protocol: ProtocolHTTPS}),
			wantAllowed: true,
		},
		{
			name:        "opaque TCP counts as TCP and matches the default-traffic allowance",
			request:     NetworkRequest("sandbox-1", Endpoint{Host: "tcp.example.com", Port: 443, Protocol: ProtocolTCP}),
			wantAllowed: true,
		},
		{
			name:        "unlabeled protocol counts as TCP for an existing allowance",
			request:     NetworkRequest("sandbox-1", Endpoint{Host: "tcp.example.com", Port: 443, Protocol: ProtocolAny}),
			wantAllowed: true,
		},
		{
			name:        "a UDP request is not allowed by a TCP-default allowance",
			request:     NetworkRequest("sandbox-1", Endpoint{Host: "tcp.example.com", Port: 443, Protocol: ProtocolUDP}),
			wantAllowed: false,
		},
		{
			name:        "a UDP allowance matches a UDP request",
			request:     NetworkRequest("sandbox-1", Endpoint{Host: "udp.example.com", Port: 53, Protocol: ProtocolUDP}),
			wantAllowed: true,
		},
		{
			name:        "a UDP allowance does not match a TCP request",
			request:     NetworkRequest("sandbox-1", Endpoint{Host: "udp.example.com", Port: 53, Protocol: ProtocolTCP}),
			wantAllowed: false,
		},
		{
			name:        "an any allowance matches a TCP request",
			request:     NetworkRequest("sandbox-1", Endpoint{Host: "any.example.com", Port: 8080, Protocol: ProtocolTCP}),
			wantAllowed: true,
		},
		{
			name:        "an any allowance matches a UDP request",
			request:     NetworkRequest("sandbox-1", Endpoint{Host: "any.example.com", Port: 8080, Protocol: ProtocolUDP}),
			wantAllowed: true,
		},
		{
			name: "an explicit request transport overrides the name protocol",
			request: Request{
				Kind:      KindNetworkEndpoint,
				Name:      "udp.example.com:53/tcp",
				Transport: TransportUDP,
			},
			wantAllowed: true,
		},
		{
			name: "an explicit UDP request transport does not match a TCP allowance",
			request: Request{
				Kind:      KindNetworkEndpoint,
				Name:      "tcp.example.com:443/https",
				Transport: TransportUDP,
			},
			wantAllowed: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := Decide(policy, test.request)
			if result.Allowed() != test.wantAllowed {
				t.Fatalf("Decide(%+v) = %+v, want allowed=%v", test.request, result, test.wantAllowed)
			}
		})
	}
}

func TestRuleTransportDefaultsAndNonNetworkRequests(t *testing.T) {
	policy := NewPolicy(Deny,
		Rule{ID: "network.udp", Match: MatchEndpoint, Names: []string{"dns.example.com:53/*"}, Action: Allow, Transport: TransportUDP},
		Rule{ID: "network.tcp", Match: MatchEndpoint, Names: []string{"api.example.com:443/*"}, Action: Allow},
	)
	rules := policy.Rules()
	if rules[0].Transport != TransportUDP {
		t.Fatalf("UDP rule transport = %q, want udp", rules[0].Transport)
	}
	if rules[1].Transport != TransportTCP {
		t.Fatalf("omitted rule transport = %q, want the tcp default", rules[1].Transport)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "api.example.com", Port: 443, Protocol: ProtocolHTTPS})); !got.Allowed() || got.RuleID != "network.tcp" {
		t.Fatalf("HTTPS request decision = %+v, want the TCP-default rule", got)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "api.example.com", Port: 443, Protocol: ProtocolUDP})); got.Allowed() {
		t.Fatalf("UDP request to a TCP-default rule = %+v, want deny", got)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "dns.example.com", Port: 53, Protocol: ProtocolUDP})); !got.Allowed() || got.RuleID != "network.udp" {
		t.Fatalf("UDP request decision = %+v, want the UDP rule", got)
	}
	if got := Decide(policy, Request{Name: "api.example.com:443/udp"}); got.Allowed() {
		t.Fatalf("bare UDP endpoint request = %+v, want deny from the TCP-default rule", got)
	}
	if got := Decide(policy, Request{Name: "dns.example.com:53/udp"}); !got.Allowed() || got.RuleID != "network.udp" {
		t.Fatalf("bare UDP endpoint request = %+v, want the UDP rule", got)
	}

	// The same policy is shared with non-network kinds. Transport is a network
	// dimension and must not filter those requests, even when the rule carries
	// a transport or the request does.
	nonNetwork := NewPolicy(Deny,
		Rule{ID: "capset", Names: []string{"dev"}, Action: Allow},
		Rule{ID: "udp-model", Names: []string{"m"}, Action: Allow, Transport: TransportUDP},
	)
	if got := Decide(nonNetwork, Request{Kind: KindCapabilityCapset, Name: "dev"}); !got.Allowed() || got.RuleID != "capset" {
		t.Fatalf("capability decision = %+v, want allow unaffected by transport", got)
	}
	if got := Decide(nonNetwork, Request{Kind: KindLLMModel, Name: "m"}); !got.Allowed() || got.RuleID != "udp-model" {
		t.Fatalf("LLM decision = %+v, want allow unaffected by a rule transport", got)
	}
	if got := Decide(nonNetwork, Request{Kind: KindLLMModel, Name: "m", Transport: TransportUDP}); !got.Allowed() {
		t.Fatalf("LLM decision with request transport = %+v, want allow unaffected by transport", got)
	}
}

func TestPolicyHashAndGenerationIncludeTransport(t *testing.T) {
	base := NewPolicy(Deny, Rule{ID: "network.allow", Match: MatchEndpoint, Names: []string{"host:443/*"}, Action: Allow})
	explicitTCP := NewPolicy(Deny, Rule{ID: "network.allow", Match: MatchEndpoint, Names: []string{"host:443/*"}, Action: Allow, Transport: TransportTCP})
	udp := NewPolicy(Deny, Rule{ID: "network.allow", Match: MatchEndpoint, Names: []string{"host:443/*"}, Action: Allow, Transport: TransportUDP})
	any := NewPolicy(Deny, Rule{ID: "network.allow", Match: MatchEndpoint, Names: []string{"host:443/*"}, Action: Allow, Transport: TransportAny})

	if PolicyHash(base) != PolicyHash(explicitTCP) {
		t.Fatal("an explicit TCP transport changed the policy hash from the omitted default")
	}
	if base.Generation() != explicitTCP.Generation() {
		t.Fatal("an explicit TCP transport changed the policy generation from the omitted default")
	}
	for name, policy := range map[string]Policy{"udp": udp, "any": any} {
		if PolicyHash(policy) == PolicyHash(base) {
			t.Fatalf("changing the transport to %s did not change the policy hash", name)
		}
		if policy.Generation() == base.Generation() {
			t.Fatalf("changing the transport to %s did not change the policy generation", name)
		}
	}
	if PolicyHash(udp) == PolicyHash(any) || udp.Generation() == any.Generation() {
		t.Fatal("distinct UDP and any transports produced the same policy hash or generation")
	}
}

func TestLayerNetworkDeclarationsRespectsTransport(t *testing.T) {
	outerTCP := &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{{Host: "api.example.com", Port: 443, Protocol: ProtocolAny}}}
	innerUDP := &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportUDP}}}
	if _, err := LayerNetworkDeclarations(outerTCP, innerUDP); err == nil {
		t.Fatal("an agent UDP allowance was accepted outside a daemon TCP allowance")
	}
	outerAny := &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny}}}
	layered, err := LayerNetworkDeclarations(outerAny, innerUDP)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations(any outer, udp inner) error = %v", err)
	}
	if len(layered.Allow) != 1 || layered.Allow[0].Transport != TransportUDP {
		t.Fatalf("layered allowance = %+v, want the inner UDP transport preserved", layered.Allow)
	}
	outerUDP := &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportUDP}}}
	layered, err = LayerNetworkDeclarations(outerUDP, innerUDP)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations(udp outer, udp inner) error = %v", err)
	}
	if len(layered.Allow) != 1 || layered.Allow[0].Transport != TransportUDP {
		t.Fatalf("layered allowance = %+v, want the UDP allowance", layered.Allow)
	}
	if _, err := LayerNetworkDeclarations(outerUDP, outerTCP); err == nil {
		t.Fatal("an agent TCP allowance was accepted outside a daemon UDP allowance")
	}

	// Both layers explicitly opt into UDP, so the distinct-transport denials
	// both survive layering and must not be collapsed into one entry.
	outerDeny := &NetworkDeclaration{
		Default: Allow,
		Allow:   []AllowEntry{{Host: "dns.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP}},
		Deny:    []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP, Binaries: []string{"/usr/bin/curl"}}},
	}
	innerDeny := &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportUDP, Binaries: []string{"/usr/bin/curl"}}}}
	merged, err := LayerNetworkDeclarations(outerDeny, innerDeny)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations distinct-transport denials error = %v", err)
	}
	if len(merged.Deny) != 2 {
		t.Fatalf("layered denials = %+v, want one TCP and one UDP denial", merged.Deny)
	}
	transports := []Transport{merged.Deny[0].Transport, merged.Deny[1].Transport}
	if !reflect.DeepEqual(transports, []Transport{TransportTCP, TransportUDP}) && !reflect.DeepEqual(transports, []Transport{TransportUDP, TransportTCP}) {
		t.Fatalf("layered denial transports = %v, want tcp and udp surviving separately", transports)
	}
}

func TestReportNetworkPolicyCarriesTransport(t *testing.T) {
	declaration := &NetworkDeclaration{
		Default: Allow,
		Allow: []AllowEntry{
			{Host: "api.example.com", Port: 443, Protocol: ProtocolHTTPS},
			{Host: "dns.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP},
		},
		Deny: []DenyEntry{
			{Host: "blocked.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP},
			{Host: "denied.example.com", Port: 8080, Protocol: ProtocolAny, Transport: TransportAny},
		},
	}
	report, err := ReportNetworkPolicy(declaration, nil)
	if err != nil {
		t.Fatalf("ReportNetworkPolicy() error = %v", err)
	}
	if len(report.Allow) != 2 || report.Allow[0].Transport != TransportTCP || report.Allow[1].Transport != TransportUDP {
		t.Fatalf("report allowances = %+v, want tcp default and udp", report.Allow)
	}
	if len(report.Deny) != 2 || report.Deny[0].Transport != TransportUDP || report.Deny[1].Transport != TransportAny {
		t.Fatalf("report denials = %+v, want udp and any", report.Deny)
	}
}

func TestUnrecognizedTransportRequestMatchesNoTransportRule(t *testing.T) {
	policy := NewPolicy(Deny,
		Rule{ID: "tcp", Match: MatchEndpoint, Names: []string{"host:443/*"}, Action: Allow},
		Rule{ID: "any", Match: MatchEndpoint, Names: []string{"host:443/*"}, Action: Allow, Transport: TransportAny},
	)
	result := Decide(policy, Request{Kind: KindNetworkEndpoint, Name: "host:443/https", Transport: "sctp"})
	if result.Allowed() {
		t.Fatalf("a request with an unrecognized transport matched a rule: %+v", result)
	}
}
