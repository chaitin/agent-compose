package egress

import (
	"reflect"
	"strings"
	"testing"
)

func TestPolicyHashIsStableForTheSamePolicy(t *testing.T) {
	rules := []Rule{
		{ID: "allow-api", Match: MatchEndpoint, Names: []string{"api.github.com:443/*"}, Action: Allow, Target: "api.github.com", AllowedIPs: []string{"140.82.112.0/20"}},
		{ID: "deny-all", Action: Deny, Reason: "not declared"},
	}
	base := NewPolicy(Deny, rules...)
	rebuilt := NewPolicy(Deny,
		Rule{ID: "allow-api", Match: MatchEndpoint, Names: []string{"api.github.com:443/*"}, Action: Allow, Target: "api.github.com", AllowedIPs: []string{"140.82.112.0/20"}},
		Rule{ID: "deny-all", Action: Deny, Reason: "not declared"},
	)
	if got, want := PolicyHash(rebuilt), PolicyHash(base); got != want {
		t.Fatalf("identical policies hashed differently: %q vs %q", got, want)
	}
	if !strings.HasPrefix(PolicyHash(base), PolicyHashPrefix) {
		t.Fatalf("hash %q does not name its algorithm", PolicyHash(base))
	}
}

func TestPolicyHashChangesWhenADecisionChanges(t *testing.T) {
	base := NewPolicy(Deny,
		Rule{ID: "r", Match: MatchExact, Names: []string{"a"}, Action: Allow},
		Rule{ID: "s", Action: Deny, Reason: "default"},
	)
	tests := []struct {
		name   string
		policy Policy
	}{
		{name: "default action", policy: NewPolicy(Allow, Rule{ID: "r", Match: MatchExact, Names: []string{"a"}, Action: Allow}, Rule{ID: "s", Action: Deny, Reason: "default"})},
		{name: "rule id", policy: NewPolicy(Deny, Rule{ID: "other", Match: MatchExact, Names: []string{"a"}, Action: Allow}, Rule{ID: "s", Action: Deny, Reason: "default"})},
		{name: "match mode", policy: NewPolicy(Deny, Rule{ID: "r", Match: MatchEndpoint, Names: []string{"a"}, Action: Allow}, Rule{ID: "s", Action: Deny, Reason: "default"})},
		{name: "name", policy: NewPolicy(Deny, Rule{ID: "r", Match: MatchExact, Names: []string{"b"}, Action: Allow}, Rule{ID: "s", Action: Deny, Reason: "default"})},
		{name: "rule order", policy: NewPolicy(Deny, Rule{ID: "s", Action: Deny, Reason: "default"}, Rule{ID: "r", Match: MatchExact, Names: []string{"a"}, Action: Allow})},
		{name: "allowed addresses", policy: NewPolicy(Deny, Rule{ID: "r", Match: MatchExact, Names: []string{"a"}, Action: Allow, AllowedIPs: []string{"10.0.0.0/8"}}, Rule{ID: "s", Action: Deny, Reason: "default"})},
		{name: "binaries", policy: NewPolicy(Deny, Rule{ID: "r", Match: MatchExact, Names: []string{"a"}, Action: Allow, Binaries: []string{"/usr/bin/curl"}}, Rule{ID: "s", Action: Deny, Reason: "default"})},
		{name: "l7 methods", policy: NewPolicy(Deny, Rule{ID: "r", Match: MatchExact, Names: []string{"a"}, Action: Allow, L7: L7Constraint{Methods: []string{"GET"}}}, Rule{ID: "s", Action: Deny, Reason: "default"})},
		{name: "l7 paths", policy: NewPolicy(Deny, Rule{ID: "r", Match: MatchExact, Names: []string{"a"}, Action: Allow, L7: L7Constraint{Paths: []string{"/v1/*"}}}, Rule{ID: "s", Action: Deny, Reason: "default"})},
		{name: "injected headers", policy: NewPolicy(Deny, Rule{ID: "r", Match: MatchExact, Names: []string{"a"}, Action: Allow, InjectHeaders: map[string]string{"Authorization": "Bearer ${TOKEN}"}}, Rule{ID: "s", Action: Deny, Reason: "default"})},
		{name: "enforcement", policy: NewPolicy(Deny, Rule{ID: "r", Match: MatchExact, Names: []string{"a"}, Action: Allow, Enforcement: EnforcementAudit}, Rule{ID: "s", Action: Deny, Reason: "default"})},
		{name: "reason", policy: NewPolicy(Deny, Rule{ID: "r", Match: MatchExact, Names: []string{"a"}, Action: Allow}, Rule{ID: "s", Action: Deny, Reason: "changed"})},
	}
	baseHash := PolicyHash(base)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := PolicyHash(test.policy); got == baseHash {
				t.Fatalf("changing %s produced the same hash %q", test.name, got)
			}
		})
	}
}

func TestPolicyHashIgnoresAnOverriddenGeneration(t *testing.T) {
	base := NewPolicy(Deny, Rule{ID: "r", Action: Allow})
	revisioned := base.WithGeneration(base.Generation() + 7)
	if got, want := PolicyHash(revisioned), PolicyHash(base); got != want {
		t.Fatalf("an explicit generation changed the policy hash: %q vs %q", got, want)
	}
}

func TestPolicyHashIgnoresInjectHeaderInsertionOrder(t *testing.T) {
	first := NewPolicy(Deny, Rule{ID: "r", Action: Allow, InjectHeaders: map[string]string{
		"X-Api-Key":      "${API_KEY}",
		"X-Request-Tags": "${TAGS}",
	}})
	second := NewPolicy(Deny, Rule{ID: "r", Action: Allow, InjectHeaders: map[string]string{
		"X-Request-Tags": "${TAGS}",
		"X-Api-Key":      "${API_KEY}",
	}})
	if got, want := PolicyHash(second), PolicyHash(first); got != want {
		t.Fatalf("header insertion order changed the policy hash: %q vs %q", got, want)
	}
}

func mustCompilePolicy(t *testing.T, declaration NetworkDeclaration) Policy {
	t.Helper()
	policy, err := CompileNetworkPolicy(declaration, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	return policy
}

// TestPinnedLegacyPolicyHashes pins the digest of simple TCP-only rule sets
// that predate transport-aware policies. The first pins a compiled default-deny
// allowlist; the second pins the rule set an old default-allow denylist
// compiled to; the third pins NewPolicy's defaults for an exact rule.
func TestPinnedLegacyPolicyHashes(t *testing.T) {
	tests := []struct {
		name   string
		policy Policy
		want   string
	}{
		{
			name:   "compiled deny-all TCP allowlist",
			policy: mustCompilePolicy(t, NetworkDeclaration{Default: Deny, Allow: []AllowEntry{{Host: "api.example.com", Port: 443, Protocol: ProtocolHTTPS}}}),
			want:   "sha256:574485a36e60c651182076c01eca3b9bf37ac273f9e5fb2e247303463b380509",
		},
		{
			name: "old compiled allow-all TCP denylist rule set",
			policy: NewPolicy(Allow, Rule{
				ID:     "network.deny",
				Match:  MatchEndpoint,
				Names:  []string{"metadata.example.com:80/*"},
				Action: Deny,
			}),
			want: "sha256:a771a4b139696671e6251c9d54b4e3eb251b2bf6ccb73ac6151f8d14508e235a",
		},
		{
			name:   "new policy exact rule defaults",
			policy: NewPolicy(Deny, Rule{ID: "r", Action: Allow}),
			want:   "sha256:ed483025510c81bc1da5e34a53b5954fcd4c6e2e5605f83dc89a47132ffa91aa",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := PolicyHash(test.policy); got != test.want {
				t.Fatalf("PolicyHash() = %q, want the pinned digest %q", got, test.want)
			}
		})
	}
}

// TestCompiledPolicyHashMatchesRebuiltPolicy pins that compilation produces the
// same canonical rules and digest as building a policy from them with NewPolicy,
// including engine rules, denials, L7/header/enforcement normalization, derived
// allowances, and the synthetic UDP opt-in refusal.
func TestCompiledPolicyHashMatchesRebuiltPolicy(t *testing.T) {
	engineEndpoint, err := NewEndpoint("agent-compose", 7420, ProtocolAny)
	if err != nil {
		t.Fatal(err)
	}
	engine := []EngineEndpoint{{Purpose: PurposeCapabilityProxy, Endpoint: engineEndpoint, Source: SourceCapabilityProxyTarget}}
	tests := []struct {
		name        string
		declaration NetworkDeclaration
		engine      []EngineEndpoint
	}{
		{
			name:        "old deny-all allowlist",
			declaration: NetworkDeclaration{Default: Deny, Allow: []AllowEntry{{Host: "api.example.com", Port: 443, Protocol: ProtocolHTTPS}}},
		},
		{
			name:        "old allow-all denylist with synthetic UDP refusal",
			declaration: NetworkDeclaration{Default: Allow, Deny: []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny}}},
		},
		{
			name: "allowlist with constraints, L7, injected headers, and audit",
			declaration: NetworkDeclaration{
				Default: Deny,
				Allow: []AllowEntry{{
					Host:          "*.example.com",
					Port:          443,
					Protocol:      ProtocolAny,
					AllowedIPs:    []string{"203.0.113.7", "198.51.100.0/24"},
					Binaries:      []string{"/usr/bin/wget", "/usr/bin/curl"},
					L7:            L7Constraint{Methods: []string{"POST", "GET"}, Paths: []string{"/v1/*", "/health"}},
					InjectHeaders: map[string]string{"Authorization": "Bearer ${TOKEN}"},
					Enforcement:   EnforcementAudit,
				}},
				Deny: []DenyEntry{{Host: "blocked.example.com", Port: 443, Protocol: ProtocolAny, Binaries: []string{"/usr/bin/curl"}}},
			},
			engine: engine,
		},
		{
			name: "deny-all with engine endpoints and denial",
			declaration: NetworkDeclaration{
				Default: Deny,
				Allow:   []AllowEntry{{Host: "api.example.com", Port: 443, Protocol: ProtocolAny}},
				Deny:    []DenyEntry{{Host: "blocked.example.com", Port: 443, Protocol: ProtocolAny}},
			},
			engine: engine,
		},
		{
			name:        "allow-all with explicit UDP opt-in",
			declaration: NetworkDeclaration{Default: Allow, Allow: []AllowEntry{{Host: "dns.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP}}},
		},
		{
			name: "deny-all with UDP and any transport allowances",
			declaration: NetworkDeclaration{
				Default: Deny,
				Allow: []AllowEntry{
					{Host: "dns.example.com", Port: 53, Protocol: ProtocolAny, Transport: TransportUDP},
					{Host: "quic.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny},
				},
			},
		},
		{
			name: "deny-all with derived allowances",
			declaration: NetworkDeclaration{
				Default:      Deny,
				Allow:        []AllowEntry{{Host: "api.example.com", Port: 443, Protocol: ProtocolAny}},
				DerivedAllow: []AllowEntry{{Host: "mcp.example.com", Port: 443, Protocol: ProtocolAny}},
			},
		},
		{
			name: "allow-all with UDP-covering derived allowance narrowed to tcp",
			declaration: NetworkDeclaration{
				Default:      Allow,
				Deny:         []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny}},
				DerivedAllow: []AllowEntry{{Host: "mcp.example.com", Port: 443, Protocol: ProtocolAny, Transport: TransportAny}},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			compiled, err := CompileNetworkPolicy(test.declaration, test.engine)
			if err != nil {
				t.Fatalf("CompileNetworkPolicy() error = %v", err)
			}
			rebuilt := NewPolicy(compiled.Default(), compiled.Rules()...)
			if got, want := PolicyHash(compiled), PolicyHash(rebuilt); got != want {
				t.Fatalf("PolicyHash(compiled) = %q, PolicyHash(rebuilt) = %q", got, want)
			}
			if compiled.Generation() != rebuilt.Generation() {
				t.Fatalf("compiled generation = %d, rebuilt generation = %d", compiled.Generation(), rebuilt.Generation())
			}
			if !reflect.DeepEqual(compiled.Rules(), rebuilt.Rules()) {
				t.Fatalf("compiled rules = %+v, rebuilt rules = %+v", compiled.Rules(), rebuilt.Rules())
			}
		})
	}
}

// TestCompiledPolicyRulesAreCanonical pins the fields NewPolicy canonicalizes:
// a compiled rule never carries the zero value for enforcement, match, action,
// or transport even when the declaration omitted them.
func TestCompiledPolicyRulesAreCanonical(t *testing.T) {
	declaration := NetworkDeclaration{
		Default: Deny,
		Allow:   []AllowEntry{{Host: "api.example.com", Port: 443, Protocol: ProtocolAny}},
		Deny:    []DenyEntry{{Host: "blocked.example.com", Port: 443, Protocol: ProtocolAny}},
	}
	policy := mustCompilePolicy(t, declaration)
	for _, rule := range policy.Rules() {
		if rule.Enforcement != EnforcementEnforce && rule.Enforcement != EnforcementAudit {
			t.Fatalf("rule %q enforcement = %q, want a canonical enforcement", rule.ID, rule.Enforcement)
		}
		if rule.Action != Allow && rule.Action != Deny {
			t.Fatalf("rule %q action = %q, want a canonical action", rule.ID, rule.Action)
		}
		if rule.Match != MatchExact && rule.Match != MatchEndpoint {
			t.Fatalf("rule %q match = %q, want a canonical match mode", rule.ID, rule.Match)
		}
		if _, err := ParseTransport(string(rule.Transport)); err != nil {
			t.Fatalf("rule %q transport = %q: %v", rule.ID, rule.Transport, err)
		}
	}
}

// TestOldAllowAllCompiledPolicyHashesTheUDPOptInRefusal records that an old
// default-allow denylist now compiles with the synthetic UDP opt-in refusal
// rule, so its compiled policy hash differs from the pre-UDP rule set hash even
// though the TCP rules hash as before.
func TestOldAllowAllCompiledPolicyHashesTheUDPOptInRefusal(t *testing.T) {
	compiled := mustCompilePolicy(t, NetworkDeclaration{
		Default: Allow,
		Deny:    []DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: ProtocolAny}},
	})
	rules := compiled.Rules()
	if len(rules) != 2 || rules[0].ID != "network.deny" || rules[1].ID != udpNotEnabledRuleID {
		t.Fatalf("compiled rules = %+v, want the declared denial followed by %s", rules, udpNotEnabledRuleID)
	}
	legacyRules := NewPolicy(Allow, Rule{
		ID:     "network.deny",
		Match:  MatchEndpoint,
		Names:  []string{"metadata.example.com:80/*"},
		Action: Deny,
	})
	if PolicyHash(legacyRules) != "sha256:a771a4b139696671e6251c9d54b4e3eb251b2bf6ccb73ac6151f8d14508e235a" {
		t.Fatalf("legacy rule set hash = %q, want the pre-UDP denylist digest", PolicyHash(legacyRules))
	}
	if PolicyHash(compiled) == PolicyHash(legacyRules) {
		t.Fatal("the synthetic UDP opt-in refusal rule is not covered by PolicyHash")
	}
}
