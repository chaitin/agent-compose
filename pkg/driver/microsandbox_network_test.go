package driver

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/chaitin/agent-compose/pkg/compose"
	"github.com/chaitin/agent-compose/pkg/egress"
)

// planAllows reports whether a rendered plan has an allow rule for the given
// destination on the given port/protocol. It is a test helper, not a production
// decision engine: enforcement belongs to the Microsandbox runtime, and the
// engine's own allow/deny decision model lives in pkg/egress.
func planAllows(plan microsandboxNetworkPlan, destination, port, protocol string) bool {
	for _, rule := range plan.Rules {
		if rule.Destination == destination && rule.Port == port && rule.Protocol == protocol {
			return rule.Action == "allow"
		}
	}
	return plan.DefaultEgress == microsandboxPlanDefaultEgressAllow
}

func TestPlanMicrosandboxNetwork(t *testing.T) {
	engineEndpoint := mustEngineEndpoint(t, egress.PurposeLLMFacade, "facade.internal", 7410, egress.ProtocolHTTPS)
	declaredAllow := mustAllow(t, "api.example.com", 443, egress.ProtocolHTTPS)

	tests := []struct {
		name    string
		policy  *SandboxNetworkPolicy
		want    microsandboxNetworkPlan
		wantErr bool
	}{
		{
			name:   "undeclared policy keeps egress open",
			policy: nil,
			want: microsandboxNetworkPlan{
				DefaultEgress:    microsandboxPlanDefaultEgressAllow,
				RebindProtection: true,
			},
		},
		{
			name: "declared allow renders no enforceful rules",
			policy: &SandboxNetworkPolicy{
				Default: egress.Allow,
				Allow:   []egress.AllowEntry{declaredAllow},
			},
			want: microsandboxNetworkPlan{
				DefaultEgress:    microsandboxPlanDefaultEgressAllow,
				RebindProtection: true,
			},
		},
		{
			name: "deny renders engine endpoints first then declared entries",
			policy: &SandboxNetworkPolicy{
				Default:         egress.Deny,
				Allow:           []egress.AllowEntry{declaredAllow},
				EngineEndpoints: []egress.EngineEndpoint{engineEndpoint},
				DenyDomains:     []string{"ads.example.com", "evil.example.com"},
			},
			want: microsandboxNetworkPlan{
				DefaultEgress: microsandboxPlanDefaultEgressDeny,
				Rules: []microsandboxNetworkRule{
					{Action: "allow", Destination: "facade.internal", Port: "7410", Protocol: "tcp"},
					{Action: "allow", Destination: "api.example.com", Port: "443", Protocol: "tcp"},
				},
				DenyDomains:      []string{"ads.example.com", "evil.example.com"},
				RebindProtection: true,
			},
		},
		{
			name: "single leading wildcard becomes the SDK domain suffix",
			policy: &SandboxNetworkPolicy{
				Default: egress.Deny,
				Allow:   []egress.AllowEntry{mustAllow(t, "*.example.com", 443, egress.ProtocolHTTPS)},
			},
			want: microsandboxNetworkPlan{
				DefaultEgress: microsandboxPlanDefaultEgressDeny,
				Rules: []microsandboxNetworkRule{
					{Action: "allow", Destination: ".example.com", Port: "443", Protocol: "tcp"},
				},
				RebindProtection: true,
			},
		},
		{
			name: "declared UDP and any transports map to the SDK L4 values",
			policy: &SandboxNetworkPolicy{
				Default: egress.Deny,
				Allow: []egress.AllowEntry{
					mustAllowTransport(t, "dns.example.com", 53, egress.ProtocolAny, egress.TransportUDP),
					mustAllowTransport(t, "raw.example.com", 9000, egress.ProtocolAny, egress.TransportAny),
				},
			},
			want: microsandboxNetworkPlan{
				DefaultEgress: microsandboxPlanDefaultEgressDeny,
				Rules: []microsandboxNetworkRule{
					{Action: "allow", Destination: "dns.example.com", Port: "53", Protocol: "udp"},
					// Transport any expands to TCP and UDP rather than the SDK
					// wildcard, which would also admit ICMP.
					{Action: "allow", Destination: "raw.example.com", Port: "9000", Protocol: "tcp"},
					{Action: "allow", Destination: "raw.example.com", Port: "9000", Protocol: "udp"},
				},
				RebindProtection: true,
			},
		},
		{
			name: "transport any with a concrete internal protocol narrows to that protocol",
			policy: &SandboxNetworkPolicy{
				Default: egress.Deny,
				Allow: []egress.AllowEntry{
					mustAllowTransport(t, "dns.example.com", 53, egress.ProtocolUDP, egress.TransportAny),
					mustAllowTransport(t, "api.example.com", 443, egress.ProtocolHTTPS, egress.TransportAny),
				},
			},
			want: microsandboxNetworkPlan{
				DefaultEgress: microsandboxPlanDefaultEgressDeny,
				Rules: []microsandboxNetworkRule{
					{Action: "allow", Destination: "dns.example.com", Port: "53", Protocol: "udp"},
					{Action: "allow", Destination: "api.example.com", Port: "443", Protocol: "tcp"},
				},
				RebindProtection: true,
			},
		},
		{
			name: "allow default with a denial renders the denial ahead of the open default",
			policy: &SandboxNetworkPolicy{
				Default: egress.Allow,
				Deny:    []egress.DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: egress.ProtocolTCP}},
			},
			want: microsandboxNetworkPlan{
				DefaultEgress: microsandboxPlanDefaultEgressAllow,
				Rules: []microsandboxNetworkRule{
					{Action: "deny", Destination: "metadata.example.com", Port: "80", Protocol: "tcp"},
					// No udp or any transport entry opts UDP in: the compiled
					// policy refuses UDP under the allow-all default, so the
					// filter refuses it too instead of inheriting the open
					// SDK default.
					{Action: "deny", Destination: "*", Port: "1-65535", Protocol: "udp"},
				},
				RebindProtection: true,
			},
		},
		{
			name: "allow default with an explicit UDP opt-in does not add the implicit UDP denial",
			policy: &SandboxNetworkPolicy{
				Default: egress.Allow,
				Allow:   []egress.AllowEntry{mustAllowTransport(t, "dns.example.com", 53, egress.ProtocolAny, egress.TransportUDP)},
				Deny:    []egress.DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: egress.ProtocolTCP}},
			},
			want: microsandboxNetworkPlan{
				DefaultEgress: microsandboxPlanDefaultEgressAllow,
				Rules: []microsandboxNetworkRule{
					{Action: "deny", Destination: "metadata.example.com", Port: "80", Protocol: "tcp"},
				},
				RebindProtection: true,
			},
		},
		{
			name: "empty default with a denial renders the normalized allow default and implicit UDP denial",
			policy: &SandboxNetworkPolicy{
				Default: "",
				Deny:    []egress.DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: egress.ProtocolTCP}},
			},
			want: microsandboxNetworkPlan{
				DefaultEgress: microsandboxPlanDefaultEgressAllow,
				Rules: []microsandboxNetworkRule{
					{Action: "deny", Destination: "metadata.example.com", Port: "80", Protocol: "tcp"},
					// Validate accepts an empty default as Allow; the compiled
					// policy normalizes it the same way and adds its implicit
					// UDP refusal unless a udp or any entry opts in.
					{Action: "deny", Destination: "*", Port: "1-65535", Protocol: "udp"},
				},
				RebindProtection: true,
			},
		},
		{
			name: "empty default with an explicit UDP opt-in omits the implicit UDP denial",
			policy: &SandboxNetworkPolicy{
				Default: "",
				Allow:   []egress.AllowEntry{mustAllowTransport(t, "dns.example.com", 53, egress.ProtocolAny, egress.TransportUDP)},
				Deny:    []egress.DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: egress.ProtocolTCP}},
			},
			want: microsandboxNetworkPlan{
				DefaultEgress: microsandboxPlanDefaultEgressAllow,
				Rules: []microsandboxNetworkRule{
					{Action: "deny", Destination: "metadata.example.com", Port: "80", Protocol: "tcp"},
				},
				RebindProtection: true,
			},
		},
		{
			name:   "empty default alone renders the permissive plan",
			policy: &SandboxNetworkPolicy{},
			want: microsandboxNetworkPlan{
				DefaultEgress:    microsandboxPlanDefaultEgressAllow,
				RebindProtection: true,
			},
		},
		{
			name: "allowlist with a denial keeps engine endpoints first and denials before allowances",
			policy: &SandboxNetworkPolicy{
				Default:         egress.Deny,
				Allow:           []egress.AllowEntry{declaredAllow},
				Deny:            []egress.DenyEntry{{Host: "api.example.com", Port: 443, Protocol: egress.ProtocolHTTPS}},
				EngineEndpoints: []egress.EngineEndpoint{engineEndpoint},
			},
			want: microsandboxNetworkPlan{
				DefaultEgress: microsandboxPlanDefaultEgressDeny,
				Rules: []microsandboxNetworkRule{
					{Action: "allow", Destination: "facade.internal", Port: "7410", Protocol: "tcp"},
					{Action: "deny", Destination: "api.example.com", Port: "443", Protocol: "tcp"},
					{Action: "allow", Destination: "api.example.com", Port: "443", Protocol: "tcp"},
				},
				RebindProtection: true,
			},
		},
		{
			name: "an inexpressible host pattern is rejected",
			policy: &SandboxNetworkPolicy{
				Default: egress.Deny,
				Allow:   []egress.AllowEntry{{Host: "*.*.example.com", Port: 443, Protocol: egress.ProtocolHTTPS}},
			},
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan, err := planMicrosandboxNetwork(test.policy, true)
			if test.wantErr {
				if err == nil {
					t.Fatalf("planMicrosandboxNetwork() error = nil, want an error; plan = %+v", plan)
				}
				return
			}
			if err != nil {
				t.Fatalf("planMicrosandboxNetwork() error = %v", err)
			}
			if !reflect.DeepEqual(plan, test.want) {
				t.Fatalf("planMicrosandboxNetwork() = %+v, want %+v", plan, test.want)
			}
			if !plan.RebindProtection {
				t.Fatal("plan.RebindProtection = false, want true (DNS rebind protection must stay enabled)")
			}
		})
	}
}

// planAllowsEndpoint evaluates one rendered plan for an exact endpoint the way
// its ordered rules apply: the first matching rule decides and unmatched
// traffic falls through to the plan's default. It is a test helper for
// comparing the plan with the compiled decision model, not a second production
// decision engine.
func planAllowsEndpoint(plan microsandboxNetworkPlan, host string, port int, protocol egress.Protocol) bool {
	ruleProtocol := "tcp"
	if protocol == egress.ProtocolUDP {
		ruleProtocol = "udp"
	}
	destination := strings.ToLower(host)
	portText := strconv.Itoa(port)
	for _, rule := range plan.Rules {
		if rule.Protocol != ruleProtocol {
			continue
		}
		if rule.Port != portText && rule.Port != "*" && rule.Port != "1-65535" {
			continue
		}
		switch {
		case rule.Destination == "*":
		case rule.Destination == destination:
		case strings.HasPrefix(rule.Destination, "."):
			suffix := strings.TrimPrefix(rule.Destination, ".")
			if destination == suffix || !strings.HasSuffix(destination, rule.Destination) {
				continue
			}
		default:
			continue
		}
		return rule.Action == "allow"
	}
	return plan.DefaultEgress == microsandboxPlanDefaultEgressAllow
}

// TestPlanMicrosandboxNetworkMatchesCompiledPolicyForEmptyDefault pins that a
// zero/empty Default is the normalized Allow the compiled egress policy uses,
// not a value that skips the implicit UDP refusal. Validate accepts the empty
// string, so without this guard a denial under an empty default would render
// an SDK plan that admits UDP while the compiled policy refuses it.
func TestPlanMicrosandboxNetworkMatchesCompiledPolicyForEmptyDefault(t *testing.T) {
	tcpDeny := egress.DenyEntry{Host: "metadata.example.com", Port: 80, Protocol: egress.ProtocolTCP}
	udpAllow := egress.AllowEntry{Host: "dns.example.com", Port: 53, Protocol: egress.ProtocolAny, Transport: egress.TransportUDP}
	udpDeny := egress.DenyEntry{Host: "blocked.example.com", Port: 53, Protocol: egress.ProtocolAny, Transport: egress.TransportUDP}
	engine := mustEngineEndpoint(t, egress.PurposeLLMFacade, "facade.internal", 7410, egress.ProtocolHTTPS)
	probes := []egress.Endpoint{
		mustEndpoint(t, "api.example.com", 443, egress.ProtocolHTTPS),
		mustEndpoint(t, "metadata.example.com", 80, egress.ProtocolTCP),
		mustEndpoint(t, "other.example.com", 53, egress.ProtocolUDP),
		mustEndpoint(t, "dns.example.com", 53, egress.ProtocolUDP),
		mustEndpoint(t, "blocked.example.com", 53, egress.ProtocolUDP),
		mustEndpoint(t, "facade.internal", 7410, egress.ProtocolHTTPS),
	}
	tests := []struct {
		name   string
		policy SandboxNetworkPolicy
	}{
		{
			name: "empty default with a denial and engine endpoints",
			policy: SandboxNetworkPolicy{
				Default:         "",
				Deny:            []egress.DenyEntry{tcpDeny},
				EngineEndpoints: []egress.EngineEndpoint{engine},
			},
		},
		{
			name: "empty default with a UDP allowance opts UDP in",
			policy: SandboxNetworkPolicy{
				Default: "",
				Allow:   []egress.AllowEntry{udpAllow},
				Deny:    []egress.DenyEntry{tcpDeny},
			},
		},
		{
			name: "empty default with a UDP denial opts UDP in",
			policy: SandboxNetworkPolicy{
				Default: "",
				Deny:    []egress.DenyEntry{tcpDeny, udpDeny},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			policy := test.policy
			if err := policy.Validate(); err != nil {
				t.Fatalf("Validate() error = %v, want the empty default accepted", err)
			}
			compiled, err := SandboxNetworkEgressPolicy(policy)
			if err != nil {
				t.Fatalf("SandboxNetworkEgressPolicy() error = %v", err)
			}
			plan, err := planMicrosandboxNetwork(&policy, true)
			if err != nil {
				t.Fatalf("planMicrosandboxNetwork() error = %v", err)
			}
			wantDefault := microsandboxPlanDefaultEgressAllow
			if compiled.Default() == egress.Deny {
				wantDefault = microsandboxPlanDefaultEgressDeny
			}
			if plan.DefaultEgress != wantDefault {
				t.Fatalf("DefaultEgress = %q, want %q from the compiled policy", plan.DefaultEgress, wantDefault)
			}
			for _, probe := range probes {
				compiledResult, err := DecideSandboxNetworkEgress(policy, probe)
				if err != nil {
					t.Fatalf("DecideSandboxNetworkEgress(%s) error = %v", probe.Name(), err)
				}
				if got := planAllowsEndpoint(plan, probe.Host, probe.Port, probe.Protocol); got != compiledResult.Allowed() {
					t.Fatalf("plan decision for %s = %v, compiled decision = %v (rule %q); plan %+v",
						probe.Name(), got, compiledResult.Allowed(), compiledResult.RuleID, plan)
				}
			}
		})
	}
}

// TestPlanMicrosandboxDenyPermitsEngineEndpointsAndBlocksOthers pins the
// reachability contract of default-deny: the engine-owned endpoints supplied by
// the caller stay allowed, declared allowances stay allowed, and an endpoint
// nobody declared falls through to the deny default.
func TestPlanMicrosandboxDenyPermitsEngineEndpointsAndBlocksOthers(t *testing.T) {
	policy, err := SandboxNetworkPolicyFromDeclaration(
		&egress.NetworkDeclaration{
			Default: egress.Deny,
			Allow:   []egress.AllowEntry{{Host: "api.example.com", Port: 443, Protocol: egress.ProtocolHTTPS}},
		},
		[]egress.EngineEndpoint{
			mustEngineEndpoint(t, egress.PurposeLLMFacade, "facade.internal", 7410, egress.ProtocolHTTPS),
			mustEngineEndpoint(t, egress.PurposeTelemetry, "telemetry.internal", 4318, egress.ProtocolHTTP),
		},
		nil,
	)
	if err != nil {
		t.Fatalf("SandboxNetworkPolicyFromDeclaration() error = %v", err)
	}

	plan, err := planMicrosandboxNetwork(&policy, true)
	if err != nil {
		t.Fatalf("planMicrosandboxNetwork() error = %v", err)
	}
	if plan.DefaultEgress != microsandboxPlanDefaultEgressDeny {
		t.Fatalf("DefaultEgress = %q, want %q", plan.DefaultEgress, microsandboxPlanDefaultEgressDeny)
	}
	for _, engineEndpoint := range policy.EngineEndpoints {
		if !planAllows(plan, engineEndpoint.Endpoint.Host, strconv.Itoa(engineEndpoint.Endpoint.Port), "tcp") {
			t.Fatalf("engine endpoint %+v is not permitted by plan %+v", engineEndpoint, plan)
		}
	}
	if !planAllows(plan, "api.example.com", "443", "tcp") {
		t.Fatalf("declared allowance is not permitted by plan %+v", plan)
	}
	if planAllows(plan, "exfil.example.com", "443", "tcp") {
		t.Fatalf("undeclared host is permitted by plan %+v", plan)
	}
	if planAllows(plan, "api.example.com", "8080", "tcp") {
		t.Fatalf("undeclared port is permitted by plan %+v", plan)
	}
}

func TestPlanMicrosandboxDenyListBlocksOnlyDeclaredDestinations(t *testing.T) {
	policy, err := SandboxNetworkPolicyFromDeclaration(
		&egress.NetworkDeclaration{
			Default: egress.Allow,
			Deny:    []egress.DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: egress.ProtocolTCP}},
		},
		[]egress.EngineEndpoint{mustEngineEndpoint(t, egress.PurposeLLMFacade, "facade.internal", 7410, egress.ProtocolHTTPS)},
		nil,
	)
	if err != nil {
		t.Fatalf("SandboxNetworkPolicyFromDeclaration() error = %v", err)
	}
	plan, err := planMicrosandboxNetwork(&policy, true)
	if err != nil {
		t.Fatalf("planMicrosandboxNetwork() error = %v", err)
	}
	if plan.DefaultEgress != microsandboxPlanDefaultEgressAllow {
		t.Fatalf("DefaultEgress = %q, want %q", plan.DefaultEgress, microsandboxPlanDefaultEgressAllow)
	}
	if planAllows(plan, "metadata.example.com", "80", "tcp") {
		t.Fatalf("declared denial is permitted by plan %+v", plan)
	}
	if !planAllows(plan, "public.example.com", "443", "tcp") {
		t.Fatalf("undeclared destination is denied by plan %+v", plan)
	}
	if !planAllows(plan, "facade.internal", "7410", "tcp") {
		t.Fatalf("engine endpoint is not permitted by plan %+v", plan)
	}
}

// TestPlanMicrosandboxNetworkRebindProtectionFollowsTheSetting pins that the
// daemon-level switch reaches the rendered plan instead of being hard-coded on.
// The default itself lives in pkg/config; this function must pass through
// whatever the caller resolved.
func TestPlanMicrosandboxNetworkRebindProtectionFollowsTheSetting(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		plan, err := planMicrosandboxNetwork(nil, enabled)
		if err != nil {
			t.Fatalf("planMicrosandboxNetwork(nil, %v) error = %v", enabled, err)
		}
		if plan.RebindProtection != enabled {
			t.Fatalf("plan.RebindProtection = %v, want %v", plan.RebindProtection, enabled)
		}
	}
}

// TestPlanMicrosandboxNetworkKeepsCIDRDestinations pins that a CIDR entry reaches
// the SDK as a CIDR destination. The SDK accepts a range in Destination, and the
// plan must not drop or rewrite it: dropping it would silently widen or narrow the
// declaration while the admission report claimed the allowlist was installed.
func TestPlanMicrosandboxNetworkKeepsCIDRDestinations(t *testing.T) {
	policy, err := SandboxNetworkPolicyFromDeclaration(&egress.NetworkDeclaration{
		Default: egress.Deny,
		Allow:   []egress.AllowEntry{mustAllow(t, "10.0.0.0/8", 443, egress.ProtocolAny)},
		Deny:    []egress.DenyEntry{{Host: "192.168.0.0/16", Port: 22, Protocol: egress.ProtocolTCP}},
	}, nil, nil)
	if err != nil {
		t.Fatalf("SandboxNetworkPolicyFromDeclaration() error = %v", err)
	}
	plan, err := planMicrosandboxNetwork(&policy, true)
	if err != nil {
		t.Fatalf("planMicrosandboxNetwork() error = %v", err)
	}
	want := []microsandboxNetworkRule{
		{Action: "deny", Destination: "192.168.0.0/16", Port: "22", Protocol: "tcp"},
		{Action: "allow", Destination: "10.0.0.0/8", Port: "443", Protocol: "tcp"},
	}
	if !reflect.DeepEqual(plan.Rules, want) {
		t.Fatalf("rules = %+v, want the CIDR denial before the CIDR allowance", plan.Rules)
	}
}

// TestMicrosandboxProtocols pins the transport-to-SDK mapping directly,
// including the internal-protocol fallback for an entry that carries no
// transport and the rule that no entry ever widens to the SDK's ICMP-inclusive
// wildcard.
func TestMicrosandboxProtocols(t *testing.T) {
	tests := []struct {
		name  string
		entry networkRuleEndpoint
		want  []string
	}{
		{
			name:  "omitted transport with unlabeled protocol defaults to TCP",
			entry: networkRuleEndpoint{Endpoint: egress.Endpoint{Host: "raw.example.com", Port: 9000, Protocol: egress.ProtocolAny}},
			want:  []string{"tcp"},
		},
		{
			name:  "explicit TCP stays TCP",
			entry: networkRuleEndpoint{Endpoint: egress.Endpoint{Host: "api.example.com", Port: 443, Protocol: egress.ProtocolAny}, Transport: egress.TransportTCP},
			want:  []string{"tcp"},
		},
		{
			name:  "explicit UDP renders UDP",
			entry: networkRuleEndpoint{Endpoint: egress.Endpoint{Host: "dns.example.com", Port: 53, Protocol: egress.ProtocolAny}, Transport: egress.TransportUDP},
			want:  []string{"udp"},
		},
		{
			name:  "explicit transport any and unlabeled protocol render TCP and UDP",
			entry: networkRuleEndpoint{Endpoint: egress.Endpoint{Host: "any.example.com", Port: 8080, Protocol: egress.ProtocolAny}, Transport: egress.TransportAny},
			want:  []string{"tcp", "udp"},
		},
		{
			name:  "omitted transport with internal UDP protocol keeps UDP",
			entry: networkRuleEndpoint{Endpoint: egress.Endpoint{Host: "dns.example.com", Port: 53, Protocol: egress.ProtocolUDP}},
			want:  []string{"udp"},
		},
		{
			name:  "internal HTTP protocol maps to TCP",
			entry: networkRuleEndpoint{Endpoint: egress.Endpoint{Host: "api.example.com", Port: 80, Protocol: egress.ProtocolHTTP}},
			want:  []string{"tcp"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := microsandboxProtocols(test.entry)
			if err != nil {
				t.Fatalf("microsandboxProtocols() error = %v", err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("microsandboxProtocols() = %v, want %v", got, test.want)
			}
			for _, protocol := range got {
				if protocol == "" {
					t.Fatalf("microsandboxProtocols() emitted the SDK wildcard, which includes ICMP")
				}
			}
		})
	}
}

func TestMicrosandboxDestinationKeepsCIDR(t *testing.T) {
	for _, host := range []string{"10.0.0.0/8", "2001:db8::/32"} {
		got, err := microsandboxDestination(host)
		if err != nil {
			t.Fatalf("microsandboxDestination(%q) error = %v", host, err)
		}
		if got != host {
			t.Fatalf("microsandboxDestination(%q) = %q, want the range unchanged", host, got)
		}
	}
}

// TestPlanMicrosandboxNetworkFromComposeTransport pins the whole transport
// path from the compose schema through the egress declaration into the
// Microsandbox plan: an omitted transport stays a TCP rule, an explicit UDP
// transport becomes a UDP rule, and transport any expands to TCP and UDP
// without ever using the SDK's ICMP-inclusive wildcard.
func TestPlanMicrosandboxNetworkFromComposeTransport(t *testing.T) {
	normalized, err := compose.NormalizeSandboxNetworkSpec("agents.worker.sandbox.network", &compose.SandboxNetworkSpec{
		Default: compose.SandboxNetworkDefaultDenyAll,
		Allow: []compose.SandboxNetworkAllowSpec{
			{Host: "api.example.com", Port: 443},
			{Host: "dns.example.com", Port: 53, Transport: "udp"},
			{Host: "any.example.com", Port: 9000, Transport: "any"},
		},
	})
	if err != nil {
		t.Fatalf("NormalizeSandboxNetworkSpec() error = %v", err)
	}
	declaration, err := normalized.EgressDeclaration()
	if err != nil {
		t.Fatalf("EgressDeclaration() error = %v", err)
	}
	policy, err := SandboxNetworkPolicyFromDeclaration(&declaration, nil, nil)
	if err != nil {
		t.Fatalf("SandboxNetworkPolicyFromDeclaration() error = %v", err)
	}
	plan, err := planMicrosandboxNetwork(&policy, true)
	if err != nil {
		t.Fatalf("planMicrosandboxNetwork() error = %v", err)
	}
	want := []microsandboxNetworkRule{
		{Action: "allow", Destination: "any.example.com", Port: "9000", Protocol: "tcp"},
		{Action: "allow", Destination: "any.example.com", Port: "9000", Protocol: "udp"},
		{Action: "allow", Destination: "api.example.com", Port: "443", Protocol: "tcp"},
		{Action: "allow", Destination: "dns.example.com", Port: "53", Protocol: "udp"},
	}
	if !reflect.DeepEqual(plan.Rules, want) {
		t.Fatalf("plan.Rules = %+v, want %+v", plan.Rules, want)
	}
}
