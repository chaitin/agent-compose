package egress

import (
	"reflect"
	"strings"
	"testing"
)

// TestLayerNetworkDeclarationsUDPIntersection is the table-driven matrix of
// daemon and agent UDP opt-in combinations. A layer whose default is allow and
// which never names a udp or any transport entry refuses UDP entirely, so the
// effective declaration must refuse UDP when either layer is such a layer; when
// both layers opt in, UDP stays permitted and both layers' denials subtract.
func TestLayerNetworkDeclarationsUDPIntersection(t *testing.T) {
	apiTCP := AllowEntry{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP}
	apiAny := AllowEntry{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny}
	dnsUDP := AllowEntry{Host: "dns.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP}
	quicUDP := AllowEntry{Host: "quic.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportUDP}
	metadataTCP := DenyEntry{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP}
	metadataUDP := DenyEntry{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportUDP}
	metadataAny := DenyEntry{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportAny}
	blockedTCP := DenyEntry{Host: "blocked.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP}
	blockedUDP := DenyEntry{Host: "blocked.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP}

	type decision struct {
		name    string
		request Request
		allowed bool
		ruleID  string
	}
	request := func(host string, port int, protocol Protocol) Request {
		return NetworkRequest("sandbox-1", Endpoint{Host: host, Port: port, Protocol: protocol})
	}
	tests := []struct {
		name           string
		outer, inner   *NetworkDeclaration
		wantDefault    Action
		wantUDPEnabled bool
		wantAllow      []AllowEntry
		wantDeny       []DenyEntry
		decisions      []decision
	}{
		{
			name:           "two old allow-all denylists keep UDP refused",
			outer:          &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{metadataTCP}},
			inner:          &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{blockedTCP}},
			wantDefault:    Allow,
			wantUDPEnabled: false,
			wantDeny:       []DenyEntry{metadataTCP, blockedTCP},
			decisions: []decision{
				{name: "TCP api", request: request("api.example.com", 443, ProtocolHTTPS), allowed: true},
				{name: "TCP metadata", request: request("metadata.example.com", 80, ProtocolTCP), allowed: false, ruleID: "network.deny"},
				{name: "TCP blocked", request: request("blocked.example.com", 80, ProtocolTCP), allowed: false, ruleID: "network.deny"},
				{name: "UDP api", request: request("api.example.com", 443, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
				{name: "UDP metadata", request: request("metadata.example.com", 80, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
			},
		},
		{
			name:           "outer old allow-all refuses agent deny-all UDP allowance",
			outer:          &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{metadataTCP}},
			inner:          &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{dnsUDP}},
			wantDefault:    Deny,
			wantUDPEnabled: false,
			wantDeny:       []DenyEntry{metadataTCP},
			decisions: []decision{
				{name: "TCP api", request: request("api.example.com", 443, ProtocolHTTPS), allowed: false},
				{name: "TCP metadata", request: request("metadata.example.com", 80, ProtocolTCP), allowed: false, ruleID: "network.deny"},
				{name: "UDP dns", request: request("dns.example.com", 53, ProtocolUDP), allowed: false},
			},
		},
		{
			name:           "inner old allow-all refuses outer deny-all UDP allowance",
			outer:          &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{dnsUDP, apiTCP}},
			inner:          &NetworkDeclaration{Default: Allow},
			wantDefault:    Deny,
			wantUDPEnabled: false,
			wantAllow:      []AllowEntry{apiTCP},
			decisions: []decision{
				{name: "TCP api", request: request("api.example.com", 443, ProtocolHTTPS), allowed: true, ruleID: "network.allow"},
				{name: "TCP dns", request: request("dns.example.com", 53, ProtocolTCP), allowed: false},
				{name: "UDP dns", request: request("dns.example.com", 53, ProtocolUDP), allowed: false},
				{name: "UDP api", request: request("api.example.com", 443, ProtocolUDP), allowed: false},
			},
		},
		{
			name:           "outer old allow-all without denials refuses inner allow-all UDP opt-in",
			outer:          &NetworkDeclaration{Default: Allow},
			inner:          &NetworkDeclaration{Default: Allow, Allow: []AllowEntry{quicUDP}},
			wantDefault:    Allow,
			wantUDPEnabled: false,
			decisions: []decision{
				{name: "UDP quic", request: request("quic.example.com", 443, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
				{name: "UDP other", request: request("other.example.com", 443, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
				{name: "TCP quic", request: request("quic.example.com", 443, ProtocolHTTPS), allowed: true},
			},
		},
		{
			name:           "daemon allow-all denial refuses inner allow-all UDP opt-in",
			outer:          &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{metadataTCP}},
			inner:          &NetworkDeclaration{Default: Allow, Allow: []AllowEntry{quicUDP}, Deny: []DenyEntry{blockedTCP}},
			wantDefault:    Allow,
			wantUDPEnabled: false,
			wantDeny:       []DenyEntry{metadataTCP, blockedTCP},
			decisions: []decision{
				{name: "UDP quic", request: request("quic.example.com", 443, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
				{name: "TCP metadata", request: request("metadata.example.com", 80, ProtocolTCP), allowed: false, ruleID: "network.deny"},
				{name: "TCP blocked", request: request("blocked.example.com", 80, ProtocolTCP), allowed: false, ruleID: "network.deny"},
				{name: "TCP api", request: request("api.example.com", 443, ProtocolHTTPS), allowed: true},
			},
		},
		{
			name:           "both allow-all layers opt into UDP",
			outer:          &NetworkDeclaration{Default: Allow, Allow: []AllowEntry{dnsUDP}, Deny: []DenyEntry{metadataTCP}},
			inner:          &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{blockedUDP}},
			wantDefault:    Allow,
			wantUDPEnabled: true,
			wantAllow:      []AllowEntry{dnsUDP},
			wantDeny:       []DenyEntry{metadataTCP, blockedUDP},
			decisions: []decision{
				{name: "UDP other", request: request("other.example.com", 443, ProtocolUDP), allowed: true},
				{name: "UDP dns", request: request("dns.example.com", 53, ProtocolUDP), allowed: true, ruleID: "network.allow"},
				{name: "UDP blocked", request: request("blocked.example.com", 53, ProtocolUDP), allowed: false, ruleID: "network.deny"},
				{name: "TCP api", request: request("api.example.com", 443, ProtocolHTTPS), allowed: true},
				{name: "TCP metadata", request: request("metadata.example.com", 80, ProtocolTCP), allowed: false, ruleID: "network.deny"},
			},
		},
		{
			name:           "daemon allow-all UDP opt-in permits agent deny-all UDP allowance",
			outer:          &NetworkDeclaration{Default: Allow, Allow: []AllowEntry{dnsUDP}},
			inner:          &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{dnsUDP}},
			wantDefault:    Deny,
			wantUDPEnabled: true,
			wantAllow:      []AllowEntry{dnsUDP},
			decisions: []decision{
				{name: "UDP dns", request: request("dns.example.com", 53, ProtocolUDP), allowed: true, ruleID: "network.allow"},
				{name: "UDP other", request: request("other.example.com", 53, ProtocolUDP), allowed: false},
				{name: "TCP dns", request: request("dns.example.com", 53, ProtocolTCP), allowed: false},
			},
		},
		{
			name:           "outer allow-all UDP opt-in still refuses inner allow-all without UDP opt-in",
			outer:          &NetworkDeclaration{Default: Allow, Allow: []AllowEntry{dnsUDP}, Deny: []DenyEntry{blockedUDP}},
			inner:          &NetworkDeclaration{Default: Allow},
			wantDefault:    Allow,
			wantUDPEnabled: false,
			decisions: []decision{
				{name: "UDP dns", request: request("dns.example.com", 53, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
				{name: "UDP blocked", request: request("blocked.example.com", 53, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
				{name: "TCP api", request: request("api.example.com", 443, ProtocolHTTPS), allowed: true},
			},
		},
		{
			name:           "deny-all allowlists intersect UDP allowances",
			outer:          &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{dnsUDP, apiTCP}},
			inner:          &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{dnsUDP}},
			wantDefault:    Deny,
			wantUDPEnabled: true,
			wantAllow:      []AllowEntry{dnsUDP},
			decisions: []decision{
				{name: "UDP dns", request: request("dns.example.com", 53, ProtocolUDP), allowed: true, ruleID: "network.allow"},
				{name: "UDP other", request: request("other.example.com", 53, ProtocolUDP), allowed: false},
				{name: "TCP api", request: request("api.example.com", 443, ProtocolHTTPS), allowed: false},
			},
		},
		{
			name:           "transport any agent allowance narrows to tcp against unopted daemon allow-all",
			outer:          &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{metadataTCP}},
			inner:          &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{apiAny}},
			wantDefault:    Deny,
			wantUDPEnabled: false,
			wantAllow:      []AllowEntry{apiTCP},
			wantDeny:       []DenyEntry{metadataTCP},
			decisions: []decision{
				{name: "TCP api", request: request("api.example.com", 443, ProtocolHTTPS), allowed: true, ruleID: "network.allow"},
				{name: "UDP api", request: request("api.example.com", 443, ProtocolUDP), allowed: false},
				{name: "TCP metadata", request: request("metadata.example.com", 80, ProtocolTCP), allowed: false, ruleID: "network.deny"},
			},
		},
		{
			name:           "transport any agent allowance narrows to tcp under allow-all",
			outer:          &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{metadataTCP}},
			inner:          &NetworkDeclaration{Default: Allow, Allow: []AllowEntry{apiAny}},
			wantDefault:    Allow,
			wantUDPEnabled: false,
			wantAllow:      []AllowEntry{apiTCP},
			wantDeny:       []DenyEntry{metadataTCP},
			decisions: []decision{
				{name: "TCP api", request: request("api.example.com", 443, ProtocolHTTPS), allowed: true, ruleID: "network.allow"},
				{name: "UDP api", request: request("api.example.com", 443, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
				{name: "TCP other", request: request("other.example.com", 443, ProtocolHTTPS), allowed: true},
				{name: "TCP metadata", request: request("metadata.example.com", 80, ProtocolTCP), allowed: false, ruleID: "network.deny"},
			},
		},
		{
			name:           "transport any denial narrows and UDP-only denial is dropped",
			outer:          &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{metadataAny, blockedUDP}},
			inner:          &NetworkDeclaration{Default: Allow},
			wantDefault:    Allow,
			wantUDPEnabled: false,
			wantDeny:       []DenyEntry{metadataTCP},
			decisions: []decision{
				{name: "UDP metadata", request: request("metadata.example.com", 80, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
				{name: "UDP blocked", request: request("blocked.example.com", 53, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
				{name: "TCP metadata", request: request("metadata.example.com", 80, ProtocolTCP), allowed: false, ruleID: "network.deny"},
				{name: "TCP api", request: request("api.example.com", 443, ProtocolHTTPS), allowed: true},
			},
		},
		{
			name:           "agent UDP-only denial cannot opt in against unopted daemon allow-all",
			outer:          &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{metadataTCP}},
			inner:          &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{blockedUDP}},
			wantDefault:    Allow,
			wantUDPEnabled: false,
			wantDeny:       []DenyEntry{metadataTCP},
			decisions: []decision{
				{name: "UDP blocked", request: request("blocked.example.com", 53, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
				{name: "UDP other", request: request("other.example.com", 53, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
				{name: "TCP metadata", request: request("metadata.example.com", 80, ProtocolTCP), allowed: false, ruleID: "network.deny"},
				{name: "TCP api", request: request("api.example.com", 443, ProtocolHTTPS), allowed: true},
			},
		},
		{
			name:           "unopted inner allow-all refuses UDP even when outer allow-all opted in",
			outer:          &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{metadataUDP}},
			inner:          &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{metadataTCP}},
			wantDefault:    Allow,
			wantUDPEnabled: false,
			wantDeny:       []DenyEntry{metadataTCP},
			decisions: []decision{
				{name: "UDP metadata", request: request("metadata.example.com", 80, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
				{name: "UDP other", request: request("other.example.com", 443, ProtocolUDP), allowed: false, ruleID: udpNotEnabledRuleID},
				{name: "TCP metadata", request: request("metadata.example.com", 80, ProtocolTCP), allowed: false, ruleID: "network.deny"},
				{name: "TCP api", request: request("api.example.com", 443, ProtocolHTTPS), allowed: true},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			layered, err := LayerNetworkDeclarations(test.outer, test.inner)
			if err != nil {
				t.Fatalf("LayerNetworkDeclarations() error = %v", err)
			}
			if layered.Default != test.wantDefault {
				t.Fatalf("layered.Default = %q, want %q", layered.Default, test.wantDefault)
			}
			if got := layered.UDPEnabled(); got != test.wantUDPEnabled {
				t.Fatalf("layered.UDPEnabled() = %v, want %v; layered = %+v", got, test.wantUDPEnabled, layered)
			}
			if !reflect.DeepEqual(layered.Allow, test.wantAllow) {
				t.Fatalf("layered.Allow = %+v, want %+v", layered.Allow, test.wantAllow)
			}
			if !reflect.DeepEqual(layered.Deny, test.wantDeny) {
				t.Fatalf("layered.Deny = %+v, want %+v", layered.Deny, test.wantDeny)
			}
			if err := layered.Validate(); err != nil {
				t.Fatalf("layered declaration failed Validate(): %v", err)
			}
			policy, err := CompileNetworkPolicy(*layered, nil)
			if err != nil {
				t.Fatalf("CompileNetworkPolicy() error = %v", err)
			}
			if got := policy.UDPEnabled(); got != test.wantUDPEnabled {
				t.Fatalf("policy.UDPEnabled() = %v, want %v", got, test.wantUDPEnabled)
			}
			for _, check := range test.decisions {
				t.Run(check.name, func(t *testing.T) {
					got := Decide(policy, check.request)
					if got.Allowed() != check.allowed {
						t.Fatalf("Decide(%+v) = %+v, want allowed=%v", check.request, got, check.allowed)
					}
					if got.RuleID != check.ruleID {
						t.Fatalf("Decide(%+v) rule ID = %q, want %q (result %+v)", check.request, got.RuleID, check.ruleID, got)
					}
				})
			}
		})
	}
}

// TestLayerNetworkDeclarationsUDPDeniedNormalizesEntries pins how allowances
// and denials are folded when UDP disappears from the effective declaration:
// transport:any is narrowed rather than dropped, identical entries collapse,
// representable constraint unions merge, and unrepresentable unions fail closed
// instead of silently changing TCP permissions.
func TestLayerNetworkDeclarationsUDPDeniedNormalizesEntries(t *testing.T) {
	innerAllowAll := &NetworkDeclaration{Default: Allow}

	t.Run("identical transport any and tcp allowances collapse", func(t *testing.T) {
		outer := &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{
			{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny},
			{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP},
		}}
		layered, err := LayerNetworkDeclarations(outer, innerAllowAll)
		if err != nil {
			t.Fatalf("LayerNetworkDeclarations() error = %v", err)
		}
		want := []AllowEntry{{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP}}
		if !reflect.DeepEqual(layered.Allow, want) {
			t.Fatalf("layered.Allow = %+v, want %+v", layered.Allow, want)
		}
		policy, err := CompileNetworkPolicy(*layered, nil)
		if err != nil {
			t.Fatalf("CompileNetworkPolicy() error = %v", err)
		}
		if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "api.example.com", Port: 443, Protocol: ProtocolHTTPS})); !got.Allowed() || got.RuleID != "network.allow" {
			t.Fatalf("TCP api decision = %+v, want network.allow", got)
		}
		if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "api.example.com", Port: 443, Protocol: ProtocolUDP})); got.Allowed() {
			t.Fatalf("UDP api decision = %+v, want deny", got)
		}
	})

	t.Run("allowances with matching executable scope union their addresses", func(t *testing.T) {
		outer := &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{
			{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny, AllowedIPs: []string{"10.0.0.0/8"}},
			{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP, AllowedIPs: []string{"192.168.0.0/16"}},
		}}
		layered, err := LayerNetworkDeclarations(outer, innerAllowAll)
		if err != nil {
			t.Fatalf("LayerNetworkDeclarations() error = %v", err)
		}
		if len(layered.Allow) != 1 {
			t.Fatalf("layered.Allow = %+v, want one merged TCP allowance", layered.Allow)
		}
		wantIPs := []string{"10.0.0.0/8", "192.168.0.0/16"}
		if !reflect.DeepEqual(layered.Allow[0].AllowedIPs, wantIPs) {
			t.Fatalf("merged AllowedIPs = %v, want %v", layered.Allow[0].AllowedIPs, wantIPs)
		}
		if layered.Allow[0].Transport != TransportTCP {
			t.Fatalf("merged transport = %q, want %q", layered.Allow[0].Transport, TransportTCP)
		}
	})

	t.Run("allowances with matching addresses union their executable scope", func(t *testing.T) {
		outer := &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{
			{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny, AllowedIPs: []string{"10.0.0.0/8"}, Binaries: []string{"/usr/bin/curl"}},
			{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP, AllowedIPs: []string{"10.0.0.0/8"}, Binaries: []string{"/usr/bin/wget"}},
		}}
		layered, err := LayerNetworkDeclarations(outer, innerAllowAll)
		if err != nil {
			t.Fatalf("LayerNetworkDeclarations() error = %v", err)
		}
		if len(layered.Allow) != 1 {
			t.Fatalf("layered.Allow = %+v, want one merged TCP allowance", layered.Allow)
		}
		wantBinaries := []string{"/usr/bin/curl", "/usr/bin/wget"}
		if !reflect.DeepEqual(layered.Allow[0].Binaries, wantBinaries) {
			t.Fatalf("merged Binaries = %v, want %v", layered.Allow[0].Binaries, wantBinaries)
		}
	})

	t.Run("unrepresentable allowance union is rejected", func(t *testing.T) {
		outer := &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{
			{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny, AllowedIPs: []string{"10.0.0.0/8"}, Binaries: []string{"/usr/bin/curl"}},
			{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP, AllowedIPs: []string{"192.168.0.0/16"}, Binaries: []string{"/usr/bin/wget"}},
		}}
		_, err := LayerNetworkDeclarations(outer, innerAllowAll)
		if err == nil || !strings.Contains(err.Error(), "cannot be narrowed into one entry") {
			t.Fatalf("LayerNetworkDeclarations() error = %v, want the TCP union rejection", err)
		}
	})

	t.Run("allowances with different L7 constraints are rejected", func(t *testing.T) {
		outer := &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{
			{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny},
			{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP, L7: L7Constraint{Methods: []string{"GET"}}},
		}}
		_, err := LayerNetworkDeclarations(outer, innerAllowAll)
		if err == nil || !strings.Contains(err.Error(), "cannot be narrowed into one entry") {
			t.Fatalf("LayerNetworkDeclarations() error = %v, want the TCP union rejection", err)
		}
	})

	t.Run("unscoped and binary-scoped allowances are not folded", func(t *testing.T) {
		outer := &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{
			{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny},
			{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP, Binaries: []string{"/usr/bin/curl"}},
		}}
		_, err := LayerNetworkDeclarations(outer, innerAllowAll)
		if err == nil || !strings.Contains(err.Error(), "cannot be narrowed into one entry") {
			t.Fatalf("LayerNetworkDeclarations() error = %v, want the TCP union rejection", err)
		}
	})

	t.Run("colliding any and tcp denials union their binary scopes", func(t *testing.T) {
		outer := &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{
			{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportAny, Binaries: []string{"/usr/bin/curl"}},
		}}
		inner := &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{
			{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP, Binaries: []string{"/usr/bin/wget"}},
		}}
		layered, err := LayerNetworkDeclarations(outer, inner)
		if err != nil {
			t.Fatalf("LayerNetworkDeclarations() error = %v", err)
		}
		if len(layered.Deny) != 1 {
			t.Fatalf("layered.Deny = %+v, want the colliding denials merged", layered.Deny)
		}
		got := layered.Deny[0]
		if got.Transport != TransportTCP {
			t.Fatalf("merged denial transport = %q, want %q", got.Transport, TransportTCP)
		}
		wantBinaries := []string{"/usr/bin/curl", "/usr/bin/wget"}
		if !reflect.DeepEqual(got.Binaries, wantBinaries) {
			t.Fatalf("merged denial Binaries = %v, want %v", got.Binaries, wantBinaries)
		}
		policy, err := CompileNetworkPolicy(*layered, nil)
		if err != nil {
			t.Fatalf("CompileNetworkPolicy() error = %v", err)
		}
		if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "metadata.example.com", Port: 80, Protocol: ProtocolUDP})); got.Allowed() || got.RuleID != udpNotEnabledRuleID {
			t.Fatalf("UDP metadata decision = %+v, want the UDP opt-in refusal", got)
		}
		if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "metadata.example.com", Port: 80, Protocol: ProtocolTCP})); got.Allowed() || got.RuleID != "network.deny" {
			t.Fatalf("TCP metadata decision = %+v, want network.deny", got)
		}
	})

	t.Run("identical any and tcp denials collapse", func(t *testing.T) {
		outer := &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{
			{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportAny},
		}}
		inner := &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{
			{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP},
		}}
		layered, err := LayerNetworkDeclarations(outer, inner)
		if err != nil {
			t.Fatalf("LayerNetworkDeclarations() error = %v", err)
		}
		want := []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP}}
		if !reflect.DeepEqual(layered.Deny, want) {
			t.Fatalf("layered.Deny = %+v, want %+v", layered.Deny, want)
		}
	})

	t.Run("allow-all collision merges constraints evenly", func(t *testing.T) {
		outer := &NetworkDeclaration{
			Default: Allow,
			Allow: []AllowEntry{
				{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny, Binaries: []string{"/usr/bin/curl"}},
			},
			Deny: []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP}},
		}
		inner := &NetworkDeclaration{
			Default: Allow,
			Allow: []AllowEntry{
				{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP, Binaries: []string{"/usr/bin/wget"}},
			},
		}
		layered, err := LayerNetworkDeclarations(outer, inner)
		if err != nil {
			t.Fatalf("LayerNetworkDeclarations() error = %v", err)
		}
		wantAllow := []AllowEntry{
			{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP, Binaries: []string{"/usr/bin/curl", "/usr/bin/wget"}},
		}
		if !reflect.DeepEqual(layered.Allow, wantAllow) {
			t.Fatalf("layered.Allow = %+v, want the merged TCP declaration", layered.Allow)
		}
		policy, err := CompileNetworkPolicy(*layered, nil)
		if err != nil {
			t.Fatalf("CompileNetworkPolicy() error = %v", err)
		}
		for _, binary := range []string{"/usr/bin/curl", "/usr/bin/wget"} {
			tcpAPI := NetworkRequest("sandbox-1", Endpoint{Host: "api.example.com", Port: 443, Protocol: ProtocolHTTPS})
			tcpAPI.Binary = binary
			if got := Decide(policy, tcpAPI); !got.Allowed() || got.RuleID != "network.allow" {
				t.Fatalf("TCP api decision for binary %q = %+v, want allow under the allow-all default", binary, got)
			}
		}
		if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "api.example.com", Port: 443, Protocol: ProtocolUDP})); got.Allowed() || got.RuleID != udpNotEnabledRuleID {
			t.Fatalf("UDP api decision = %+v, want the UDP opt-in refusal", got)
		}
	})

	t.Run("allow-all collision with different L7 constraints is rejected", func(t *testing.T) {
		outer := &NetworkDeclaration{
			Default: Allow,
			Allow: []AllowEntry{
				{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny},
				{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP, L7: L7Constraint{Methods: []string{"GET"}}},
			},
			Deny: []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP}},
		}
		inner := &NetworkDeclaration{Default: Allow}
		_, err := LayerNetworkDeclarations(outer, inner)
		if err == nil || !strings.Contains(err.Error(), "cannot be narrowed into one entry") {
			t.Fatalf("LayerNetworkDeclarations() error = %v, want the TCP union rejection", err)
		}
	})
}

// TestLayerNetworkDeclarationsUDPDeniedNarrowsDerivedAllowances pins that
// engine-derived allowances follow the same UDP boundary as declared ones: an
// any-transport derived entry keeps its TCP half, a udp-only derived entry is
// dropped, and duplicates collapse.
func TestLayerNetworkDeclarationsUDPDeniedNarrowsDerivedAllowances(t *testing.T) {
	outer := &NetworkDeclaration{
		Default: Allow,
		Deny:    []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP}},
		DerivedAllow: []AllowEntry{
			{Host: "mcp.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny},
			{Host: "udp-only.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP},
		},
	}
	inner := &NetworkDeclaration{
		Default: Allow,
		Deny:    []DenyEntry{{Host: "blocked.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP}},
		DerivedAllow: []AllowEntry{
			{Host: "mcp.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP},
		},
	}
	layered, err := LayerNetworkDeclarations(outer, inner)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations() error = %v", err)
	}
	wantDerived := []AllowEntry{
		{Host: "mcp.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP},
	}
	if !reflect.DeepEqual(layered.DerivedAllow, wantDerived) {
		t.Fatalf("layered.DerivedAllow = %+v, want %+v", layered.DerivedAllow, wantDerived)
	}
	policy, err := CompileNetworkPolicy(*layered, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "mcp.example.com", Port: 443, Protocol: ProtocolHTTPS})); !got.Allowed() || got.RuleID != DerivedAllowRuleID {
		t.Fatalf("TCP mcp decision = %+v, want an allow by %s", got, DerivedAllowRuleID)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "mcp.example.com", Port: 443, Protocol: ProtocolUDP})); got.Allowed() || got.RuleID != udpNotEnabledRuleID {
		t.Fatalf("UDP mcp decision = %+v, want the UDP opt-in refusal", got)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "udp-only.example.com", Port: 53, Protocol: ProtocolUDP})); got.Allowed() || got.RuleID != udpNotEnabledRuleID {
		t.Fatalf("UDP derived-only decision = %+v, want the UDP opt-in refusal", got)
	}

	// Under a deny-all effective default, a derived UDP destination stays
	// refused while its TCP half remains reachable through the derived layer.
	denyOuter := &NetworkDeclaration{
		Default: Deny,
		Allow:   []AllowEntry{{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP}},
	}
	innerAllowAll := &NetworkDeclaration{
		Default: Allow,
		DerivedAllow: []AllowEntry{
			{Host: "mcp.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny},
		},
	}
	layered, err = LayerNetworkDeclarations(denyOuter, innerAllowAll)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations(deny-all outer, allow-all inner) error = %v", err)
	}
	wantDerived = []AllowEntry{{Host: "mcp.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP}}
	if !reflect.DeepEqual(layered.DerivedAllow, wantDerived) {
		t.Fatalf("layered.DerivedAllow under deny-all = %+v, want %+v", layered.DerivedAllow, wantDerived)
	}
	policy, err = CompileNetworkPolicy(*layered, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy(deny-all outer) error = %v", err)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "mcp.example.com", Port: 443, Protocol: ProtocolHTTPS})); !got.Allowed() || got.RuleID != DerivedAllowRuleID {
		t.Fatalf("TCP mcp under deny-all = %+v, want an allow by %s", got, DerivedAllowRuleID)
	}
	if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "mcp.example.com", Port: 443, Protocol: ProtocolUDP})); got.Allowed() {
		t.Fatalf("UDP mcp under deny-all = %+v, want deny", got)
	}
}

func TestCompileNetworkPolicyDefaultAllowNarrowsDerivedAllowances(t *testing.T) {
	declaration := NetworkDeclaration{
		Default: Allow,
		Deny:    []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP}},
		DerivedAllow: []AllowEntry{
			{Host: "mcp.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny},
			{Host: "udp-only.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP},
			{Host: "tcp.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP},
		},
	}
	policy, err := CompileNetworkPolicy(declaration, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	if policy.UDPEnabled() {
		t.Fatal("a default-allow declaration without a UDP opt-in reported UDP enabled")
	}
	for _, rule := range policy.Rules() {
		if rule.ID == DerivedAllowRuleID && rule.Transport != TransportTCP {
			t.Fatalf("compiled derived rule transport = %q, want %q", rule.Transport, TransportTCP)
		}
	}
	for name, request := range map[string]Request{
		"TCP mcp":  NetworkRequest("sandbox-1", Endpoint{Host: "mcp.example.com", Port: 443, Protocol: ProtocolHTTPS}),
		"UDP mcp":  NetworkRequest("sandbox-1", Endpoint{Host: "mcp.example.com", Port: 443, Protocol: ProtocolUDP}),
		"UDP only": NetworkRequest("sandbox-1", Endpoint{Host: "udp-only.example.com", Port: 53, Protocol: ProtocolUDP}),
	} {
		got := Decide(policy, request)
		wantAllowed := name == "TCP mcp"
		if got.Allowed() != wantAllowed {
			t.Fatalf("%s decision = %+v, want allowed=%v", name, got, wantAllowed)
		}
	}

	report, err := ReportNetworkPolicy(&declaration, nil)
	if err != nil {
		t.Fatalf("ReportNetworkPolicy() error = %v", err)
	}
	if report.UDPEnabled {
		t.Fatal("report with no UDP opt-in declared UDP enabled")
	}
	if len(report.Allow) != 2 {
		t.Fatalf("report allowances = %+v, want the narrowed derived TCP entries only", report.Allow)
	}
	for _, allowance := range report.Allow {
		if allowance.Transport != TransportTCP {
			t.Fatalf("report allowance transport = %q, want %q", allowance.Transport, TransportTCP)
		}
	}
}

func TestAssembleEffectiveNetworkDeclarationNarrowsDerivedAllowancesWhenUDPDisallowed(t *testing.T) {
	derived := []AllowEntry{
		{Host: "mcp.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny},
		{Host: "udp.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP},
	}
	tests := []struct {
		name        string
		global      *NetworkDeclaration
		agent       *NetworkDeclaration
		wantDefault Action
	}{
		{
			name:        "both allow-all layers without UDP opt-in",
			global:      &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP}}},
			agent:       &NetworkDeclaration{Default: Allow, Deny: []DenyEntry{{Host: "blocked.example.com", Port: 80, Protocol: ProtocolAny, Transport: TransportTCP}}},
			wantDefault: Allow,
		},
		{
			name:        "deny-all outer with agent allow-all without UDP opt-in",
			global:      &NetworkDeclaration{Default: Deny, Allow: []AllowEntry{{Host: "api.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP}}},
			agent:       &NetworkDeclaration{Default: Allow},
			wantDefault: Deny,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			layered, err := AssembleEffectiveNetworkDeclaration(test.global, test.agent, func() ([]AllowEntry, error) {
				return derived, nil
			}, false)
			if err != nil {
				t.Fatalf("AssembleEffectiveNetworkDeclaration() error = %v", err)
			}
			if layered == nil || layered.Default != test.wantDefault {
				t.Fatalf("effective declaration = %+v, want default %q", layered, test.wantDefault)
			}
			wantDerived := []AllowEntry{{Host: "mcp.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportTCP}}
			if !reflect.DeepEqual(layered.DerivedAllow, wantDerived) {
				t.Fatalf("effective DerivedAllow = %+v, want %+v", layered.DerivedAllow, wantDerived)
			}
			policy, err := EffectiveNetworkPolicy(layered, nil)
			if err != nil {
				t.Fatalf("EffectiveNetworkPolicy() error = %v", err)
			}
			if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "mcp.example.com", Port: 443, Protocol: ProtocolHTTPS})); !got.Allowed() || got.RuleID != DerivedAllowRuleID {
				t.Fatalf("TCP mcp decision = %+v, want an allow by %s", got, DerivedAllowRuleID)
			}
			if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "mcp.example.com", Port: 443, Protocol: ProtocolUDP})); got.Allowed() {
				t.Fatalf("UDP mcp decision = %+v, want deny", got)
			}
			if got := Decide(policy, NetworkRequest("sandbox-1", Endpoint{Host: "udp.example.com", Port: 53, Protocol: ProtocolUDP})); got.Allowed() {
				t.Fatalf("UDP derived-only decision = %+v, want deny", got)
			}
		})
	}
}
