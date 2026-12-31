package app

import (
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/compose"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/deployment"
	"github.com/chaitin/agent-compose/pkg/egress"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/errdetail"
)

type staticMediation struct {
	drivers map[string]bool
}

func (m staticMediation) MediatesDriver(driver string) bool {
	return m.drivers[driver]
}

func normalizedAgentWithNetwork(name, driver string, network *compose.NormalizedSandboxNetworkSpec) compose.NormalizedAgentSpec {
	agent := compose.NormalizedAgentSpec{Name: name}
	if driver != "" {
		agent.Driver = &compose.NormalizedDriverSpec{Name: driver}
	}
	if network != nil {
		agent.Policy = &compose.NormalizedSandboxSpec{Network: network}
	}
	return agent
}

// TestAgentNetworkPolicyReportsNameTheMechanismAndTheGap pins the admission
// account: a declaration is reported with its addresses, the mechanism that will
// apply it is named, and a declaration the mechanism cannot deliver says so
// rather than being presented as a control.
func TestAgentNetworkPolicyReportsNameTheMechanismAndTheGap(t *testing.T) {
	deny := &compose.NormalizedSandboxNetworkSpec{
		Default: compose.SandboxNetworkDefaultDenyAll,
		Allow: []compose.NormalizedSandboxNetworkAllowSpec{{
			Host: "api.github.com", Port: 443,
			AllowedIPs: []string{"203.0.113.0/24"},
		}},
	}
	allowAll := &compose.NormalizedSandboxNetworkSpec{Default: compose.SandboxNetworkDefaultAllowAll}
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("worker", "", deny),
		normalizedAgentWithNetwork("builder", "microsandbox", deny),
		normalizedAgentWithNetwork("helper", "docker", allowAll),
		normalizedAgentWithNetwork("plain", "docker", nil),
	}}

	reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"docker": true}}, &appconfig.Config{})
	if err != nil {
		t.Fatalf("agentNetworkPolicyReports() error = %v", err)
	}
	if len(reports) != 3 {
		t.Fatalf("reports = %+v, want one per agent that declared a policy", reports)
	}
	// Declared allowances are reported in a stable, agent-sorted order.
	if got := []string{reports[0].Agent, reports[1].Agent, reports[2].Agent}; !equalStrings(got, []string{"builder", "helper", "worker"}) {
		t.Fatalf("reported agents = %v, want builder, helper, worker", got)
	}

	worker := reports[2]
	if worker.Driver != "docker" || !worker.Restricts || !worker.Enforced || !worker.Mediated {
		t.Fatalf("worker report = %+v, want an enforced mediated default-deny policy on the default driver", worker)
	}
	if worker.Enforcement.Mechanism != "forward_proxy" {
		t.Fatalf("worker mechanism = %q, want forward_proxy", worker.Enforcement.Mechanism)
	}
	if len(worker.Allow) != 1 || !equalStrings(worker.Allow[0].AllowedIPs, []string{"203.0.113.0/24"}) {
		t.Fatalf("worker allow = %+v, want the declared address range", worker.Allow)
	}
	if len(worker.Mechanisms) != 1 || worker.Mechanisms[0] != "forward_proxy" {
		t.Fatalf("worker mechanisms = %v, want the forward proxy", worker.Mechanisms)
	}
	if len(worker.Limitations) == 0 || !strings.Contains(strings.Join(worker.Limitations, " "), "bypasses") {
		t.Fatalf("worker limitations = %v, want the proxy-bypass limit", worker.Limitations)
	}

	// The engine cannot reach this agent's sandbox through the proxy, and the
	// driver applies destinations but not addresses: the report names the part
	// it leaves, and the creation gate reports the same gap.
	builder := reports[0]
	if !builder.Enforced || builder.Mediated {
		t.Fatalf("builder report = %+v, want the driver's own mechanism", builder)
	}
	if len(builder.Mechanisms) != 1 || builder.Mechanisms[0] != "sdk_network_policy" {
		t.Fatalf("builder mechanisms = %v, want the driver's own mechanism", builder.Mechanisms)
	}
	if len(builder.Unapplied) != 1 || !strings.Contains(builder.Unapplied[0], "addresses") {
		t.Fatalf("builder unapplied = %v, want the address constraint", builder.Unapplied)
	}
	if !strings.Contains(builder.Warning, "does not constrain which addresses") {
		t.Fatalf("builder warning = %q, want the address limit", builder.Warning)
	}

	helper := reports[1]
	if helper.Restricts || helper.Enforced {
		t.Fatalf("helper report = %+v, want a declared allow-all policy that restricts nothing", helper)
	}
}

// TestAgentNetworkPolicyReportsStateTheOutcomeOfAnUnenforceableDeclaration pins
// that admission answers "and then what": the report names the deployment's own
// EGRESS_UNENFORCEABLE_POLICY rather than leaving it to be looked up.
func TestAgentNetworkPolicyReportsStateTheOutcomeOfAnUnenforceableDeclaration(t *testing.T) {
	deny := &compose.NormalizedSandboxNetworkSpec{Default: compose.SandboxNetworkDefaultDenyAll}
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("worker", "k8s", deny),
	}}

	for _, test := range []struct {
		mode appconfig.EgressUnenforceablePolicy
		want string
	}{
		{mode: appconfig.EgressUnenforceableWarn, want: "EGRESS_UNENFORCEABLE_POLICY=warn"},
		{mode: appconfig.EgressUnenforceableRefuse, want: "EGRESS_UNENFORCEABLE_POLICY=refuse"},
	} {
		reports, err := agentNetworkPolicyReports(spec, nil, &appconfig.Config{EgressUnenforceablePolicy: test.mode})
		if err != nil {
			t.Fatalf("agentNetworkPolicyReports(%q) error = %v", test.mode, err)
		}
		if len(reports) != 1 || reports[0].Enforced {
			t.Fatalf("reports = %+v, want one unenforced declaration", reports)
		}
		if !strings.Contains(reports[0].Warning, test.want) {
			t.Fatalf("warning = %q, want it to name %q", reports[0].Warning, test.want)
		}
	}
}

// TestAgentNetworkPolicyReportsRejectADeclarationTheEngineCannotRead pins that
// admission fails instead of describing a project the engine does not have.
func TestAgentNetworkPolicyReportsRejectADeclarationTheEngineCannotRead(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("worker", "docker", &compose.NormalizedSandboxNetworkSpec{Default: "sometimes"}),
	}}
	if _, err := agentNetworkPolicyReports(spec, nil, nil); err == nil {
		t.Fatal("agentNetworkPolicyReports() error = nil, want a rejection of the unknown default")
	}
}

// TestAgentNetworkPolicyReportsResolveOmittedDriverFromDaemonDefault pins that
// an agent without an explicit driver is reported for the daemon's effective
// runtime driver: the Kubernetes runtime in Kubernetes deployment mode, and
// RUNTIME_DRIVER (default docker) in Docker deployment mode.
func TestAgentNetworkPolicyReportsResolveOmittedDriverFromDaemonDefault(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("worker", "", &compose.NormalizedSandboxNetworkSpec{Default: compose.SandboxNetworkDefaultDenyAll}),
	}}
	tests := []struct {
		name                 string
		config               *appconfig.Config
		wantDriver           string
		wantK8sNetworkPolicy bool
	}{
		{name: "nil config defaults to docker", config: nil, wantDriver: "docker"},
		{name: "empty config defaults to docker", config: &appconfig.Config{}, wantDriver: "docker"},
		{name: "runtime driver default", config: &appconfig.Config{RuntimeDriver: "boxlite"}, wantDriver: "boxlite"},
		{name: "runtime driver default changes attribution", config: &appconfig.Config{RuntimeDriver: "microsandbox"}, wantDriver: "microsandbox"},
		{
			name: "k8s deployment mode defaults to the kubernetes runtime",
			config: &appconfig.Config{
				DeploymentMode:     deployment.ModeK8s,
				RuntimeDriver:      appconfig.RuntimeDriverK8s,
				SandboxInitEnabled: true,
				SandboxInitEgress:  "enforce",
			},
			wantDriver:           appconfig.RuntimeDriverK8s,
			wantK8sNetworkPolicy: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{test.wantDriver: true}}, test.config)
			if err != nil {
				t.Fatalf("agentNetworkPolicyReports() error = %v", err)
			}
			if len(reports) != 1 || reports[0].Driver != test.wantDriver {
				t.Fatalf("reports = %+v, want one report for driver %q", reports, test.wantDriver)
			}
			found := false
			for _, mechanism := range reports[0].Mechanisms {
				if mechanism == "kubernetes_network_policy" {
					found = true
				}
			}
			if found != test.wantK8sNetworkPolicy {
				t.Fatalf("mechanisms = %v, want kubernetes_network_policy = %t", reports[0].Mechanisms, test.wantK8sNetworkPolicy)
			}
		})
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for index := range a {
		if a[index] != b[index] {
			return false
		}
	}
	return true
}

// TestAgentNetworkPolicyReportsIncludeTheDaemonGlobalPolicy pins that admission
// accounts for the daemon-wide bound even when an agent declared no policy of
// its own; otherwise the report would describe a project wider than the one the
// daemon will actually run.
func TestAgentNetworkPolicyReportsIncludeTheDaemonGlobalPolicy(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("plain", "docker", nil),
	}}
	global := &egress.NetworkDeclaration{
		Default: egress.Deny,
		Allow:   []egress.AllowEntry{{Host: "api.github.com", Port: 443, Protocol: egress.ProtocolAny}},
	}
	reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"docker": true}}, &appconfig.Config{GlobalNetworkPolicy: global})
	if err != nil {
		t.Fatalf("agentNetworkPolicyReports() error = %v", err)
	}
	if len(reports) != 1 || reports[0].Agent != "plain" || !reports[0].Declared || !reports[0].Restricts {
		t.Fatalf("reports = %+v, want the daemon policy reported for the undeclared agent", reports)
	}
	if reports[0].Default != egress.Deny || len(reports[0].Allow) != 1 {
		t.Fatalf("report = %+v, want the daemon allowlist", reports[0])
	}
	if !equalStrings(reports[0].Allow[0].Sources, []string{"daemon"}) {
		t.Fatalf("allow sources = %v, want daemon", reports[0].Allow[0].Sources)
	}
}

// TestAgentNetworkPolicyReportsCarryPolicyProvenance pins that a merged entry
// names the layer that contributed it. Without this, an operator cannot tell a
// daemon boundary from an agent rule once the effective declaration has been
// compiled.
func TestAgentNetworkPolicyReportsCarryPolicyProvenance(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("worker", "docker", &compose.NormalizedSandboxNetworkSpec{
			Default: compose.SandboxNetworkDefaultDenyAll,
			Allow: []compose.NormalizedSandboxNetworkAllowSpec{{
				Host: "10.0.0.0/8", Port: 443,
			}},
			Deny: []compose.NormalizedSandboxNetworkDenySpec{{
				Host: "metadata.example.com", Port: 80,
			}},
		}),
	}}
	global := &egress.NetworkDeclaration{
		Default: egress.Deny,
		Allow: []egress.AllowEntry{{
			Host: "10.0.0.0/8", Port: 443, Protocol: egress.ProtocolAny,
		}},
		Deny: []egress.DenyEntry{{
			Host: "metadata.example.com", Port: 80, Protocol: egress.ProtocolAny,
		}},
	}
	config := &appconfig.Config{
		GlobalNetworkPolicy: global,
		GlobalNetworkPolicyInfo: appconfig.GlobalNetworkPolicyInfo{
			Path:   "/etc/agent-compose/network-policy.yaml",
			SHA256: "0123456789abcdef",
		},
	}
	reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"docker": true}}, config)
	if err != nil {
		t.Fatalf("agentNetworkPolicyReports() error = %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %+v, want one", reports)
	}
	report := reports[0]
	if !equalStrings(report.Allow[0].Sources, []string{"daemon", "agent"}) {
		t.Fatalf("allow sources = %v, want daemon and agent", report.Allow[0].Sources)
	}
	if !equalStrings(report.Deny[0].Sources, []string{"daemon", "agent"}) {
		t.Fatalf("deny sources = %v, want daemon and agent", report.Deny[0].Sources)
	}
	if report.DaemonPolicySource != config.GlobalNetworkPolicyInfo.Path || report.DaemonPolicySHA256 != config.GlobalNetworkPolicyInfo.SHA256 {
		t.Fatalf("daemon policy identity = %q %q, want %q %q", report.DaemonPolicySource, report.DaemonPolicySHA256, config.GlobalNetworkPolicyInfo.Path, config.GlobalNetworkPolicyInfo.SHA256)
	}
}

// TestNetworkPolicySourcesDistinguishTransport pins that provenance matches
// the transport as well as the endpoint pattern: a TCP entry and a UDP entry
// for the same host and port must not claim each other's declaring layer.
func TestNetworkPolicySourcesDistinguishTransport(t *testing.T) {
	tcpDecl := &egress.NetworkDeclaration{
		Default: egress.Allow,
		Allow:   []egress.AllowEntry{{Host: "api.example.com", Port: 443, Protocol: egress.ProtocolAny, Transport: egress.TransportTCP}},
		Deny:    []egress.DenyEntry{{Host: "blocked.example.com", Port: 53, Protocol: egress.ProtocolAny, Transport: egress.TransportTCP}},
	}
	udpDecl := &egress.NetworkDeclaration{
		Default: egress.Allow,
		Allow:   []egress.AllowEntry{{Host: "api.example.com", Port: 443, Protocol: egress.ProtocolAny, Transport: egress.TransportUDP}},
		Deny:    []egress.DenyEntry{{Host: "blocked.example.com", Port: 53, Protocol: egress.ProtocolAny, Transport: egress.TransportUDP}},
	}
	bothDecl := &egress.NetworkDeclaration{
		Default: egress.Allow,
		Allow:   append(append([]egress.AllowEntry(nil), tcpDecl.Allow...), udpDecl.Allow...),
		Deny:    append(append([]egress.DenyEntry(nil), tcpDecl.Deny...), udpDecl.Deny...),
	}
	anyDecl := &egress.NetworkDeclaration{
		Default: egress.Allow,
		Allow:   []egress.AllowEntry{{Host: "api.example.com", Port: 443, Protocol: egress.ProtocolAny, Transport: egress.TransportAny}},
		Deny:    []egress.DenyEntry{{Host: "blocked.example.com", Port: 53, Protocol: egress.ProtocolAny, Transport: egress.TransportAny}},
	}
	const (
		allowEndpoint = "api.example.com:443/*"
		denyEndpoint  = "blocked.example.com:53/*"
	)
	tests := []struct {
		name      string
		allowance bool
		endpoint  string
		transport egress.Transport
		global    *egress.NetworkDeclaration
		agent     *egress.NetworkDeclaration
		want      []string
	}{
		{
			name: "TCP allowance matches the daemon TCP entry", allowance: true,
			endpoint: allowEndpoint, transport: egress.TransportTCP, global: tcpDecl, agent: udpDecl,
			want: []string{"daemon"},
		},
		{
			name: "UDP allowance matches the agent UDP entry", allowance: true,
			endpoint: allowEndpoint, transport: egress.TransportUDP, global: tcpDecl, agent: udpDecl,
			want: []string{"agent"},
		},
		{
			name: "omitted transport query normalizes to TCP", allowance: true,
			endpoint: allowEndpoint, transport: "", global: tcpDecl, agent: udpDecl,
			want: []string{"daemon"},
		},
		{
			name: "same transport declared by both layers attributes both", allowance: true,
			endpoint: allowEndpoint, transport: egress.TransportUDP, global: bothDecl, agent: bothDecl,
			want: []string{"daemon", "agent"},
		},
		{
			name: "any-transport allowance matches no concrete entry", allowance: true,
			endpoint: allowEndpoint, transport: egress.TransportAny, global: bothDecl, agent: bothDecl,
			want: []string{},
		},
		{
			name: "TCP allowance attributes a source any entry after narrowing", allowance: true,
			endpoint: allowEndpoint, transport: egress.TransportTCP, global: anyDecl, agent: udpDecl,
			want: []string{"daemon"},
		},
		{
			name: "TCP denial matches the agent TCP entry", allowance: false,
			endpoint: denyEndpoint, transport: egress.TransportTCP, global: udpDecl, agent: tcpDecl,
			want: []string{"agent"},
		},
		{
			name: "UDP denial matches the daemon UDP entry", allowance: false,
			endpoint: denyEndpoint, transport: egress.TransportUDP, global: udpDecl, agent: tcpDecl,
			want: []string{"daemon"},
		},
		{
			name: "any-transport denial matches no concrete entry", allowance: false,
			endpoint: denyEndpoint, transport: egress.TransportAny, global: bothDecl, agent: bothDecl,
			want: []string{},
		},
		{
			name: "TCP denial attributes a source any entry after narrowing", allowance: false,
			endpoint: denyEndpoint, transport: egress.TransportTCP, global: anyDecl, agent: udpDecl,
			want: []string{"daemon"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var got []string
			if test.allowance {
				got = allowanceSources(test.endpoint, test.transport, test.global, test.agent, test.agent)
			} else {
				got = denialSources(test.endpoint, test.transport, test.global, test.agent)
			}
			if !equalStrings(got, test.want) {
				t.Fatalf("sources = %v, want %v", got, test.want)
			}
		})
	}
}

// TestAgentNetworkPolicyReportsKeepTransportProvenanceSeparate pins the
// admission report end to end: the daemon denies port 80/UDP while the agent
// denies the same endpoint over TCP, and each reported denial names only the
// layer that declared that transport. Both allow-all layers opt into UDP so
// the transport-specific denials survive the UDP intersection.
func TestAgentNetworkPolicyReportsKeepTransportProvenanceSeparate(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("worker", "docker", &compose.NormalizedSandboxNetworkSpec{
			Default: compose.SandboxNetworkDefaultAllowAll,
			Allow: []compose.NormalizedSandboxNetworkAllowSpec{{
				Host: "dns.example.com", Port: 53, Transport: "udp",
			}},
			Deny: []compose.NormalizedSandboxNetworkDenySpec{{
				Host: "metadata.example.com", Port: 80, Transport: "tcp",
			}},
		}),
	}}
	global := &egress.NetworkDeclaration{
		Default: egress.Allow,
		Deny: []egress.DenyEntry{
			{Host: "metadata.example.com", Port: 80, Protocol: egress.ProtocolAny, Transport: egress.TransportUDP},
		},
	}
	config := &appconfig.Config{GlobalNetworkPolicy: global}
	reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"docker": true}}, config)
	if err != nil {
		t.Fatalf("agentNetworkPolicyReports() error = %v", err)
	}
	if len(reports) != 1 || len(reports[0].Deny) != 2 {
		t.Fatalf("reports = %+v, want one report with both transport denials", reports)
	}
	sourcesByTransport := make(map[egress.Transport][]string, 2)
	for _, denial := range reports[0].Deny {
		if denial.Endpoint != "metadata.example.com:80/*" {
			t.Fatalf("denial endpoint = %q, want metadata.example.com:80/*", denial.Endpoint)
		}
		sourcesByTransport[denial.Transport] = denial.Sources
	}
	if !equalStrings(sourcesByTransport[egress.TransportUDP], []string{"daemon"}) {
		t.Fatalf("UDP denial sources = %v, want daemon", sourcesByTransport[egress.TransportUDP])
	}
	if !equalStrings(sourcesByTransport[egress.TransportTCP], []string{"agent"}) {
		t.Fatalf("TCP denial sources = %v, want agent", sourcesByTransport[egress.TransportTCP])
	}
}

// TestNetworkPolicyConnectErrorClassifiesTheDeclaration pins that a report the
// daemon cannot derive is answered as a declaration problem. The project has
// already been applied when the report is built, so CodeInternal would both
// misclassify the cause and suggest a retry.
func TestNetworkPolicyConnectErrorClassifiesTheDeclaration(t *testing.T) {
	err := networkPolicyConnectError(errors.New(`agent "worker": allowance api.example.com:443 is outside the daemon-wide policy`))
	if code := connect.CodeOf(err); code != connect.CodeInvalidArgument {
		t.Fatalf("connect code = %v, want %v", code, connect.CodeInvalidArgument)
	}
	if !strings.Contains(err.Error(), "outside the daemon-wide policy") {
		t.Fatalf("error = %v, want the declaration failure preserved", err)
	}
}

// TestNetworkPolicyApplyErrorClassifiesTheDeclaration pins that the apply path
// keeps the declaration code (InvalidArgument) like the read path and only
// varies the effect with the apply result.
func TestNetworkPolicyApplyErrorClassifiesTheDeclaration(t *testing.T) {
	cause := errors.New(`agent "worker": allowance api.example.com:443 is outside the daemon-wide policy`)
	tests := []struct {
		name   string
		effect apierror.Effect
	}{
		{name: "dry run not applied", effect: apierror.EffectNotApplied},
		{name: "applied unknown", effect: apierror.EffectUnknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := networkPolicyApplyError(cause, tc.effect)
			if code := connect.CodeOf(err); code != connect.CodeInvalidArgument {
				t.Fatalf("connect code = %v, want %v", code, connect.CodeInvalidArgument)
			}
			detail, ok := errdetail.From(err)
			if !ok {
				t.Fatal("apply error carries no detail")
			}
			if apierror.Reason(detail.Reason) != apierror.ReasonNetworkPolicyRejected {
				t.Fatalf("reason = %d, want network_policy_rejected", detail.Reason)
			}
			if apierror.Effect(detail.Effect) != tc.effect {
				t.Fatalf("effect = %d, want %d", detail.Effect, tc.effect)
			}
		})
	}
}

func TestAgentNetworkPolicyReportsIncludeTheEnforceDefaultDeny(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("plain", "docker", nil),
	}}
	config := &appconfig.Config{SandboxInitEnabled: true, SandboxInitEgress: "enforce"}
	reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"docker": true}}, config)
	if err != nil {
		t.Fatalf("agentNetworkPolicyReports() error = %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %+v, want one report for the enforce default-deny", reports)
	}
	report := reports[0]
	if !report.Declared || !report.Restricts || report.Default != egress.Deny {
		t.Fatalf("report = %+v, want a declared default-deny policy", report)
	}
	if report.Enforcement.Mechanism != "forward_proxy" || !report.Mediated {
		t.Fatalf("report = %+v, want mediated forward_proxy enforcement", report)
	}
	if len(report.Mechanisms) == 0 || report.Mechanisms[len(report.Mechanisms)-1] != "seccomp_redirect" {
		t.Fatalf("mechanisms = %v, want seccomp_redirect", report.Mechanisms)
	}
}

// TestAgentNetworkPolicyReportsRequireInitEnabledForSeccompMediation pins that
// an enforce setting without sandbox init does not claim the init redirect:
// only the forward proxy is in the path then.
func TestAgentNetworkPolicyReportsRequireInitEnabledForSeccompMediation(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("worker", "docker", &compose.NormalizedSandboxNetworkSpec{
			Default: compose.SandboxNetworkDefaultDenyAll,
		}),
	}}
	reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"docker": true}}, &appconfig.Config{SandboxInitEgress: "enforce"})
	if err != nil {
		t.Fatalf("agentNetworkPolicyReports() error = %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %+v, want one", reports)
	}
	for _, mechanism := range reports[0].Mechanisms {
		if mechanism == "seccomp_redirect" {
			t.Fatalf("mechanisms = %v, want no seccomp_redirect when sandbox init is disabled", reports[0].Mechanisms)
		}
	}
	if !reports[0].Mediated || !reports[0].Enforced {
		t.Fatalf("report = %+v, want mediated forward-proxy enforcement", reports[0])
	}
}

// TestAgentNetworkPolicyReportsSkipUndeclaredAgentsUnderStrictProfile pins the
// rollout behavior: the strict profile keeps an undeclared agent on an allow-all
// policy, so admission must not fabricate the default-deny report that explicit
// enforce mode produces.
func TestAgentNetworkPolicyReportsSkipUndeclaredAgentsUnderStrictProfile(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("plain", "docker", nil),
	}}
	config := &appconfig.Config{
		SandboxInitEnabled:   true,
		SandboxInitEgress:    "enforce",
		SandboxEgressProfile: "strict",
	}
	reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"docker": true}}, config)
	if err != nil {
		t.Fatalf("agentNetworkPolicyReports() error = %v", err)
	}
	if len(reports) != 0 {
		t.Fatalf("reports = %+v, want no synthetic default-deny under the strict profile", reports)
	}
}

func TestAgentNetworkPolicyReportsNameTheK8sEgressNetworkPolicy(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("plain", "k8s", nil),
	}}
	config := &appconfig.Config{SandboxInitEnabled: true, SandboxInitEgress: "enforce"}
	reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"k8s": true}}, config)
	if err != nil {
		t.Fatalf("agentNetworkPolicyReports() error = %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %+v, want one", reports)
	}
	found := false
	for _, mechanism := range reports[0].Mechanisms {
		if mechanism == "kubernetes_network_policy" {
			found = true
		}
	}
	if !found {
		t.Fatalf("mechanisms = %v, want kubernetes_network_policy", reports[0].Mechanisms)
	}
}

func TestAgentNetworkPolicyReportsNameTheDockerInternalNetwork(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("plain", "docker", nil),
	}}
	config := &appconfig.Config{
		SandboxInitEgress:          "enforce",
		DockerSandboxNetwork:       "agent-compose-sandbox-strict",
		DockerSandboxNetworkStrict: true,
	}
	reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"docker": true}}, config)
	if err != nil {
		t.Fatalf("agentNetworkPolicyReports() error = %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %+v, want one", reports)
	}
	found := false
	for _, mechanism := range reports[0].Mechanisms {
		if mechanism == "docker_internal_network" {
			found = true
		}
	}
	if !found {
		t.Fatalf("mechanisms = %v, want docker_internal_network", reports[0].Mechanisms)
	}
}

func TestAgentNetworkPolicyReportsOmitDockerInternalNetworkWithoutStrictSelection(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("plain", "docker", nil),
	}}
	tests := []struct {
		name   string
		config *appconfig.Config
	}{
		{
			name:   "strict switch off",
			config: &appconfig.Config{SandboxInitEgress: "enforce", DockerSandboxNetwork: "agent-compose-sandbox-strict"},
		},
		{
			name:   "no configured network name",
			config: &appconfig.Config{SandboxInitEgress: "enforce", DockerSandboxNetworkStrict: true},
		},
		{
			name:   "audit mode ignores the strict switch",
			config: &appconfig.Config{SandboxInitEgress: "audit", DockerSandboxNetwork: "agent-compose-sandbox-strict", DockerSandboxNetworkStrict: true},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"docker": true}}, test.config)
			if err != nil {
				t.Fatalf("agentNetworkPolicyReports() error = %v", err)
			}
			for _, report := range reports {
				for _, mechanism := range report.Mechanisms {
					if mechanism == "docker_internal_network" {
						t.Fatalf("mechanisms = %v, want no docker_internal_network for %s", report.Mechanisms, test.name)
					}
				}
			}
		})
	}
}

// TestAgentNetworkPolicyReportsDeriveUDPEnforcement pins that admission derives
// the explicit UDP capability from the deployment: Docker, Kubernetes, and
// BoxLite relay UDP on the sandbox-init proxy path, the Docker supervisor/no-NIC
// mode relays through the independent supervisor to that proxy with a
// current-pair requirement, proxy-only paths — including BoxLite without
// sandbox-init egress enforcement — do not carry UDP, and Microsandbox's SDK
// filter applies UDP rules. The BoxLite relay also discloses that its live KVM
// verification remains absent.
func TestAgentNetworkPolicyReportsDeriveUDPEnforcement(t *testing.T) {
	network := &compose.NormalizedSandboxNetworkSpec{
		Default: compose.SandboxNetworkDefaultDenyAll,
		Allow: []compose.NormalizedSandboxNetworkAllowSpec{{
			Host: "dns.example.com", Port: 53, Transport: string(egress.TransportUDP),
		}},
	}
	specFor := func(driver string) *compose.NormalizedProjectSpec {
		return &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
			normalizedAgentWithNetwork("worker", driver, network),
		}}
	}
	initEnforce := &appconfig.Config{SandboxInitEnabled: true, SandboxInitEgress: "enforce"}
	supervisor := &appconfig.Config{
		SandboxInitEnabled:       true,
		SandboxInitEgress:        "enforce",
		SandboxSupervisorEnabled: true,
	}
	proxyOnly := &appconfig.Config{}
	proxyOnlyRefuse := &appconfig.Config{EgressUnenforceablePolicy: appconfig.EgressUnenforceableRefuse}

	tests := []struct {
		name             string
		driver           string
		mediation        sandboxEgressMediation
		config           *appconfig.Config
		wantEnforced     bool
		wantUDPUnapplied bool
		wantWarning      []string
		wantLimitations  []string
	}{
		{
			name: "docker init enforce relays UDP through the proxy", driver: "docker",
			mediation: staticMediation{drivers: map[string]bool{"docker": true}}, config: initEnforce,
			wantEnforced: true,
			wantLimitations: []string{
				"explicitly enables UDP",
				"UDP is relayed through the forward proxy",
				"opaque L4",
				"policy resolver",
			},
		},
		{
			name: "docker supervisor no-NIC relays UDP through the supervisor", driver: "docker",
			mediation: staticMediation{drivers: map[string]bool{"docker": true}}, config: supervisor,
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
			name: "docker proxy-only leaves UDP unapplied", driver: "docker",
			mediation: staticMediation{drivers: map[string]bool{"docker": true}}, config: proxyOnly,
			wantEnforced: true, wantUDPUnapplied: true,
			wantWarning:     []string{"applies the declaration, but not"},
			wantLimitations: []string{"UDP is not relayed through the forward proxy"},
		},
		{
			name: "docker proxy-only refuses UDP rules in refuse mode", driver: "docker",
			mediation: staticMediation{drivers: map[string]bool{"docker": true}}, config: proxyOnlyRefuse,
			wantEnforced: false, wantUDPUnapplied: true,
			wantWarning: []string{"refused", "EGRESS_UNENFORCEABLE_POLICY=refuse"},
		},
		{
			name: "k8s init enforce and proxy relay UDP", driver: "k8s",
			mediation: staticMediation{drivers: map[string]bool{"k8s": true}}, config: initEnforce,
			wantEnforced: true,
			wantLimitations: []string{
				"explicitly enables UDP",
				"UDP is relayed through the forward proxy",
			},
		},
		{
			name: "boxlite init enforce relays UDP through the proxy", driver: "boxlite",
			mediation: staticMediation{drivers: map[string]bool{"boxlite": true}}, config: initEnforce,
			wantEnforced: true,
			wantLimitations: []string{
				"explicitly enables UDP",
				"UDP is relayed through the forward proxy",
				"not been verified on a live KVM run",
			},
		},
		{
			name: "boxlite proxy-only leaves UDP unapplied", driver: "boxlite",
			mediation: staticMediation{drivers: map[string]bool{"boxlite": true}}, config: proxyOnly,
			wantEnforced: true, wantUDPUnapplied: true,
			wantWarning:     []string{"applies the declaration, but not"},
			wantLimitations: []string{"UDP is not relayed through the forward proxy"},
		},
		{
			name: "boxlite proxy-only refuses UDP rules in refuse mode", driver: "boxlite",
			mediation: staticMediation{drivers: map[string]bool{"boxlite": true}}, config: proxyOnlyRefuse,
			wantEnforced: false, wantUDPUnapplied: true,
			wantWarning: []string{"refused", "EGRESS_UNENFORCEABLE_POLICY=refuse"},
		},
		{
			name: "microsandbox SDK filter applies UDP without a proxy", driver: "microsandbox",
			mediation: nil, config: nil,
			wantEnforced: true,
			wantLimitations: []string{
				"maps declared UDP and any-transport entries",
			},
		},
		{
			name: "microsandbox SDK filter applies UDP with a proxy-only path", driver: "microsandbox",
			mediation: staticMediation{drivers: map[string]bool{"microsandbox": true}}, config: proxyOnly,
			wantEnforced: true,
			wantLimitations: []string{
				"maps declared UDP and any-transport entries",
				"a process that bypasses it is not decided by the proxy",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reports, err := agentNetworkPolicyReports(specFor(test.driver), test.mediation, test.config)
			if err != nil {
				t.Fatalf("agentNetworkPolicyReports() error = %v", err)
			}
			if len(reports) != 1 {
				t.Fatalf("reports = %+v, want one", reports)
			}
			report := reports[0]
			if report.Enforced != test.wantEnforced {
				t.Fatalf("Enforced = %v, want %v (warning %q)", report.Enforced, test.wantEnforced, report.Warning)
			}
			unapplied := strings.Join(report.Unapplied, "\n")
			if got := strings.Contains(unapplied, "UDP constraints in the declared allowances"); got != test.wantUDPUnapplied {
				t.Fatalf("Unapplied = %v, want UDP allowance unapplied = %v", report.Unapplied, test.wantUDPUnapplied)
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

// TestAgentNetworkPolicyReportsSupervisorUDPOptInAndDefaultDeny pins that the
// supervisor/no-NIC path is reported as a UDP relay with the current
// supervisor/daemon requirement, that an old allow-all declaration keeps its
// UDP refusal, and that the implicit default deny over UDP is applied there
// rather than reported unapplied.
func TestAgentNetworkPolicyReportsSupervisorUDPOptInAndDefaultDeny(t *testing.T) {
	supervisor := &appconfig.Config{
		SandboxInitEnabled:        true,
		SandboxInitEgress:         "enforce",
		SandboxSupervisorEnabled:  true,
		EgressUnenforceablePolicy: appconfig.EgressUnenforceableRefuse,
	}
	mediation := staticMediation{drivers: map[string]bool{"docker": true}}
	tests := []struct {
		name            string
		network         *compose.NormalizedSandboxNetworkSpec
		wantUnapplied   []string
		wantLimitations []string
	}{
		{
			name: "old allow-all with a TCP deny keeps UDP refused",
			network: &compose.NormalizedSandboxNetworkSpec{
				Default: compose.SandboxNetworkDefaultAllowAll,
				Deny: []compose.NormalizedSandboxNetworkDenySpec{{
					Host: "metadata.example.com", Port: 80,
				}},
			},
			wantLimitations: []string{
				"not explicitly enabled",
				"allow-all default, UDP remains refused",
				"refuses UDP through this relay",
				"UDP is relayed through the forward proxy",
				"independent supervisor",
				"current supervisor and daemon pair",
			},
		},
		{
			name:    "default deny with no UDP entry is applied by the supervisor relay",
			network: &compose.NormalizedSandboxNetworkSpec{Default: compose.SandboxNetworkDefaultDenyAll},
			wantLimitations: []string{
				"not explicitly enabled",
				"default deny covers UDP",
				"UDP is relayed through the forward proxy",
				"independent supervisor",
				"current supervisor and daemon pair",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
				normalizedAgentWithNetwork("worker", "docker", test.network),
			}}
			reports, err := agentNetworkPolicyReports(spec, mediation, supervisor)
			if err != nil {
				t.Fatalf("agentNetworkPolicyReports() error = %v", err)
			}
			if len(reports) != 1 {
				t.Fatalf("reports = %+v, want one", reports)
			}
			report := reports[0]
			if !report.Enforced {
				t.Fatalf("report = %+v, want the supervisor UDP relay path enforced in refuse mode", report)
			}
			unapplied := strings.Join(report.Unapplied, "\n")
			if strings.Contains(unapplied, "default deny over UDP") {
				t.Fatalf("Unapplied = %v, want the supervisor relay to apply the default deny over UDP", report.Unapplied)
			}
			for _, want := range test.wantUnapplied {
				if !strings.Contains(unapplied, want) {
					t.Fatalf("Unapplied = %v, want it to contain %q", report.Unapplied, want)
				}
			}
			limitations := strings.Join(report.Limitations, "\n")
			for _, want := range test.wantLimitations {
				if !strings.Contains(limitations, want) {
					t.Fatalf("Limitations = %v, want it to contain %q", report.Limitations, want)
				}
			}
			if strings.Contains(limitations, "unconnected external UDP") || strings.Contains(limitations, "sendmmsg") {
				t.Fatalf("Limitations = %v, want no stale unconnected-only UDP claim", report.Limitations)
			}
		})
	}
}

// TestAgentNetworkPolicyReportsImplicitUDPDefaultDeny pins the admission half
// of the implicit default-deny fix: a default-deny declaration with no explicit
// UDP entry leaves the default deny over UDP unapplied on a UDP-unenforced
// proxy-only path and is refused when the deployment refuses partial gaps, while
// the sandbox-init relay applies it. An old allow-all denylist keeps its UDP
// refusal without becoming a refused declaration on the same proxy-only path.
func TestAgentNetworkPolicyReportsImplicitUDPDefaultDeny(t *testing.T) {
	mediation := staticMediation{drivers: map[string]bool{"docker": true}}
	proxyOnlyRefuse := &appconfig.Config{EgressUnenforceablePolicy: appconfig.EgressUnenforceableRefuse}
	initEnforceRefuse := &appconfig.Config{
		SandboxInitEnabled:        true,
		SandboxInitEgress:         "enforce",
		EgressUnenforceablePolicy: appconfig.EgressUnenforceableRefuse,
	}
	defaultDeny := &compose.NormalizedSandboxNetworkSpec{
		Default: compose.SandboxNetworkDefaultDenyAll,
		Allow: []compose.NormalizedSandboxNetworkAllowSpec{{
			Host: "api.example.com", Port: 443,
		}},
	}
	allowAllTCPDeny := &compose.NormalizedSandboxNetworkSpec{
		Default: compose.SandboxNetworkDefaultAllowAll,
		Deny: []compose.NormalizedSandboxNetworkDenySpec{{
			Host: "metadata.example.com", Port: 80,
		}},
	}
	tests := []struct {
		name            string
		network         *compose.NormalizedSandboxNetworkSpec
		config          *appconfig.Config
		wantEnforced    bool
		wantUDPGap      bool
		wantLimitations []string
	}{
		{
			name:    "default deny without UDP entry is refused on a proxy-only path in refuse mode",
			network: defaultDeny, config: proxyOnlyRefuse,
			wantEnforced: false, wantUDPGap: true,
			wantLimitations: []string{"not explicitly enabled", "default deny covers UDP", "UDP is not relayed through the forward proxy"},
		},
		{
			name:    "init relay applies the implicit default deny over UDP",
			network: defaultDeny, config: initEnforceRefuse,
			wantEnforced: true, wantUDPGap: false,
			wantLimitations: []string{"not explicitly enabled", "default deny covers UDP", "UDP is relayed through the forward proxy"},
		},
		{
			name:    "old allow-all denylist is not refused for its implicit UDP refusal on a proxy-only path",
			network: allowAllTCPDeny, config: proxyOnlyRefuse,
			wantEnforced: true, wantUDPGap: false,
			wantLimitations: []string{"not explicitly enabled", "allow-all default, UDP remains refused", "UDP is not relayed through the forward proxy"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
				normalizedAgentWithNetwork("worker", "docker", test.network),
			}}
			reports, err := agentNetworkPolicyReports(spec, mediation, test.config)
			if err != nil {
				t.Fatalf("agentNetworkPolicyReports() error = %v", err)
			}
			if len(reports) != 1 {
				t.Fatalf("reports = %+v, want one", reports)
			}
			report := reports[0]
			if report.Enforced != test.wantEnforced {
				t.Fatalf("Enforced = %v, want %v (warning %q, unapplied %v)", report.Enforced, test.wantEnforced, report.Warning, report.Unapplied)
			}
			unapplied := strings.Join(report.Unapplied, "\n")
			if got := strings.Contains(unapplied, "the default deny over UDP traffic"); got != test.wantUDPGap {
				t.Fatalf("Unapplied = %v, want default deny over UDP gap = %v", report.Unapplied, test.wantUDPGap)
			}
			if !test.wantUDPGap && len(report.Unapplied) != 0 {
				t.Fatalf("Unapplied = %v, want no gap", report.Unapplied)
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

// TestAgentNetworkPolicyReportsBoxLiteInitUDPRelay pins the BoxLite half of the
// UDP path capability: with sandbox-init egress enforcement configured, the
// admission report treats the BoxLite path as the init proxy relay and reports
// the implicit UDP default deny as applied (disclosing the absent live KVM
// verification); without init enforcement the same declaration keeps the UDP
// default-deny gap and is refused in refuse mode.
func TestAgentNetworkPolicyReportsBoxLiteInitUDPRelay(t *testing.T) {
	mediation := staticMediation{drivers: map[string]bool{"boxlite": true}}
	network := &compose.NormalizedSandboxNetworkSpec{
		Default: compose.SandboxNetworkDefaultDenyAll,
		Allow: []compose.NormalizedSandboxNetworkAllowSpec{{
			Host: "api.example.com", Port: 443,
		}},
	}
	initEnforceRefuse := &appconfig.Config{
		SandboxInitEnabled:        true,
		SandboxInitEgress:         "enforce",
		EgressUnenforceablePolicy: appconfig.EgressUnenforceableRefuse,
	}
	proxyOnlyRefuse := &appconfig.Config{EgressUnenforceablePolicy: appconfig.EgressUnenforceableRefuse}

	tests := []struct {
		name            string
		config          *appconfig.Config
		wantEnforced    bool
		wantUDPGap      bool
		wantLimitations []string
		wantWarning     string
	}{
		{
			name: "init enforce applies the implicit default deny over UDP", config: initEnforceRefuse,
			wantEnforced: true, wantUDPGap: false,
			wantLimitations: []string{
				"not explicitly enabled",
				"default deny covers UDP",
				"UDP is relayed through the forward proxy",
				"not been verified on a live KVM run",
			},
		},
		{
			name: "init disabled keeps the implicit default deny over UDP unapplied", config: proxyOnlyRefuse,
			wantEnforced: false, wantUDPGap: true,
			wantLimitations: []string{
				"not explicitly enabled",
				"default deny covers UDP",
				"UDP is not relayed through the forward proxy",
			},
			wantWarning: "the default deny over UDP traffic",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
				normalizedAgentWithNetwork("worker", "boxlite", network),
			}}
			reports, err := agentNetworkPolicyReports(spec, mediation, test.config)
			if err != nil {
				t.Fatalf("agentNetworkPolicyReports() error = %v", err)
			}
			if len(reports) != 1 {
				t.Fatalf("reports = %+v, want one", reports)
			}
			report := reports[0]
			if report.Enforced != test.wantEnforced {
				t.Fatalf("Enforced = %v, want %v (warning %q, unapplied %v)", report.Enforced, test.wantEnforced, report.Warning, report.Unapplied)
			}
			unapplied := strings.Join(report.Unapplied, "\n")
			if got := strings.Contains(unapplied, "the default deny over UDP traffic"); got != test.wantUDPGap {
				t.Fatalf("Unapplied = %v, want default deny over UDP gap = %v", report.Unapplied, test.wantUDPGap)
			}
			if test.wantWarning != "" && !strings.Contains(report.Warning, test.wantWarning) {
				t.Fatalf("Warning = %q, want it to contain %q", report.Warning, test.wantWarning)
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
