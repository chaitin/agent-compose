package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/compose"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/egress"
)

func normalizedAgentWithMCP(name, driver string, servers map[string]compose.NormalizedMCPServerSpec) compose.NormalizedAgentSpec {
	return compose.NormalizedAgentSpec{
		Name:       name,
		Driver:     &compose.NormalizedDriverSpec{Name: driver},
		MCPServers: servers,
	}
}

func TestAgentNetworkPolicyReportsDerivedRemoteMCPAllowancesUnderGlobalDenyAll(t *testing.T) {
	agent := normalizedAgentWithMCP("worker", "docker", map[string]compose.NormalizedMCPServerSpec{
		"docs":  {Type: "remote", Transport: "http", URL: "https://docs.example.com/mcp"},
		"local": {Type: "local", Command: "npx"},
	})
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{agent}}
	global := &egress.NetworkDeclaration{Default: egress.Deny}
	reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"docker": true}}, &appconfig.Config{GlobalNetworkPolicy: global})
	if err != nil {
		t.Fatalf("agentNetworkPolicyReports returned error: %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %+v, want one report for the undeclared agent under global deny-all", reports)
	}
	report := reports[0]
	if !report.Declared || !report.Restricts || report.Default != egress.Deny {
		t.Fatalf("report = %+v, want a declared restricting deny-all policy", report)
	}
	if len(report.Allow) != 1 {
		t.Fatalf("report allowances = %+v, want the derived remote MCP destination", report.Allow)
	}
	if report.Allow[0].Endpoint != "docs.example.com:443/*" {
		t.Fatalf("report allowance = %+v, want the derived exact endpoint", report.Allow[0])
	}
	if !equalStrings(report.Allow[0].Sources, []string{"derived"}) {
		t.Fatalf("report allowance sources = %v, want derived", report.Allow[0].Sources)
	}

	// The runtime seam appends the same derived layer after layering and
	// compiles it; the admission account and the proxy decision therefore name
	// the same destination and the same rule family.
	derived, err := compose.DerivedRemoteMCPAllowances(agent)
	if err != nil {
		t.Fatalf("DerivedRemoteMCPAllowances returned error: %v", err)
	}
	layered, err := egress.LayerNetworkDeclarations(global, nil)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations returned error: %v", err)
	}
	layered.DerivedAllow = append(layered.DerivedAllow, derived...)
	policy, err := egress.EffectiveNetworkPolicy(layered, nil)
	if err != nil {
		t.Fatalf("EffectiveNetworkPolicy returned error: %v", err)
	}
	decision := egress.Decide(policy, egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "docs.example.com", Port: 443, Protocol: egress.ProtocolHTTPS}))
	if !decision.Allowed() || decision.RuleID != egress.DerivedAllowRuleID {
		t.Fatalf("runtime decision = %+v, want an allow by %s matching the report", decision, egress.DerivedAllowRuleID)
	}
}

func TestAgentNetworkPolicyReportsKeepDeclaredProvenanceForDerivedDuplicate(t *testing.T) {
	agent := compose.NormalizedAgentSpec{
		Name:   "worker",
		Driver: &compose.NormalizedDriverSpec{Name: "docker"},
		MCPServers: map[string]compose.NormalizedMCPServerSpec{
			"docs": {Type: "remote", Transport: "http", URL: "https://docs.example.com/mcp"},
		},
		Policy: &compose.NormalizedSandboxSpec{Network: &compose.NormalizedSandboxNetworkSpec{
			Default: compose.SandboxNetworkDefaultDenyAll,
			Allow:   []compose.NormalizedSandboxNetworkAllowSpec{{Host: "docs.example.com", Port: 443}},
		}},
	}
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{agent}}
	reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"docker": true}}, &appconfig.Config{})
	if err != nil {
		t.Fatalf("agentNetworkPolicyReports returned error: %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %+v, want one", reports)
	}
	report := reports[0]
	if len(report.Allow) != 1 {
		t.Fatalf("report allowances = %+v, want one deduplicated allowance for the declared and derived destination", report.Allow)
	}
	if report.Allow[0].Endpoint != "docs.example.com:443/*" || !equalStrings(report.Allow[0].Sources, []string{"agent"}) {
		t.Fatalf("report allowance = %+v, want the declared endpoint with agent provenance", report.Allow[0])
	}
}

func TestAgentNetworkPolicyReportsInvalidRemoteMCPFailsClosedWhenRestricting(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithMCP("worker", "docker", map[string]compose.NormalizedMCPServerSpec{
			"docs": {Type: "remote", Transport: "http", URL: "not-a-url"},
		}),
	}}
	global := &egress.NetworkDeclaration{Default: egress.Deny}
	config := &appconfig.Config{GlobalNetworkPolicy: global}
	if _, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"docker": true}}, config); err == nil {
		t.Fatal("agentNetworkPolicyReports accepted an unparsable remote MCP URL under a restricting policy")
	} else if !strings.Contains(err.Error(), `remote MCP server "docs"`) {
		t.Fatalf("error = %v, want the remote MCP server named", err)
	}
	admit := networkPolicyAdmission(nil, config)
	err := admit(context.Background(), spec)
	var failure *apierror.Failure
	if !errors.As(err, &failure) {
		t.Fatalf("networkPolicyAdmission() error = %v, want *apierror.Failure", err)
	}
	if failure.Reason != apierror.ReasonNetworkPolicyRejected {
		t.Fatalf("admission reason = %d, want network_policy_rejected", failure.Reason)
	}
	if got := apierror.EffectFor(err); got != apierror.EffectNotApplied {
		t.Fatalf("admission effect = %d, want not_applied", got)
	}
}

func TestAgentNetworkPolicyReportsInvalidRemoteMCPKeepsUnrestrictedBehavior(t *testing.T) {
	// A permissive policy has no use for derived allowances, so a legacy spec
	// whose remote MCP URL cannot be parsed must keep running as before.
	agent := normalizedAgentWithMCP("worker", "docker", map[string]compose.NormalizedMCPServerSpec{
		"docs": {Type: "remote", Transport: "http", URL: "not-a-url"},
	})
	agent.Policy = &compose.NormalizedSandboxSpec{Network: &compose.NormalizedSandboxNetworkSpec{Default: compose.SandboxNetworkDefaultAllowAll}}
	spec := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{agent}}
	reports, err := agentNetworkPolicyReports(spec, staticMediation{drivers: map[string]bool{"docker": true}}, &appconfig.Config{})
	if err != nil {
		t.Fatalf("agentNetworkPolicyReports returned error: %v", err)
	}
	if len(reports) != 1 || reports[0].Restricts || len(reports[0].Allow) != 0 {
		t.Fatalf("reports = %+v, want a non-restricting declared policy with no derived allowances", reports)
	}

	// An undeclared agent under no daemon policy is omitted entirely, so the
	// invalid URL is never consulted.
	undeclared := &compose.NormalizedProjectSpec{Agents: []compose.NormalizedAgentSpec{
		normalizedAgentWithMCP("worker", "docker", map[string]compose.NormalizedMCPServerSpec{
			"docs": {Type: "remote", Transport: "http", URL: "not-a-url"},
		}),
	}}
	reports, err = agentNetworkPolicyReports(undeclared, staticMediation{drivers: map[string]bool{"docker": true}}, &appconfig.Config{})
	if err != nil {
		t.Fatalf("agentNetworkPolicyReports for undeclared agent returned error: %v", err)
	}
	if len(reports) != 0 {
		t.Fatalf("reports = %+v, want the undeclared agent omitted", reports)
	}
}
