package api

import (
	"testing"

	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	"github.com/chaitin/agent-compose/pkg/compose"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/egress"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

func TestSandboxNetworkTransportRoundTripsThroughProto(t *testing.T) {
	spec := mustNormalizeNetworkCompose(t, `
name: network-transport-proto
agents:
  worker:
    provider: codex
    policy:
      network:
        default: deny-all
        allow:
          - host: api.example.com
            port: 443
            methods: [GET]
          - host: dns.example.com
            port: 53
            transport: udp
        deny:
          - host: blocked.example.com
            port: 53
            transport: any
`)
	wantHash, err := spec.Hash()
	if err != nil {
		t.Fatalf("Hash() error = %v", err)
	}
	mapped := SandboxSpecToProto(spec.Agents[0].PolicyBlock())
	encoded, err := proto.Marshal(mapped)
	if err != nil {
		t.Fatalf("proto.Marshal() error = %v", err)
	}
	decoded := &agentcomposev2.SandboxSpec{}
	if err := proto.Unmarshal(encoded, decoded); err != nil {
		t.Fatalf("proto.Unmarshal() error = %v", err)
	}
	network := decoded.GetNetwork()
	if network == nil || len(network.GetAllow()) != 2 || len(network.GetDeny()) != 1 {
		t.Fatalf("decoded network = %+v, want two allowances and one denial", network)
	}
	allow := network.GetAllow()
	if allow[0].GetHost() != "api.example.com" || allow[0].GetTransport() != "" {
		t.Fatalf("allow[0] = %+v, want the default TCP transport omitted", allow[0])
	}
	if allow[1].GetHost() != "dns.example.com" || allow[1].GetTransport() != "udp" {
		t.Fatalf("allow[1] = %+v, want the udp transport", allow[1])
	}
	if deny := network.GetDeny()[0]; deny.GetHost() != "blocked.example.com" || deny.GetTransport() != "any" {
		t.Fatalf("deny[0] = %+v, want the any transport", deny)
	}

	shape := policyYAMLShape(decoded)
	networkShape, ok := shape["network"].(map[string]any)
	if !ok {
		t.Fatalf("network shape = %#v, want a mapping", shape["network"])
	}
	allowShape, ok := networkShape["allow"].([]map[string]any)
	if !ok || len(allowShape) != 2 {
		t.Fatalf("allow shape = %#v, want two entries", networkShape["allow"])
	}
	if _, present := allowShape[0]["transport"]; present {
		t.Fatalf("default transport appeared in YAML shape: %#v", allowShape[0])
	}
	if allowShape[1]["transport"] != "udp" {
		t.Fatalf("allow[1] transport in YAML shape = %#v, want udp", allowShape[1]["transport"])
	}

	raw, err := yaml.Marshal(map[string]any{
		"name": "network-transport-proto",
		"agents": map[string]any{
			"worker": map[string]any{
				"provider": "codex",
				"policy":   shape,
			},
		},
	})
	if err != nil {
		t.Fatalf("yaml.Marshal() error = %v", err)
	}
	parsed, err := compose.Parse(raw)
	if err != nil {
		t.Fatalf("compose.Parse(round trip) error = %v", err)
	}
	normalized, err := compose.Normalize(parsed, compose.NormalizeOptions{})
	if err != nil {
		t.Fatalf("compose.Normalize(round trip) error = %v", err)
	}
	gotHash, err := normalized.Hash()
	if err != nil {
		t.Fatalf("round-trip Hash() error = %v", err)
	}
	if gotHash != wantHash {
		t.Fatalf("proto round trip hash = %s, want %s", gotHash, wantHash)
	}
}

func TestNetworkPolicyReportsToProtoCarriesTransport(t *testing.T) {
	reports := []driverpkg.AgentNetworkPolicyReport{{
		Agent:     "worker",
		Driver:    "docker",
		Declared:  true,
		Restricts: true,
		Default:   egress.Deny,
		Allow: []egress.DeclaredAllowance{{
			Endpoint:  "dns.example.com:53/*",
			Transport: egress.TransportUDP,
		}},
		Deny: []egress.DeclaredDenial{{
			Endpoint:  "blocked.example.com:53/*",
			Transport: egress.TransportAny,
		}},
	}}
	mapped := NetworkPolicyReportsToProto(reports)
	if len(mapped) != 1 {
		t.Fatalf("mapped = %+v, want one report", mapped)
	}
	allow := mapped[0].GetAllow()
	if len(allow) != 1 || allow[0].GetTransport() != "udp" {
		t.Fatalf("allow = %+v, want the udp transport", allow)
	}
	deny := mapped[0].GetDeny()
	if len(deny) != 1 || deny[0].GetTransport() != "any" {
		t.Fatalf("deny = %+v, want the any transport", deny)
	}
}
