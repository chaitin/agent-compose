package driver

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	config "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/egress"
)

func TestReportAgentNetworkPolicyUndeclaredIsNotDeny(t *testing.T) {
	report, err := ReportAgentNetworkPolicy("worker", RuntimeDriverDocker, nil, NetworkPolicyReportOptions{Mediated: false, InitMediated: false, Mode: config.EgressUnenforceableWarn})
	if err != nil {
		t.Fatalf("ReportAgentNetworkPolicy() error = %v", err)
	}
	if report.Declared || report.Restricts || report.Enforced {
		t.Fatalf("report = %+v, want an undeclared policy that restricts nothing", report)
	}
	if report.Warning != "" {
		t.Fatalf("Warning = %q, want empty for an undeclared policy", report.Warning)
	}
	if report.Driver != RuntimeDriverDocker || report.Agent != "worker" {
		t.Fatalf("report identity = %+v, want agent worker on docker", report)
	}
}

func TestReportAgentNetworkPolicyAllowListWithoutDenyDoesNotRestrict(t *testing.T) {
	declaration := &egress.NetworkDeclaration{
		Default: egress.Allow,
		Allow:   []egress.AllowEntry{{Host: "api.example.com", Port: 443, Protocol: egress.ProtocolHTTPS}},
	}
	report, err := ReportAgentNetworkPolicy("worker", RuntimeDriverDocker, declaration, NetworkPolicyReportOptions{Mediated: false, InitMediated: false, Mode: config.EgressUnenforceableWarn})
	if err != nil {
		t.Fatalf("ReportAgentNetworkPolicy() error = %v", err)
	}
	if !report.Declared || report.Restricts || report.Enforced {
		t.Fatalf("report = %+v, want a declared allow-all policy that restricts nothing", report)
	}
	if report.Warning != "" {
		t.Fatalf("Warning = %q, want empty: the declaration is delivered, it just does not restrict", report.Warning)
	}
	if len(report.Allow) != 1 || report.Allow[0].Endpoint != "api.example.com:443/https" {
		t.Fatalf("Allow = %+v, want the declared https allowance", report.Allow)
	}
}

func TestReportAgentNetworkPolicyDenyListIsReported(t *testing.T) {
	declaration := &egress.NetworkDeclaration{
		Default: egress.Allow,
		Deny:    []egress.DenyEntry{{Host: "metadata.example.com", Port: 80, Protocol: egress.ProtocolTCP}},
	}
	report, err := ReportAgentNetworkPolicy("worker", RuntimeDriverDocker, declaration, NetworkPolicyReportOptions{Mediated: true, InitMediated: false, Mode: config.EgressUnenforceableWarn})
	if err != nil {
		t.Fatalf("ReportAgentNetworkPolicy() error = %v", err)
	}
	if !report.Declared || !report.Restricts || !report.Enforced || !report.Mediated {
		t.Fatalf("report = %+v, want a mediated denylist policy that restricts and is enforced", report)
	}
	if report.Enforcement.Mechanism != mechanismForwardProxy || report.Enforcement.Strength != SandboxEgressStrengthDenyList {
		t.Fatalf("Enforcement = %+v, want the forward proxy at denylist strength", report.Enforcement)
	}
	if len(report.Deny) != 1 || report.Deny[0].Endpoint != "metadata.example.com:80/tcp" {
		t.Fatalf("Deny = %+v, want the declared denial reported", report.Deny)
	}
}

func TestReportAgentNetworkPolicyMediatedDenyIsEnforced(t *testing.T) {
	declaration := &egress.NetworkDeclaration{
		Default: egress.Deny,
		Allow: []egress.AllowEntry{{
			Host: "api.example.com", Port: 443, Protocol: egress.ProtocolHTTPS,
			AllowedIPs: []string{"203.0.113.0/24"},
		}},
	}
	report, err := ReportAgentNetworkPolicy("worker", RuntimeDriverDocker, declaration, NetworkPolicyReportOptions{Mediated: true, InitMediated: true, UDP: SandboxUDPProxyRelay, Mode: config.EgressUnenforceableWarn})
	if err != nil {
		t.Fatalf("ReportAgentNetworkPolicy() error = %v", err)
	}
	if !report.Restricts || !report.Enforced || !report.Mediated {
		t.Fatalf("report = %+v, want an enforced, mediated default-deny policy", report)
	}
	if report.Enforcement.Mechanism != mechanismForwardProxy || report.Enforcement.Strength != SandboxEgressStrengthAllowList {
		t.Fatalf("Enforcement = %+v, want the forward proxy at allowlist strength", report.Enforcement)
	}
	if len(report.Unapplied) != 0 || report.Warning != "" {
		t.Fatalf("report = %+v, want nothing unapplied: the proxy resolves the destination itself", report)
	}
	if len(report.Allow) != 1 || len(report.Allow[0].AllowedIPs) != 1 || report.Allow[0].AllowedIPs[0] != "203.0.113.0/24" {
		t.Fatalf("Allow = %+v, want the declared address range reported", report.Allow)
	}
}

func TestReportAgentNetworkPolicyNamesWhatTheMechanismLeavesUnapplied(t *testing.T) {
	tests := []struct {
		name         string
		driver       string
		mediated     bool
		mode         config.EgressUnenforceablePolicy
		declaration  *egress.NetworkDeclaration
		wantEnforced bool
		wantWarning  []string
	}{
		{
			name:   "a driver without an egress surface enforces nothing",
			driver: RuntimeDriverDocker,
			mode:   config.EgressUnenforceableWarn,
			wantWarning: []string{
				"will not enforce this declaration on driver \"docker\"",
				"no egress filter is installed by this driver",
				"EGRESS_UNENFORCEABLE_POLICY=warn",
			},
		},
		{
			name:   "refuse mode states the refusal it would produce",
			driver: RuntimeDriverK8s,
			mode:   config.EgressUnenforceableRefuse,
			wantWarning: []string{
				"EGRESS_UNENFORCEABLE_POLICY=refuse",
			},
		},
		{
			name:         "a driver that applies destinations but not addresses says so",
			driver:       RuntimeDriverMicrosandbox,
			mode:         config.EgressUnenforceableWarn,
			wantEnforced: true,
			wantWarning: []string{
				"does not constrain which addresses",
			},
		},
		{
			// The creation path refuses exactly this gap in refuse mode, so the
			// report must not answer Enforced for a sandbox that never starts.
			name:         "refuse mode does not present a refused declaration as enforced",
			driver:       RuntimeDriverMicrosandbox,
			mode:         config.EgressUnenforceableRefuse,
			wantEnforced: false,
			wantWarning: []string{
				"EGRESS_UNENFORCEABLE_POLICY=refuse",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			declaration := &egress.NetworkDeclaration{
				Default: egress.Deny,
				Allow: []egress.AllowEntry{{
					Host: "api.example.com", Port: 443, Protocol: egress.ProtocolHTTPS,
					AllowedIPs: []string{"203.0.113.0/24"},
				}},
			}
			report, err := ReportAgentNetworkPolicy("worker", test.driver, declaration, NetworkPolicyReportOptions{Mediated: test.mediated, InitMediated: false, Mode: test.mode})
			if err != nil {
				t.Fatalf("ReportAgentNetworkPolicy() error = %v", err)
			}
			if report.Enforced != test.wantEnforced {
				t.Fatalf("Enforced = %v, want %v (%s)", report.Enforced, test.wantEnforced, report.Warning)
			}
			if len(report.Unapplied) == 0 {
				t.Fatalf("Unapplied is empty, want the parts the mechanism leaves: %+v", report)
			}
			for _, want := range test.wantWarning {
				if !strings.Contains(report.Warning, want) {
					t.Fatalf("Warning = %q, want it to contain %q", report.Warning, want)
				}
			}
		})
	}
}

// TestReportAgentNetworkPolicyRefusesAnInvalidDeclaration pins that the report
// cannot describe a policy the decision model would reject.
func TestReportAgentNetworkPolicyRefusesAnInvalidDeclaration(t *testing.T) {
	declaration := &egress.NetworkDeclaration{
		Default: egress.Deny,
		Allow:   []egress.AllowEntry{{Host: "bad host", Port: 443, Protocol: egress.ProtocolHTTPS}},
	}
	if _, err := ReportAgentNetworkPolicy("worker", RuntimeDriverDocker, declaration, NetworkPolicyReportOptions{Mediated: true, InitMediated: false, Mode: config.EgressUnenforceableWarn}); err == nil {
		t.Fatal("ReportAgentNetworkPolicy() error = nil, want a validation error")
	}
}

// TestAdmissionReportAgreesWithTheCreationGate pins the invariant both entry
// points are supposed to satisfy: in refuse mode, a report that answers Enforced
// and a gate that lets the sandbox start must return the same answer for the
// same declaration. The two share the declaration and the enforcement
// descriptors, so a gap either one learns to see has to reach the other.
func TestAdmissionReportAgreesWithTheCreationGate(t *testing.T) {
	engineEndpoints := []egress.EngineEndpoint{
		mustEngineEndpoint(t, egress.PurposeLLMFacade, "facade.internal", 7410, egress.ProtocolHTTPS),
	}
	declarations := map[string]egress.NetworkDeclaration{
		"a name allowance": {
			Default: egress.Deny,
			Allow:   []egress.AllowEntry{{Host: "api.example.com", Port: 443, Protocol: egress.ProtocolHTTPS}},
		},
		"an address-constrained allowance": {
			Default: egress.Deny,
			Allow: []egress.AllowEntry{{
				Host: "api.example.com", Port: 443, Protocol: egress.ProtocolHTTPS,
				AllowedIPs: []string{"203.0.113.0/24"},
			}},
		},
		"a UDP allowance": {
			Default: egress.Deny,
			Allow:   []egress.AllowEntry{{Host: "dns.example.com", Port: 53, Protocol: egress.ProtocolAny, Transport: egress.TransportUDP}},
		},
		"an any-transport allowance": {
			Default: egress.Deny,
			Allow:   []egress.AllowEntry{{Host: "api.example.com", Port: 443, Protocol: egress.ProtocolAny, Transport: egress.TransportAny}},
		},
		"a UDP denial": {
			Default: egress.Allow,
			Deny:    []egress.DenyEntry{{Host: "blocked.example.com", Port: 53, Protocol: egress.ProtocolAny, Transport: egress.TransportUDP}},
		},
	}
	drivers := []string{RuntimeDriverDocker, RuntimeDriverBoxlite, RuntimeDriverMicrosandbox, RuntimeDriverK8s, "mystery"}
	udpModes := []SandboxUDPEnforcement{SandboxUDPUnenforced, SandboxUDPProxyRelay, SandboxUDPDriverPolicy, SandboxUDPRefused}
	for name, declaration := range declarations {
		for _, driver := range drivers {
			for _, mediated := range []bool{false, true} {
				for _, udp := range udpModes {
					t.Run(fmt.Sprintf("%s/%s/mediated=%t/udp=%q", name, driver, mediated, udp), func(t *testing.T) {
						policy, err := SandboxNetworkPolicyFromDeclaration(&declaration, engineEndpoints, nil)
						if err != nil {
							t.Fatalf("SandboxNetworkPolicyFromDeclaration() error = %v", err)
						}
						policy.MediatedByForwardProxy = mediated
						gateErr := RequireSandboxNetworkEnforcementOnPath(driver, "sandbox-1", &policy, udp, config.EgressUnenforceableRefuse)
						report, err := ReportAgentNetworkPolicy("worker", driver, &declaration, NetworkPolicyReportOptions{
							Mediated: mediated, InitMediated: false, UDP: udp, Mode: config.EgressUnenforceableRefuse,
						})
						if err != nil {
							t.Fatalf("ReportAgentNetworkPolicy() error = %v", err)
						}
						if report.Enforced == (gateErr != nil) {
							t.Fatalf("report.Enforced = %v while the creation gate returned %v; the two entries disagree about whether this declaration is applied",
								report.Enforced, gateErr)
						}
					})
				}
			}
		}
	}
}

// TestAdmissionReportCannotSeeUnappliedDenyDomains characterizes the one input
// the two entries cannot share: the creation gate reads the driver-boundary
// policy's deny domains and refuses a mediated sandbox whose driver does not
// deliver them, while the report reads only the declaration, which has no field
// for them. No project can reach this state — the compose schema declares no
// deny domains and every production path builds the policy with none — so this
// pins today's answer rather than a behavior an operator can hit. Making deny
// domains declarable has to extend ReportAgentNetworkPolicy, and this test fails
// when that happens so the two entries are changed together.
func TestAdmissionReportCannotSeeUnappliedDenyDomains(t *testing.T) {
	declaration := egress.NetworkDeclaration{
		Default: egress.Deny,
		Allow:   []egress.AllowEntry{{Host: "api.example.com", Port: 443, Protocol: egress.ProtocolHTTPS}},
	}
	policy, err := SandboxNetworkPolicyFromDeclaration(&declaration, nil, []string{"metadata.example"})
	if err != nil {
		t.Fatalf("SandboxNetworkPolicyFromDeclaration() error = %v", err)
	}
	policy.MediatedByForwardProxy = true
	if err := RequireSandboxNetworkEnforcementOnPath(RuntimeDriverDocker, "sandbox-1", &policy, SandboxUDPProxyRelay, config.EgressUnenforceableRefuse); !errors.Is(err, ErrSandboxNetworkEnforcementUnavailable) {
		t.Fatalf("creation gate error = %v, want the unapplied deny domains refused", err)
	}

	report, err := ReportAgentNetworkPolicy("worker", RuntimeDriverDocker, &declaration, NetworkPolicyReportOptions{Mediated: true, InitMediated: true, UDP: SandboxUDPProxyRelay, Mode: config.EgressUnenforceableRefuse})
	if err != nil {
		t.Fatalf("ReportAgentNetworkPolicy() error = %v", err)
	}
	if !report.Enforced || len(report.Unapplied) != 0 || report.Warning != "" {
		t.Fatalf("report = %+v: the report now accounts for deny domains, so this characterization test must be replaced by an assertion that it agrees with the creation gate", report)
	}
}

// TestReportAgentNetworkPolicyNamesEveryMechanism pins that a mediated
// Microsandbox sandbox does not hide the driver's own filter behind the proxy
// label: both mechanisms apply part of the declaration, so both are named.
func TestReportAgentNetworkPolicyNamesEveryMechanism(t *testing.T) {
	declaration := &egress.NetworkDeclaration{
		Default: egress.Deny,
		Allow: []egress.AllowEntry{{
			Host: "api.example.com", Port: 443, Protocol: egress.ProtocolHTTPS,
			AllowedIPs: []string{"203.0.113.0/24"},
		}},
	}
	report, err := ReportAgentNetworkPolicy("worker", RuntimeDriverMicrosandbox, declaration, NetworkPolicyReportOptions{Mediated: true, InitMediated: false, UDP: SandboxUDPDriverPolicy, Mode: config.EgressUnenforceableWarn})
	if err != nil {
		t.Fatalf("ReportAgentNetworkPolicy() error = %v", err)
	}
	if got, want := report.Mechanisms, []string{mechanismSDKNetworkPolicy, mechanismForwardProxy}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("Mechanisms = %v, want %v", got, want)
	}
	if len(report.Limitations) < 2 {
		t.Fatalf("Limitations = %v, want the proxy-bypass and allowed_ips limits", report.Limitations)
	}
	if !strings.Contains(strings.Join(report.Limitations, " "), "allowed_ips") {
		t.Fatalf("Limitations = %v, want the driver's allowed_ips gap", report.Limitations)
	}
	if len(report.Unapplied) == 0 || !strings.Contains(strings.Join(report.Unapplied, " "), "bypasses the forward proxy") {
		t.Fatalf("Unapplied = %v, want the bypass-only address gap", report.Unapplied)
	}
}

func TestReportAgentNetworkPolicyNamesSandboxInitMediation(t *testing.T) {
	declaration := &egress.NetworkDeclaration{
		Default: egress.Deny,
		Allow:   []egress.AllowEntry{{Host: "allowed.example", Port: 443, Protocol: egress.ProtocolHTTPS}},
	}
	report, err := ReportAgentNetworkPolicy("worker", RuntimeDriverDocker, declaration, NetworkPolicyReportOptions{Mediated: true, InitMediated: true, UDP: SandboxUDPProxyRelay, Mode: config.EgressUnenforceableWarn})
	if err != nil {
		t.Fatalf("ReportAgentNetworkPolicy() error = %v", err)
	}
	if !report.Enforced || !report.Mediated {
		t.Fatalf("report = %+v, want an enforced mediated declaration", report)
	}
	if !slices.Contains(report.Mechanisms, mechanismSeccompRedirect) {
		t.Fatalf("mechanisms = %v, want %q", report.Mechanisms, mechanismSeccompRedirect)
	}
	limitations := strings.Join(report.Limitations, "\n")
	for _, want := range []string{"sandbox init", "not explicitly enabled", "default deny covers UDP", "opaque L4", "QUIC man-in-the-middle", "policy resolver"} {
		if !strings.Contains(limitations, want) {
			t.Fatalf("limitations = %v, want it to state %q", report.Limitations, want)
		}
	}
	if strings.Contains(limitations, "can still send UDP directly") || strings.Contains(limitations, "non-DNS UDP is refused") ||
		strings.Contains(limitations, "unconnected external UDP") || strings.Contains(limitations, "sendmmsg") ||
		strings.Contains(limitations, "connected UDP") {
		t.Fatalf("limitations = %v, want no stale sendmmsg bypass or blanket UDP refusal claim", report.Limitations)
	}
}

// TestReportAgentNetworkPolicyDisclosesUDPConstraints pins how each UDP
// capability is accounted for: applied UDP rules carry their L4 limits, and a
// path that cannot apply UDP says which declared rules it leaves unapplied
// instead of treating an any-transport or UDP entry as TCP.
func TestReportAgentNetworkPolicyDisclosesUDPConstraints(t *testing.T) {
	udpAllow := egress.AllowEntry{Host: "dns.example.com", Port: 53, Protocol: egress.ProtocolAny, Transport: egress.TransportUDP}
	udpAllowAny := egress.AllowEntry{Host: "quic.example.com", Port: 443, Protocol: egress.ProtocolAny, Transport: egress.TransportAny}
	udpDeny := egress.DenyEntry{Host: "blocked.example.com", Port: 53, Protocol: egress.ProtocolAny, Transport: egress.TransportUDP}
	tests := []struct {
		name            string
		driver          string
		options         NetworkPolicyReportOptions
		declaration     *egress.NetworkDeclaration
		wantEnforced    bool
		wantUnapplied   []string
		wantWarning     []string
		wantLimitations []string
	}{
		{
			name:   "UDP relay applies UDP allowances",
			driver: RuntimeDriverDocker,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: true, UDP: SandboxUDPProxyRelay, Mode: config.EgressUnenforceableWarn,
			},
			declaration:  &egress.NetworkDeclaration{Default: egress.Deny, Allow: []egress.AllowEntry{udpAllow}},
			wantEnforced: true,
			wantLimitations: []string{
				"explicitly enables UDP",
				"UDP is relayed through the forward proxy",
				"opaque L4",
				"no payload inspection",
				"QUIC man-in-the-middle",
				"policy resolver",
			},
		},
		{
			name:   "proxy-only leaves UDP allowances and denials unapplied",
			driver: RuntimeDriverDocker,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: false, UDP: SandboxUDPUnenforced, Mode: config.EgressUnenforceableWarn,
			},
			declaration: &egress.NetworkDeclaration{
				Default: egress.Deny,
				Allow:   []egress.AllowEntry{udpAllow, udpAllowAny},
				Deny:    []egress.DenyEntry{udpDeny},
			},
			wantEnforced:  true,
			wantUnapplied: []string{"UDP constraints in the declared allowances", "UDP constraints in the declared denials"},
			wantWarning:   []string{"applies the declaration, but not"},
			wantLimitations: []string{
				"UDP is not relayed through the forward proxy",
				"not applied to UDP traffic",
			},
		},
		{
			name:   "proxy-only refuses declared UDP rules in refuse mode",
			driver: RuntimeDriverDocker,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: false, UDP: SandboxUDPUnenforced, Mode: config.EgressUnenforceableRefuse,
			},
			declaration:   &egress.NetworkDeclaration{Default: egress.Deny, Allow: []egress.AllowEntry{udpAllowAny}},
			wantEnforced:  false,
			wantUnapplied: []string{"UDP constraints in the declared allowances"},
			wantWarning:   []string{"does not apply", "refused", "EGRESS_UNENFORCEABLE_POLICY=refuse"},
		},
		{
			name:   "supervisor no-NIC relays UDP allowances through the proxy",
			driver: RuntimeDriverDocker,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: true, UDP: SandboxUDPProxyRelay, Mode: config.EgressUnenforceableWarn,
			},
			declaration:  &egress.NetworkDeclaration{Default: egress.Deny, Allow: []egress.AllowEntry{udpAllow}},
			wantEnforced: true,
			wantLimitations: []string{
				"explicitly enables UDP",
				"UDP is relayed through the forward proxy",
				"independent supervisor",
				"current supervisor and daemon pair",
				"fails closed against an older supervisor",
			},
		},
		{
			name:   "supervisor no-NIC relays UDP denials through the proxy",
			driver: RuntimeDriverDocker,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: true, UDP: SandboxUDPProxyRelay, Mode: config.EgressUnenforceableRefuse,
			},
			declaration:  &egress.NetworkDeclaration{Default: egress.Allow, Deny: []egress.DenyEntry{udpDeny}},
			wantEnforced: true,
			wantLimitations: []string{
				"explicitly enables UDP",
				"independent supervisor",
				"current supervisor and daemon pair",
			},
		},
		{
			name:   "driver network filter applies UDP",
			driver: RuntimeDriverMicrosandbox,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: false, UDP: SandboxUDPDriverPolicy, Mode: config.EgressUnenforceableWarn,
			},
			declaration:  &egress.NetworkDeclaration{Default: egress.Deny, Allow: []egress.AllowEntry{udpAllow}},
			wantEnforced: true,
			wantLimitations: []string{
				"maps declared UDP and any-transport entries",
				"not been separately verified",
			},
		},
		{
			name:   "proxy-only BoxLite does not apply UDP",
			driver: RuntimeDriverBoxlite,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: false, UDP: SandboxUDPUnenforced, Mode: config.EgressUnenforceableWarn,
			},
			declaration:   &egress.NetworkDeclaration{Default: egress.Deny, Allow: []egress.AllowEntry{udpAllow}},
			wantEnforced:  true,
			wantUnapplied: []string{"UDP constraints in the declared allowances"},
			wantWarning:   []string{"applies the declaration, but not"},
			wantLimitations: []string{
				"UDP is not relayed through the forward proxy",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			report, err := ReportAgentNetworkPolicy("worker", test.driver, test.declaration, test.options)
			if err != nil {
				t.Fatalf("ReportAgentNetworkPolicy() error = %v", err)
			}
			if report.Enforced != test.wantEnforced {
				t.Fatalf("Enforced = %v, want %v (warning %q)", report.Enforced, test.wantEnforced, report.Warning)
			}
			unapplied := strings.Join(report.Unapplied, "\n")
			for _, want := range test.wantUnapplied {
				if !strings.Contains(unapplied, want) {
					t.Fatalf("Unapplied = %v, want it to contain %q", report.Unapplied, want)
				}
			}
			for _, want := range test.wantWarning {
				if !strings.Contains(report.Warning, want) {
					t.Fatalf("Warning = %q, want it to contain %q", report.Warning, want)
				}
			}
			limitations := strings.Join(report.Limitations, "\n")
			for _, want := range test.wantLimitations {
				if !strings.Contains(limitations, want) {
					t.Fatalf("Limitations = %v, want it to contain %q", report.Limitations, want)
				}
			}
		})
	}
}

// TestReportAgentNetworkPolicyNamesDockerInternalNetwork pins the admission
// disclosure for the strict Docker profile: it names the network-namespace
// layer and states exactly which destinations that layer still admits.
func TestReportAgentNetworkPolicyNamesDockerInternalNetwork(t *testing.T) {
	declaration := &egress.NetworkDeclaration{Default: egress.Deny}
	report, err := ReportAgentNetworkPolicy("worker", RuntimeDriverDocker, declaration, NetworkPolicyReportOptions{
		Mediated:              true,
		DockerInternalNetwork: true,
		Mode:                  config.EgressUnenforceableWarn,
	})
	if err != nil {
		t.Fatalf("ReportAgentNetworkPolicy() error = %v", err)
	}
	if !slices.Contains(report.Mechanisms, mechanismDockerInternalNetwork) {
		t.Fatalf("mechanisms = %v, want %q", report.Mechanisms, mechanismDockerInternalNetwork)
	}
	limitations := strings.Join(report.Limitations, "\n")
	for _, want := range []string{"host bridge gateway", "outside sandbox init", "embedded DNS"} {
		if !strings.Contains(limitations, want) {
			t.Fatalf("limitations = %v, want it to disclose %q", report.Limitations, want)
		}
	}
	if !report.Enforced {
		t.Fatalf("report = %+v, want the mediated declaration enforced", report)
	}
}

func TestReportAgentNetworkPolicyOmitsDockerInternalNetworkWhenNotSelected(t *testing.T) {
	declaration := &egress.NetworkDeclaration{Default: egress.Deny}
	report, err := ReportAgentNetworkPolicy("worker", RuntimeDriverDocker, declaration, NetworkPolicyReportOptions{
		Mediated:              true,
		DockerInternalNetwork: false,
		Mode:                  config.EgressUnenforceableWarn,
	})
	if err != nil {
		t.Fatalf("ReportAgentNetworkPolicy() error = %v", err)
	}
	if slices.Contains(report.Mechanisms, mechanismDockerInternalNetwork) {
		t.Fatalf("mechanisms = %v, want no %q when the profile is not selected", report.Mechanisms, mechanismDockerInternalNetwork)
	}
}

// TestReportAgentNetworkPolicyUDPOptInAndImplicitDefaultDeny pins how admission
// distinguishes the two UDP defaults. A default: allow-all declaration with no
// udp or any transport entry does not opt into UDP, so its report states that
// UDP remains refused and its implicit refusal is not a declared gap. A
// default: deny-all declaration denies UDP even with no explicit UDP entry, so
// a path that does not apply UDP leaves that default deny unapplied, while a
// path that refuses external UDP satisfies it.
func TestReportAgentNetworkPolicyUDPOptInAndImplicitDefaultDeny(t *testing.T) {
	udpAllow := egress.AllowEntry{Host: "dns.example.com", Port: 53, Protocol: egress.ProtocolAny, Transport: egress.TransportUDP}
	udpDeny := egress.DenyEntry{Host: "blocked.example.com", Port: 53, Protocol: egress.ProtocolAny, Transport: egress.TransportUDP}
	tcpDeny := egress.DenyEntry{Host: "metadata.example.com", Port: 80, Protocol: egress.ProtocolAny}
	allowAllTCPDeny := &egress.NetworkDeclaration{Default: egress.Allow, Deny: []egress.DenyEntry{tcpDeny}}
	allowAllUDPAllow := &egress.NetworkDeclaration{Default: egress.Allow, Allow: []egress.AllowEntry{udpAllow}}
	allowAllUDPDeny := &egress.NetworkDeclaration{Default: egress.Allow, Deny: []egress.DenyEntry{udpDeny}}
	defaultDenyTCPAllow := &egress.NetworkDeclaration{
		Default: egress.Deny,
		Allow:   []egress.AllowEntry{{Host: "api.example.com", Port: 443, Protocol: egress.ProtocolHTTPS}},
	}
	tests := []struct {
		name            string
		driver          string
		declaration     *egress.NetworkDeclaration
		options         NetworkPolicyReportOptions
		wantEnforced    bool
		wantUnapplied   []string
		wantWarning     []string
		wantLimitations []string
	}{
		{
			name:        "old allow-all with a TCP deny keeps UDP refused on a relay path",
			driver:      RuntimeDriverDocker,
			declaration: allowAllTCPDeny,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: true, UDP: SandboxUDPProxyRelay, Mode: config.EgressUnenforceableRefuse,
			},
			wantEnforced: true,
			wantLimitations: []string{
				"not explicitly enabled",
				"allow-all default, UDP remains refused",
				"refuses UDP through this relay",
				"UDP is relayed through the forward proxy",
				"opaque L4",
				"QUIC man-in-the-middle",
			},
		},
		{
			name:        "old allow-all with a TCP deny is not refused for its implicit UDP refusal on a proxy-only path",
			driver:      RuntimeDriverDocker,
			declaration: allowAllTCPDeny,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: false, UDP: SandboxUDPUnenforced, Mode: config.EgressUnenforceableRefuse,
			},
			wantEnforced: true,
			wantLimitations: []string{
				"not explicitly enabled",
				"UDP is not relayed through the forward proxy",
			},
		},
		{
			name:        "an explicit UDP allowance opts allow-all into UDP",
			driver:      RuntimeDriverDocker,
			declaration: allowAllUDPAllow,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: true, UDP: SandboxUDPProxyRelay, Mode: config.EgressUnenforceableRefuse,
			},
			wantEnforced: false,
			wantLimitations: []string{
				"explicitly enables UDP",
				"restricts no destination",
			},
		},
		{
			name:        "an explicit UDP denial opts in and is unapplied on a proxy-only path",
			driver:      RuntimeDriverDocker,
			declaration: allowAllUDPDeny,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: false, UDP: SandboxUDPUnenforced, Mode: config.EgressUnenforceableRefuse,
			},
			wantEnforced:  false,
			wantUnapplied: []string{"UDP constraints in the declared denials"},
			wantWarning:   []string{"does not apply", "refused"},
			wantLimitations: []string{
				"explicitly enables UDP",
				"UDP is not relayed through the forward proxy",
			},
		},
		{
			name:        "implicit default deny over UDP is an unapplied gap on a proxy-only path",
			driver:      RuntimeDriverDocker,
			declaration: defaultDenyTCPAllow,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: false, UDP: SandboxUDPUnenforced, Mode: config.EgressUnenforceableRefuse,
			},
			wantEnforced:  false,
			wantUnapplied: []string{"the default deny over UDP traffic"},
			wantWarning:   []string{"does not apply the default deny over UDP traffic", "refused"},
			wantLimitations: []string{
				"not explicitly enabled",
				"default deny covers UDP",
				"UDP is not relayed through the forward proxy",
			},
		},
		{
			name:        "supervisor relay applies the implicit default deny over UDP",
			driver:      RuntimeDriverDocker,
			declaration: defaultDenyTCPAllow,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: true, UDP: SandboxUDPProxyRelay, Mode: config.EgressUnenforceableRefuse,
			},
			wantEnforced: true,
			wantLimitations: []string{
				"not explicitly enabled",
				"default deny covers UDP",
				"UDP is relayed through the forward proxy",
				"independent supervisor",
				"current supervisor and daemon pair",
				"fails closed against an older supervisor",
			},
		},
		{
			name:        "driver filter deny default covers the implicit default deny over UDP",
			driver:      RuntimeDriverMicrosandbox,
			declaration: defaultDenyTCPAllow,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: false, UDP: SandboxUDPDriverPolicy, Mode: config.EgressUnenforceableRefuse,
			},
			wantEnforced: true,
			wantLimitations: []string{
				"not explicitly enabled",
				"default deny covers UDP",
				"deny default is not scoped to TCP",
			},
		},
		{
			name:        "driver filter refuses UDP under an old allow-all declaration with a wildcard rule",
			driver:      RuntimeDriverMicrosandbox,
			declaration: allowAllTCPDeny,
			options: NetworkPolicyReportOptions{
				Mediated: true, InitMediated: false, UDP: SandboxUDPDriverPolicy, Mode: config.EgressUnenforceableRefuse,
			},
			wantEnforced: true,
			wantLimitations: []string{
				"not explicitly enabled",
				"allow-all default, UDP remains refused",
				"driver filter refuses UDP under the allow-all default with a wildcard UDP deny rule",
				"not been separately verified",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			report, err := ReportAgentNetworkPolicy("worker", test.driver, test.declaration, test.options)
			if err != nil {
				t.Fatalf("ReportAgentNetworkPolicy() error = %v", err)
			}
			if report.Enforced != test.wantEnforced {
				t.Fatalf("Enforced = %v, want %v (warning %q, unapplied %v)", report.Enforced, test.wantEnforced, report.Warning, report.Unapplied)
			}
			unapplied := strings.Join(report.Unapplied, "\n")
			for _, want := range test.wantUnapplied {
				if !strings.Contains(unapplied, want) {
					t.Fatalf("Unapplied = %v, want it to contain %q", report.Unapplied, want)
				}
			}
			for _, want := range test.wantWarning {
				if !strings.Contains(report.Warning, want) {
					t.Fatalf("Warning = %q, want it to contain %q", report.Warning, want)
				}
			}
			limitations := strings.Join(report.Limitations, "\n")
			for _, want := range test.wantLimitations {
				if !strings.Contains(limitations, want) {
					t.Fatalf("Limitations = %v, want it to contain %q", report.Limitations, want)
				}
			}
			for _, stale := range []string{"unconnected external UDP", "connected UDP", "sendmmsg"} {
				if strings.Contains(limitations, stale) {
					t.Fatalf("Limitations = %v, want no stale connected-only or sendmmsg claim %q", report.Limitations, stale)
				}
			}
		})
	}
}
