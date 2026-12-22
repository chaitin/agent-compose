package driver

import (
	"testing"

	"github.com/chaitin/agent-compose/pkg/egress"
)

func TestSandboxNetworkPolicyFromDeclarationCarriesDerivedAllowances(t *testing.T) {
	declaration := &egress.NetworkDeclaration{
		Default: egress.Deny,
		Allow:   []egress.AllowEntry{{Host: "api.github.com", Port: 443, Protocol: egress.ProtocolAny}},
		Deny:    []egress.DenyEntry{{Host: "blocked-mcp.example", Port: 443, Protocol: egress.ProtocolAny}},
		DerivedAllow: []egress.AllowEntry{
			{Host: "mcp.example", Port: 8443, Protocol: egress.ProtocolAny},
			{Host: "blocked-mcp.example", Port: 443, Protocol: egress.ProtocolAny},
			{Host: "api.github.com", Port: 443, Protocol: egress.ProtocolAny},
		},
	}
	policy, err := SandboxNetworkPolicyFromDeclaration(declaration, nil, nil)
	if err != nil {
		t.Fatalf("SandboxNetworkPolicyFromDeclaration returned error: %v", err)
	}
	if len(policy.Allow) != 3 {
		t.Fatalf("policy allow = %+v, want the declared allowance plus the unique derived entries (the denied destination stays in Deny and wins)", policy.Allow)
	}
	mcpEndpoint := egress.Endpoint{Host: "mcp.example", Port: 8443, Protocol: egress.ProtocolTCP}
	if got, err := DecideSandboxNetworkEgress(policy, mcpEndpoint); err != nil || !got.Allowed() {
		t.Fatalf("derived destination decision = %+v, %v; want allowed", got, err)
	}
	blocked := egress.Endpoint{Host: "blocked-mcp.example", Port: 443, Protocol: egress.ProtocolHTTPS}
	if got, err := DecideSandboxNetworkEgress(policy, blocked); err != nil || got.Allowed() {
		t.Fatalf("explicitly denied destination decision = %+v, %v; want denied", got, err)
	}

	permissive, err := SandboxNetworkPolicyFromDeclaration(&egress.NetworkDeclaration{
		Default:      egress.Allow,
		DerivedAllow: []egress.AllowEntry{{Host: "mcp.example", Port: 443, Protocol: egress.ProtocolAny}},
	}, nil, nil)
	if err != nil {
		t.Fatalf("SandboxNetworkPolicyFromDeclaration(permissive) returned error: %v", err)
	}
	if len(permissive.Allow) != 0 {
		t.Fatalf("permissive policy allow = %+v, want derived allowances omitted because the default already allows", permissive.Allow)
	}
}

func TestReportAgentNetworkPolicyIncludesDerivedAllowances(t *testing.T) {
	declaration := &egress.NetworkDeclaration{
		Default:      egress.Deny,
		DerivedAllow: []egress.AllowEntry{{Host: "mcp.example", Port: 8443, Protocol: egress.ProtocolAny}},
	}
	report, err := ReportAgentNetworkPolicy("worker", RuntimeDriverDocker, declaration, NetworkPolicyReportOptions{Mediated: true})
	if err != nil {
		t.Fatalf("ReportAgentNetworkPolicy returned error: %v", err)
	}
	if len(report.Allow) != 1 || report.Allow[0].Endpoint != "mcp.example:8443/*" {
		t.Fatalf("report allow = %+v, want the derived remote MCP destination", report.Allow)
	}
}
