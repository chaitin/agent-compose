package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/chaitin/agent-compose/internal/projects"
	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/compose"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/egress"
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

func rejectedNetworkPolicyFixture() (*appconfig.Config, *compose.NormalizedProjectSpec) {
	badDaemonPolicy := &appconfig.Config{
		GlobalNetworkPolicy: &egress.NetworkDeclaration{
			Default: egress.Deny,
			Allow:   []egress.AllowEntry{{Host: "allowed.example.com", Port: 443, Protocol: egress.ProtocolAny}},
		},
	}
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("worker", "docker", &compose.NormalizedSandboxNetworkSpec{
			Default: compose.SandboxNetworkDefaultDenyAll,
			Allow:   []compose.NormalizedSandboxNetworkAllowSpec{{Host: "outside.example.com", Port: 443}},
		}),
	}}
	return badDaemonPolicy, spec
}

// TestNetworkPolicyValidationAndAdmissionClassifyTheDeclaration pins that a
// report the daemon cannot derive is returned as a typed
// ReasonNetworkPolicyRejected failure with the declaration cause preserved.
func TestNetworkPolicyValidationAndAdmissionClassifyTheDeclaration(t *testing.T) {
	badDaemonPolicy, spec := rejectedNetworkPolicyFixture()
	delegate := projectControllerDelegate{
		controller: projects.NewController(projects.ControllerDependencies{}),
		config:     badDaemonPolicy,
	}
	_, _, err := delegate.ValidateProject(context.Background(), projects.NormalizedProject{Spec: spec}, nil)
	var failure *apierror.Failure
	if !errors.As(err, &failure) {
		t.Fatalf("ValidateProject() error = %v, want *apierror.Failure", err)
	}
	if failure.Reason != apierror.ReasonNetworkPolicyRejected {
		t.Fatalf("reason = %d, want network_policy_rejected", failure.Reason)
	}
	if !strings.Contains(err.Error(), "outside.example.com") {
		t.Fatalf("ValidateProject() error = %v, want declaration cause preserved", err)
	}

	admitErr := networkPolicyAdmission(nil, badDaemonPolicy)(context.Background(), spec)
	var admitFailure *apierror.Failure
	if !errors.As(admitErr, &admitFailure) {
		t.Fatalf("networkPolicyAdmission() error = %v, want *apierror.Failure", admitErr)
	}
	if admitFailure.Reason != apierror.ReasonNetworkPolicyRejected {
		t.Fatalf("networkPolicyAdmission() reason = %d, want network_policy_rejected", admitFailure.Reason)
	}
	if got := apierror.EffectFor(admitErr); got != apierror.EffectNotApplied {
		t.Fatalf("networkPolicyAdmission() effect = %d, want not_applied", got)
	}
	if !strings.Contains(admitErr.Error(), "outside.example.com") {
		t.Fatalf("networkPolicyAdmission() error = %v, want declaration cause preserved", admitErr)
	}
}

// TestNetworkPolicyApplyErrorClassifiesTheDeclaration pins that a report
// derivation failure on apply returns a typed ReasonNetworkPolicyRejected
// failure whose effect tracks the apply result.
func TestNetworkPolicyApplyErrorClassifiesTheDeclaration(t *testing.T) {
	badDaemonPolicy, spec := rejectedNetworkPolicyFixture()
	delegate := projectControllerDelegate{config: badDaemonPolicy}
	tests := []struct {
		name       string
		effect     apierror.Effect
		wantEffect apierror.Effect
	}{
		{name: "dry run not applied", effect: apierror.EffectNotApplied, wantEffect: apierror.EffectNotApplied},
		{name: "applied unknown", effect: apierror.EffectUnknown, wantEffect: apierror.EffectUnknown},
		{name: "unspecified defaults to unknown", effect: apierror.EffectUnspecified, wantEffect: apierror.EffectUnknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := delegate.withApplyReports(projects.ApplyResult{RevisionSpec: spec, Effect: tc.effect})
			var failure *apierror.Failure
			if !errors.As(err, &failure) {
				t.Fatalf("withApplyReports() error = %v, want *apierror.Failure", err)
			}
			if failure.Reason != apierror.ReasonNetworkPolicyRejected {
				t.Fatalf("reason = %d, want network_policy_rejected", failure.Reason)
			}
			if failure.Effect != tc.wantEffect {
				t.Fatalf("effect = %d, want %d", failure.Effect, tc.wantEffect)
			}
			if !strings.Contains(err.Error(), "outside.example.com") {
				t.Fatalf("withApplyReports() error = %v, want declaration cause preserved", err)
			}
		})
	}
}

func TestAgentNetworkPolicyReportsIncludeTheEnforceDefaultDeny(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithNetwork("plain", "docker", nil),
	}}
	config := &appconfig.Config{SandboxInitEgress: "enforce"}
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
