package egress

import (
	"strings"
	"testing"
)

// TestCompileNetworkPolicyOldAllowAllRefusesUDP pins the compatibility rule:
// a declaration written before transport existed, with default allow-all and no
// udp or any transport entry, must not start admitting relayed UDP now that the
// relay exists. The refusal is explicit state in the compiled policy so every
// decision record can name it.
func TestCompileNetworkPolicyOldAllowAllRefusesUDP(t *testing.T) {
	declaration := NetworkDeclaration{
		Default: Allow,
		Deny:    []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolTCP}},
	}
	policy, err := CompileNetworkPolicy(declaration, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	if policy.UDPEnabled() || declaration.UDPEnabled() {
		t.Fatal("a declaration with no udp or any transport entry reported UDP enabled")
	}
	tcp := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "api.example.com", Port: 443, Protocol: ProtocolHTTPS}))
	if !tcp.Allowed() {
		t.Fatalf("TCP request under the old allow-all declaration = %+v, want allow", tcp)
	}
	deniedTCP := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "metadata.example.com", Port: 80, Protocol: ProtocolTCP}))
	if deniedTCP.Allowed() || deniedTCP.RuleID != "network.deny" {
		t.Fatalf("declared TCP denial = %+v, want network.deny", deniedTCP)
	}
	for name, request := range map[string]Request{
		"UDP to an undeclared destination": NetworkRequest("sandbox-1", Endpoint{Host: "api.example.com", Port: 443, Protocol: ProtocolUDP}),
		"UDP to the denied destination":    NetworkRequest("sandbox-1", Endpoint{Host: "metadata.example.com", Port: 80, Protocol: ProtocolUDP}),
		"explicit UDP request transport":   {Kind: KindNetworkEndpoint, Name: "api.example.com:443/tcp", Transport: TransportUDP},
	} {
		t.Run(name, func(t *testing.T) {
			result := Decide(policy, request)
			if result.Allowed() {
				t.Fatalf("Decide(%+v) = %+v, want deny: UDP was not opted into", request, result)
			}
			if result.RuleID != "network.udp-not-enabled" {
				t.Fatalf("deny rule = %q, want network.udp-not-enabled", result.RuleID)
			}
			if !strings.Contains(result.Reason, "udp or any transport entry") {
				t.Fatalf("deny reason = %q, want the opt-in explanation", result.Reason)
			}
		})
	}
}

// TestCompileNetworkPolicyExplicitUDPOptIn pins that a udp or any transport
// entry opts UDP into an allow-all declaration, including for destinations the
// declaration itself does not name, because allow-all permits traffic no rule
// matches.
func TestCompileNetworkPolicyExplicitUDPOptIn(t *testing.T) {
	tests := []struct {
		name        string
		declaration NetworkDeclaration
		allowedUDP  []Endpoint
		deniedUDP   []Endpoint
	}{
		{
			name: "a UDP allowance opts UDP in",
			declaration: NetworkDeclaration{
				Default: Allow,
				Allow:   []AllowEntry{{Host: "dns.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP}},
			},
			allowedUDP: []Endpoint{
				{Host: "dns.example.com", Port: 53, Protocol: ProtocolUDP},
				{Host: "other.example.com", Port: 53, Protocol: ProtocolUDP},
			},
		},
		{
			name: "a UDP denial opts UDP in for the remaining destinations",
			declaration: NetworkDeclaration{
				Default: Allow,
				Deny:    []DenyEntry{{Host: "blocked.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP}},
			},
			allowedUDP: []Endpoint{{Host: "other.example.com", Port: 53, Protocol: ProtocolUDP}},
			deniedUDP:  []Endpoint{{Host: "blocked.example.com", Port: 53, Protocol: ProtocolUDP}},
		},
		{
			name: "an any-transport entry opts UDP in",
			declaration: NetworkDeclaration{
				Default: Allow,
				Allow:   []AllowEntry{{Host: "any.example.com", Port: 8080, Protocol: ProtocolAny, Transport: TransportAny}},
			},
			allowedUDP: []Endpoint{
				{Host: "any.example.com", Port: 8080, Protocol: ProtocolUDP},
				{Host: "other.example.com", Port: 8080, Protocol: ProtocolUDP},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			policy, err := CompileNetworkPolicy(test.declaration, nil)
			if err != nil {
				t.Fatalf("CompileNetworkPolicy() error = %v", err)
			}
			if !policy.UDPEnabled() || !test.declaration.UDPEnabled() {
				t.Fatal("an explicit udp or any transport entry did not enable UDP")
			}
			for _, endpoint := range test.allowedUDP {
				result := Decide(policy, NetworkRequest("sandbox-1", endpoint))
				if !result.Allowed() {
					t.Fatalf("UDP request to %s = %+v, want allow", endpoint.Name(), result)
				}
				if result.RuleID == "network.udp-not-enabled" {
					t.Fatalf("UDP request to %s matched the opt-in refusal: %+v", endpoint.Name(), result)
				}
			}
			for _, endpoint := range test.deniedUDP {
				result := Decide(policy, NetworkRequest("sandbox-1", endpoint))
				if result.Allowed() || result.RuleID != "network.deny" {
					t.Fatalf("UDP request to %s = %+v, want the declared denial", endpoint.Name(), result)
				}
			}
		})
	}
}

// TestCompileNetworkPolicyDefaultDenyUDP pins that default: deny-all denies UDP
// whether or not explicit UDP entries exist, while explicit UDP allowances opt
// in only their declared destinations.
func TestCompileNetworkPolicyDefaultDenyUDP(t *testing.T) {
	tcpOnly := NetworkDeclaration{
		Default: Deny,
		Allow:   []AllowEntry{{Host: "api.example.com", Port: 443, Protocol: ProtocolHTTPS}},
	}
	policy, err := CompileNetworkPolicy(tcpOnly, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	if policy.UDPEnabled() {
		t.Fatal("a TCP-only allowlist reported UDP enabled")
	}
	udp := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "api.example.com", Port: 443, Protocol: ProtocolUDP}))
	if udp.Allowed() {
		t.Fatalf("UDP request under a default-deny TCP allowlist = %+v, want deny", udp)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "api.example.com", Port: 443, Protocol: ProtocolHTTPS})); !got.Allowed() {
		t.Fatalf("TCP allowance = %+v, want allow", got)
	}

	udpAllowlist := NetworkDeclaration{
		Default: Deny,
		Allow:   []AllowEntry{{Host: "dns.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP}},
	}
	policy, err = CompileNetworkPolicy(udpAllowlist, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	if !policy.UDPEnabled() {
		t.Fatal("a UDP allowance under default deny did not report UDP enabled")
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "dns.example.com", Port: 53, Protocol: ProtocolUDP})); !got.Allowed() || got.RuleID != "network.allow" {
		t.Fatalf("declared UDP allowance = %+v, want network.allow", got)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "other.example.com", Port: 53, Protocol: ProtocolUDP})); got.Allowed() {
		t.Fatalf("undeclared UDP destination under default deny = %+v, want deny", got)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "dns.example.com", Port: 53, Protocol: ProtocolTCP})); got.Allowed() {
		t.Fatalf("TCP request matched a UDP allowance: %+v", got)
	}

	udpDenylist := NetworkDeclaration{
		Default: Deny,
		Deny:    []DenyEntry{{Host: "blocked.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP}},
	}
	policy, err = CompileNetworkPolicy(udpDenylist, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	if !policy.UDPEnabled() {
		t.Fatal("an explicit UDP denial did not report UDP enabled")
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "blocked.example.com", Port: 53, Protocol: ProtocolUDP})); got.Allowed() || got.RuleID != "network.deny" {
		t.Fatalf("declared UDP denial = %+v, want network.deny", got)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "other.example.com", Port: 53, Protocol: ProtocolUDP})); got.Allowed() {
		t.Fatalf("UDP destination outside a default-deny policy = %+v, want deny", got)
	}
}

func TestTransportCoversUDPAndPolicyStatus(t *testing.T) {
	for transport, want := range map[Transport]bool{
		"":                   false,
		TransportTCP:         false,
		TransportUDP:         true,
		TransportAny:         true,
		Transport("sctp"):    true, // fail closed
		Transport(" UDP "):   true,
		Transport("unknown"): true,
	} {
		if got := TransportCoversUDP(transport); got != want {
			t.Fatalf("TransportCoversUDP(%q) = %v, want %v", transport, got, want)
		}
	}
	if UDPEnabled(nil, nil) {
		t.Fatal("no entries reported UDP enabled")
	}
	if !UDPEnabled([]AllowEntry{{Host: "h", Port: 1, Transport: TransportUDP}}, nil) {
		t.Fatal("a UDP allowance did not report UDP enabled")
	}
	if !UDPEnabled(nil, []DenyEntry{{Host: "h", Port: 1, Transport: TransportAny}}) {
		t.Fatal("an any-transport denial did not report UDP enabled")
	}

	if NewPolicy(Allow).UDPEnabled() {
		t.Fatal("a bare allow-all policy reported UDP enabled")
	}
	if !NewPolicy(Deny, Rule{ID: "udp", Transport: TransportUDP}).UDPEnabled() {
		t.Fatal("a raw UDP rule did not report UDP enabled")
	}
	if !NewPolicy(Deny, Rule{ID: "any", Transport: TransportAny}).UDPEnabled() {
		t.Fatal("a raw any-transport rule did not report UDP enabled")
	}
	if NewPolicy(Deny, Rule{ID: "tcp"}).UDPEnabled() {
		t.Fatal("a TCP-default rule reported UDP enabled")
	}

	declaration := &NetworkDeclaration{
		Default: Allow,
		Deny:    []DenyEntry{{Host: "blocked.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP}},
	}
	report, err := ReportNetworkPolicy(declaration, nil)
	if err != nil {
		t.Fatalf("ReportNetworkPolicy() error = %v", err)
	}
	if !report.UDPEnabled {
		t.Fatal("ReportNetworkPolicy did not report explicit UDP opt-in")
	}
}

// TestLayeredNetworkDeclarationUDPOptInKeepsAllowAllCompatibility pins that
// layering two old allow-all denylist policies keeps UDP refused, that an
// explicit UDP entry in one allow-all layer cannot opt UDP into a declaration
// whose other allow-all layer did not opt in, and that both layers opting in
// keeps UDP enabled.
func TestLayeredNetworkDeclarationUDPOptInKeepsAllowAllCompatibility(t *testing.T) {
	outer := &NetworkDeclaration{
		Default: Allow,
		Deny:    []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolTCP}},
	}
	innerDenylist := &NetworkDeclaration{
		Default: Allow,
		Deny:    []DenyEntry{{Host: "blocked.example.com", Port: 80, Protocol: ProtocolTCP}},
	}
	layered, err := LayerNetworkDeclarations(outer, innerDenylist)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations() error = %v", err)
	}
	policy, err := CompileNetworkPolicy(*layered, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	if policy.UDPEnabled() {
		t.Fatal("layered old allow-all denylists reported UDP enabled")
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "api.example.com", Port: 443, Protocol: ProtocolUDP})); got.Allowed() {
		t.Fatalf("layered old allow-all denylists allowed UDP: %+v", got)
	}

	// An agent allow-all layer with an explicit UDP allowance cannot opt UDP
	// in against a daemon allow-all layer that never opted in.
	innerAllowAllUDP := &NetworkDeclaration{
		Default: Allow,
		Allow:   []AllowEntry{{Host: "quic.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportUDP}},
	}
	layered, err = LayerNetworkDeclarations(outer, innerAllowAllUDP)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations() error = %v", err)
	}
	policy, err = CompileNetworkPolicy(*layered, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	if policy.UDPEnabled() {
		t.Fatal("an agent allow-all UDP entry opted the effective declaration into UDP despite an unopted daemon allow-all layer")
	}
	for name, request := range map[string]Request{
		"agent-declared UDP destination":    NetworkRequest("sandbox-1", Endpoint{Host: "quic.example.com", Port: 443, Protocol: ProtocolUDP}),
		"undeclared UDP destination":        NetworkRequest("sandbox-1", Endpoint{Host: "other.example.com", Port: 443, Protocol: ProtocolUDP}),
		"UDP to the daemon-declared denial": NetworkRequest("sandbox-1", Endpoint{Host: "metadata.example.com", Port: 80, Protocol: ProtocolUDP}),
	} {
		t.Run(name, func(t *testing.T) {
			got := Decide(policy, request)
			if got.Allowed() || got.RuleID != udpNotEnabledRuleID {
				t.Fatalf("layered UDP decision = %+v, want the UDP opt-in refusal", got)
			}
		})
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "api.example.com", Port: 443, Protocol: ProtocolHTTPS})); !got.Allowed() {
		t.Fatalf("TCP request under the layered allow-all declaration = %+v, want allow", got)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "metadata.example.com", Port: 80, Protocol: ProtocolTCP})); got.Allowed() || got.RuleID != "network.deny" {
		t.Fatalf("daemon TCP denial under layered allow-all = %+v, want network.deny", got)
	}

	// Both layers opting into UDP keeps UDP enabled, and each layer's denials
	// still subtract from the destination they name.
	outerUDP := &NetworkDeclaration{
		Default: Allow,
		Allow:   []AllowEntry{{Host: "dns.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP}},
		Deny:    []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP}},
	}
	innerUDP := &NetworkDeclaration{
		Default: Allow,
		Deny:    []DenyEntry{{Host: "blocked.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP}},
	}
	layered, err = LayerNetworkDeclarations(outerUDP, innerUDP)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations() error = %v", err)
	}
	policy, err = CompileNetworkPolicy(*layered, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	if !policy.UDPEnabled() {
		t.Fatal("two allow-all layers that both opt into UDP did not report UDP enabled")
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "quic.example.com", Port: 443, Protocol: ProtocolUDP})); !got.Allowed() {
		t.Fatalf("UDP under two opted-in allow-all layers = %+v, want allow", got)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "blocked.example.com", Port: 53, Protocol: ProtocolUDP})); got.Allowed() || got.RuleID != "network.deny" {
		t.Fatalf("agent UDP denial under opted-in layers = %+v, want network.deny", got)
	}
}

// TestLayeredNetworkDeclarationAgentDenyAllUDPNeedsDaemonOptIn pins that a
// daemon allow-all layer that never opted into UDP refuses an agent's explicit
// UDP allowance under a default-deny declaration too.
func TestLayeredNetworkDeclarationAgentDenyAllUDPNeedsDaemonOptIn(t *testing.T) {
	outer := &NetworkDeclaration{
		Default: Allow,
		Deny:    []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolTCP}},
	}
	innerUDP := &NetworkDeclaration{
		Default: Deny,
		Allow:   []AllowEntry{{Host: "dns.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP}},
	}
	layered, err := LayerNetworkDeclarations(outer, innerUDP)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations() error = %v", err)
	}
	policy, err := CompileNetworkPolicy(*layered, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	if policy.UDPEnabled() {
		t.Fatal("an agent default-deny UDP allowance opted UDP into an effective declaration whose daemon allow-all layer did not opt in")
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "dns.example.com", Port: 53, Protocol: ProtocolUDP})); got.Allowed() {
		t.Fatalf("agent UDP allowance under unopted daemon allow-all = %+v, want deny", got)
	}

	// Once the daemon allow-all layer opts into UDP, the agent's UDP allowance
	// is permitted and its TCP destination stays denied by the default deny.
	optedInOuter := &NetworkDeclaration{
		Default: Allow,
		Allow:   []AllowEntry{{Host: "other.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP}},
	}
	layered, err = LayerNetworkDeclarations(optedInOuter, innerUDP)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations() error = %v", err)
	}
	policy, err = CompileNetworkPolicy(*layered, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	if !policy.UDPEnabled() {
		t.Fatal("agent UDP allowance under daemon UDP opt-in did not report UDP enabled")
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "dns.example.com", Port: 53, Protocol: ProtocolUDP})); !got.Allowed() || got.RuleID != "network.allow" {
		t.Fatalf("agent UDP allowance under daemon UDP opt-in = %+v, want network.allow", got)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "dns.example.com", Port: 53, Protocol: ProtocolTCP})); got.Allowed() {
		t.Fatalf("TCP request matched the agent UDP allowance = %+v, want deny", got)
	}
}
