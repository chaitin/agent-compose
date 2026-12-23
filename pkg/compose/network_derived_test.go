package compose

import (
	"reflect"
	"strings"
	"testing"

	"github.com/chaitin/agent-compose/pkg/egress"
)

func TestDerivedRemoteMCPAllowancesFromNormalizedProject(t *testing.T) {
	spec := mustParseCompose(t, `
name: mcp-derived
mcp_servers:
  docs:
    type: remote
    transport: http
    url: https://Docs.Example.com/mcp
  local-tools:
    type: local
    command: npx
  unused-remote:
    type: remote
    transport: sse
    url: https://unused.example.com/sse
  ipv4:
    type: remote
    transport: http
    url: http://203.0.113.10:8080/mcp
  ipv6:
    type: remote
    transport: http
    url: http://[2001:db8::1]:9000/mcp
octobus_servers:
  internal:
    url: https://octobus.example:9000
agents:
  worker:
    provider: codex
    model: test-model
    env:
      SOME_URL: https://env.example.com
    mcp_servers:
      - docs
      - local-tools
      - ipv4
      - ipv6
      - name: sse-inline
        type: remote
        transport: sse
        url: https://sse.example.com:8443/sse
  other:
    provider: codex
`)
	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if len(normalized.Agents) != 2 {
		t.Fatalf("normalized agents = %+v, want two", normalized.Agents)
	}
	var worker NormalizedAgentSpec
	for _, agent := range normalized.Agents {
		if agent.Name == "worker" {
			worker = agent
		}
	}
	if worker.Name == "" {
		t.Fatal("worker agent was not normalized")
	}

	derived, err := DerivedRemoteMCPAllowances(worker)
	if err != nil {
		t.Fatalf("DerivedRemoteMCPAllowances returned error: %v", err)
	}
	want := []egress.AllowEntry{
		{Host: "2001:db8::1", Port: 9000, Protocol: egress.ProtocolAny},
		{Host: "203.0.113.10", Port: 8080, Protocol: egress.ProtocolAny},
		{Host: "docs.example.com", Port: 443, Protocol: egress.ProtocolAny},
		{Host: "sse.example.com", Port: 8443, Protocol: egress.ProtocolAny},
	}
	if len(derived) != len(want) {
		t.Fatalf("derived allowances = %+v, want %+v", derived, want)
	}
	for index := range want {
		if !reflect.DeepEqual(derived[index], want[index]) {
			t.Fatalf("derived[%d] = %+v, want %+v (all: %+v)", index, derived[index], want[index], derived)
		}
	}
	for _, entry := range derived {
		if entry.Protocol != egress.ProtocolAny {
			t.Fatalf("derived entry %+v does not cover every transport", entry)
		}
	}
	// The project-level remote MCP server the agent did not select is absent
	// from the agent's effective config and therefore never derived.
	for _, entry := range derived {
		if entry.Host == "unused.example.com" || entry.Host == "octobus.example" || entry.Host == "env.example.com" {
			t.Fatalf("derived allowance %+v came from a resource the guest does not connect to directly", entry)
		}
	}
}

func TestDerivedRemoteMCPAllowancesDefaultPortsAndDeduplication(t *testing.T) {
	agent := NormalizedAgentSpec{
		Name: "worker",
		MCPServers: map[string]NormalizedMCPServerSpec{
			"http-default":  {Type: "remote", Transport: "http", URL: "http://mcp.example/mcp"},
			"https-default": {Type: "remote", Transport: "http", URL: "https://mcp.example/other"},
			"https-same":    {Type: "remote", Transport: "sse", URL: "https://MCP.EXAMPLE:443/sse"},
			"local":         {Type: "local", Command: "npx", URL: "not-a-url"},
		},
	}
	derived, err := DerivedRemoteMCPAllowances(agent)
	if err != nil {
		t.Fatalf("DerivedRemoteMCPAllowances returned error: %v", err)
	}
	want := []egress.AllowEntry{
		{Host: "mcp.example", Port: 80, Protocol: egress.ProtocolAny},
		{Host: "mcp.example", Port: 443, Protocol: egress.ProtocolAny},
	}
	if len(derived) != len(want) {
		t.Fatalf("derived allowances = %+v, want %+v", derived, want)
	}
	for index := range want {
		if !reflect.DeepEqual(derived[index], want[index]) {
			t.Fatalf("derived[%d] = %+v, want %+v", index, derived[index], want[index])
		}
	}
}

func TestDerivedRemoteMCPAllowancesRejectsUnparsableRemoteURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
	}{
		{name: "empty", url: ""},
		{name: "relative url", url: "docs.example.com/mcp"},
		{name: "unsupported scheme", url: "ftp://user:supersecret@docs.example/mcp"},
		{name: "missing host", url: "https:///mcp"},
		{name: "port zero", url: "https://docs.example:0/mcp"},
		{name: "port out of range", url: "https://docs.example:70000/mcp"},
		{name: "non-numeric port", url: "https://docs.example:notaport/mcp"},
		{name: "control character", url: "https://docs.example/mcp\nnext"},
		{name: "wildcard host", url: "https://*.*.*/mcp"},
		{name: "partially wildcard host", url: "https://*.example.com/mcp"},
		{name: "wildcard address label", url: "https://10.0.*.1/mcp"},
		{name: "wildcard host with credentials", url: "https://user:supersecret@*.*.*/mcp"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			agent := NormalizedAgentSpec{
				Name: "worker",
				MCPServers: map[string]NormalizedMCPServerSpec{
					"docs": {Type: "remote", Transport: "http", URL: test.url},
				},
			}
			derived, err := DerivedRemoteMCPAllowances(agent)
			if err == nil {
				t.Fatalf("DerivedRemoteMCPAllowances() = %+v, want an error for %q", derived, test.name)
			}
			if !strings.Contains(err.Error(), `remote MCP server "docs"`) {
				t.Fatalf("error = %q, want the server name", err)
			}
			if strings.Contains(err.Error(), "supersecret") {
				t.Fatalf("error = %q, must not echo the remote URL", err)
			}
			if derived != nil {
				t.Fatalf("derived = %+v, want nil on failure", derived)
			}
		})
	}
}

func TestDerivedRemoteMCPAllowancesIgnoresNonRemoteServers(t *testing.T) {
	agent := NormalizedAgentSpec{
		Name: "worker",
		MCPServers: map[string]NormalizedMCPServerSpec{
			"local": {Type: "local", Command: "npx", URL: "not-a-url"},
		},
	}
	derived, err := DerivedRemoteMCPAllowances(agent)
	if err != nil {
		t.Fatalf("DerivedRemoteMCPAllowances returned error: %v", err)
	}
	if len(derived) != 0 {
		t.Fatalf("derived = %+v, want none for local servers", derived)
	}
}

// TestDerivedRemoteMCPAllowancesUnderGlobalDenyAll pins the daemon boundary
// behavior: the derived layer is appended after layering, so a global deny-all
// policy permits the agent's own remote MCP destinations while an explicit
// denial, whether global or agent, still refuses the destination.
func TestDerivedRemoteMCPAllowancesUnderGlobalDenyAll(t *testing.T) {
	agent := NormalizedAgentSpec{
		Name: "worker",
		MCPServers: map[string]NormalizedMCPServerSpec{
			"docs":    {Type: "remote", Transport: "http", URL: "https://docs.example.com/mcp"},
			"blocked": {Type: "remote", Transport: "http", URL: "https://blocked.example.com/mcp"},
		},
	}
	derived, err := DerivedRemoteMCPAllowances(agent)
	if err != nil {
		t.Fatalf("DerivedRemoteMCPAllowances returned error: %v", err)
	}
	global := &egress.NetworkDeclaration{
		Default: egress.Deny,
		Deny:    []egress.DenyEntry{{Host: "blocked.example.com", Port: 443, Protocol: egress.ProtocolAny}},
	}
	agentAllowAll := &egress.NetworkDeclaration{Default: egress.Allow}
	for name, agentDeclaration := range map[string]*egress.NetworkDeclaration{
		"agent undeclared":     nil,
		"agent allow-all":      agentAllowAll,
		"agent explicit empty": {Default: egress.Deny},
	} {
		t.Run(name, func(t *testing.T) {
			layered, err := egress.LayerNetworkDeclarations(global, agentDeclaration)
			if err != nil {
				t.Fatalf("LayerNetworkDeclarations returned error: %v", err)
			}
			layered.DerivedAllow = append(layered.DerivedAllow, derived...)
			policy, err := egress.EffectiveNetworkPolicy(layered, nil)
			if err != nil {
				t.Fatalf("EffectiveNetworkPolicy returned error: %v", err)
			}
			docs := egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "docs.example.com", Port: 443, Protocol: egress.ProtocolHTTPS})
			if got := egress.Decide(policy, docs); !got.Allowed() || got.RuleID != egress.DerivedAllowRuleID {
				t.Fatalf("docs decision = %+v, want an allow by %s under global deny-all", got, egress.DerivedAllowRuleID)
			}
			blocked := egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "blocked.example.com", Port: 443, Protocol: egress.ProtocolHTTPS})
			if got := egress.Decide(policy, blocked); got.Allowed() {
				t.Fatalf("blocked decision = %+v, want the explicit denial to win over the derived allowance", got)
			}
			other := egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "other.example.com", Port: 443, Protocol: egress.ProtocolHTTPS})
			if got := egress.Decide(policy, other); got.Allowed() {
				t.Fatalf("other decision = %+v, want global deny-all to hold", got)
			}
		})
	}
}

// TestDerivedRemoteMCPAllowancesRespectAgentExplicitDeny pins that the agent
// layer denial also precedes the derived allowance it would otherwise allow.
func TestDerivedRemoteMCPAllowancesRespectAgentExplicitDeny(t *testing.T) {
	agent := NormalizedAgentSpec{
		Name: "worker",
		MCPServers: map[string]NormalizedMCPServerSpec{
			"docs": {Type: "remote", Transport: "http", URL: "https://docs.example.com/mcp"},
		},
	}
	derived, err := DerivedRemoteMCPAllowances(agent)
	if err != nil {
		t.Fatalf("DerivedRemoteMCPAllowances returned error: %v", err)
	}
	agentDeclaration := &egress.NetworkDeclaration{
		Default: egress.Allow,
		Deny:    []egress.DenyEntry{{Host: "docs.example.com", Port: 443, Protocol: egress.ProtocolAny}},
	}
	layered, err := egress.LayerNetworkDeclarations(nil, agentDeclaration)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations returned error: %v", err)
	}
	layered.DerivedAllow = append(layered.DerivedAllow, derived...)
	policy, err := egress.EffectiveNetworkPolicy(layered, nil)
	if err != nil {
		t.Fatalf("EffectiveNetworkPolicy returned error: %v", err)
	}
	docs := egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "docs.example.com", Port: 443, Protocol: egress.ProtocolHTTPS})
	if got := egress.Decide(policy, docs); got.Allowed() {
		t.Fatalf("docs decision = %+v, want the agent explicit denial to win over the derived allowance", got)
	}
}
