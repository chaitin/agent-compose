package runs

import (
	"context"
	"reflect"
	"testing"

	"github.com/chaitin/agent-compose/pkg/egress"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func resolveDerivedForSpec(t *testing.T, specJSON string) *egress.ResolvedNetworkDeclaration {
	t.Helper()
	resolver, err := NewSandboxRunTargetResolver(&networkDeclarationStoreStub{agents: map[string]domain.ProjectAgentRecord{
		"agent-1": {ID: "agent-1", ProjectID: "project-1", AgentName: "worker", SpecJSON: specJSON},
	}})
	if err != nil {
		t.Fatalf("NewSandboxRunTargetResolver returned error: %v", err)
	}
	resolved, err := resolver.ResolveNetworkDeclaration(context.Background(), sandboxWithTags("sandbox-1",
		domain.SandboxTag{Name: domain.AgentSandboxTagID, Value: "agent-1"}))
	if err != nil {
		t.Fatalf("ResolveNetworkDeclaration returned error: %v", err)
	}
	if resolved == nil {
		t.Fatal("ResolveNetworkDeclaration returned nil for a managed agent")
	}
	return resolved
}

func TestResolveNetworkDeclarationDerivesRemoteMCPAllowancesFromCurrentSpec(t *testing.T) {
	store := &networkDeclarationStoreStub{agents: map[string]domain.ProjectAgentRecord{
		"agent-1": {ID: "agent-1", ProjectID: "project-1", AgentName: "worker", SpecJSON: `{
			"name":"worker",
			"mcp_servers":{
				"docs":{"type":"remote","transport":"http","url":"https://docs.example.com/mcp"},
				"local":{"type":"local","command":"npx"}
			},
			"policy":{"stopped_runtime_policy":"remove","network":{"default":"deny-all"}}
		}`},
	}}
	resolver, err := NewSandboxRunTargetResolver(store)
	if err != nil {
		t.Fatalf("NewSandboxRunTargetResolver returned error: %v", err)
	}
	sandbox := sandboxWithTags("sandbox-1", domain.SandboxTag{Name: domain.AgentSandboxTagID, Value: "agent-1"})

	resolved, err := resolver.ResolveNetworkDeclaration(context.Background(), sandbox)
	if err != nil {
		t.Fatalf("ResolveNetworkDeclaration returned error: %v", err)
	}
	if resolved.Declaration == nil || resolved.Declaration.Default != egress.Deny {
		t.Fatalf("declaration = %+v, want the declared deny policy", resolved.Declaration)
	}
	want := []egress.AllowEntry{{Host: "docs.example.com", Port: 443, Protocol: egress.ProtocolAny}}
	if !reflect.DeepEqual(resolved.DerivedAllow, want) || resolved.DerivedAllowErr != nil {
		t.Fatalf("derived = %+v err = %v, want %+v", resolved.DerivedAllow, resolved.DerivedAllowErr, want)
	}

	// Editing the current agent definition changes the next resolution: the
	// resolver reads the stored spec on every call instead of caching a derived
	// layer from a previous definition.
	store.agents["agent-1"] = domain.ProjectAgentRecord{ID: "agent-1", ProjectID: "project-1", AgentName: "worker", SpecJSON: `{
		"name":"worker",
		"mcp_servers":{
			"docs":{"type":"remote","transport":"http","url":"https://docs.example.com/mcp"},
			"new":{"type":"remote","transport":"sse","url":"http://203.0.113.10:8080/sse"}
		},
		"policy":{"stopped_runtime_policy":"remove","network":{"default":"deny-all"}}
	}`}
	resolved, err = resolver.ResolveNetworkDeclaration(context.Background(), sandbox)
	if err != nil {
		t.Fatalf("ResolveNetworkDeclaration after spec update returned error: %v", err)
	}
	want = []egress.AllowEntry{
		{Host: "203.0.113.10", Port: 8080, Protocol: egress.ProtocolAny},
		{Host: "docs.example.com", Port: 443, Protocol: egress.ProtocolAny},
	}
	if !reflect.DeepEqual(resolved.DerivedAllow, want) {
		t.Fatalf("derived after spec update = %+v, want %+v", resolved.DerivedAllow, want)
	}
}

func TestResolveNetworkDeclarationDerivesRemoteMCPWithoutADeclaration(t *testing.T) {
	resolved := resolveDerivedForSpec(t, `{
		"name":"worker",
		"mcp_servers":{"docs":{"type":"remote","transport":"http","url":"https://docs.example.com/mcp"}}
	}`)
	if resolved.Declaration != nil {
		t.Fatalf("declaration = %+v, want nil for an agent that declared no network policy", resolved.Declaration)
	}
	want := []egress.AllowEntry{{Host: "docs.example.com", Port: 443, Protocol: egress.ProtocolAny}}
	if !reflect.DeepEqual(resolved.DerivedAllow, want) || resolved.DerivedAllowErr != nil {
		t.Fatalf("derived = %+v err = %v, want %+v", resolved.DerivedAllow, resolved.DerivedAllowErr, want)
	}
}

func TestResolveNetworkDeclarationDefersInvalidRemoteMCPURL(t *testing.T) {
	for name, specJSON := range map[string]string{
		"restricting declaration": `{
			"name":"worker",
			"mcp_servers":{"docs":{"type":"remote","transport":"http","url":"not-a-url"}},
			"policy":{"network":{"default":"deny-all"}}
		}`,
		"permissive declaration": `{
			"name":"worker",
			"mcp_servers":{"docs":{"type":"remote","transport":"http","url":"not-a-url"}},
			"policy":{"network":{"default":"allow-all"}}
		}`,
		"undeclared declaration": `{
			"name":"worker",
			"mcp_servers":{"docs":{"type":"remote","transport":"http","url":"not-a-url"}}
		}`,
	} {
		t.Run(name, func(t *testing.T) {
			// Resolving the spec itself succeeds so a non-restricting deployment
			// keeps working; the caller fails closed only when the effective
			// policy restricts and the derived layer is needed.
			resolved := resolveDerivedForSpec(t, specJSON)
			if resolved.DerivedAllowErr == nil {
				t.Fatal("DerivedAllowErr = nil, want the remote URL derivation failure recorded")
			}
			if len(resolved.DerivedAllow) != 0 {
				t.Fatalf("DerivedAllow = %+v, want none on failure", resolved.DerivedAllow)
			}
		})
	}
}

// TestResolvedDeclarationPlusDerivedLayerUnderGlobalDenyAll runs the resolved
// input through the same layering and compilation the runtime seam performs:
// an agent with no declaration of its own stays allowed for its remote MCP
// under a global deny-all, while an explicit daemon denial still wins.
func TestResolvedDeclarationPlusDerivedLayerUnderGlobalDenyAll(t *testing.T) {
	resolved := resolveDerivedForSpec(t, `{
		"name":"worker",
		"mcp_servers":{
			"docs":{"type":"remote","transport":"http","url":"https://docs.example.com/mcp"},
			"blocked":{"type":"remote","transport":"http","url":"https://blocked.example.com/mcp"}
		}
	}`)
	global := &egress.NetworkDeclaration{
		Default: egress.Deny,
		Deny:    []egress.DenyEntry{{Host: "blocked.example.com", Port: 443, Protocol: egress.ProtocolAny}},
	}
	layered, err := egress.LayerNetworkDeclarations(global, resolved.Declaration)
	if err != nil {
		t.Fatalf("LayerNetworkDeclarations returned error: %v", err)
	}
	if layered.Restricts() && resolved.DerivedAllowErr != nil {
		t.Fatalf("effective policy restricts but derivation failed: %v", resolved.DerivedAllowErr)
	}
	layered.DerivedAllow = append(layered.DerivedAllow, resolved.DerivedAllow...)
	policy, err := egress.EffectiveNetworkPolicy(layered, nil)
	if err != nil {
		t.Fatalf("EffectiveNetworkPolicy returned error: %v", err)
	}
	if got := egress.Decide(policy, egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "docs.example.com", Port: 443, Protocol: egress.ProtocolHTTPS})); !got.Allowed() || got.RuleID != egress.DerivedAllowRuleID {
		t.Fatalf("docs decision = %+v, want an allow by %s", got, egress.DerivedAllowRuleID)
	}
	if got := egress.Decide(policy, egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "blocked.example.com", Port: 443, Protocol: egress.ProtocolHTTPS})); got.Allowed() {
		t.Fatalf("blocked decision = %+v, want the explicit denial to win", got)
	}
}
