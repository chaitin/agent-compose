package compose

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/chaitin/agent-compose/pkg/egress"
)

func TestNormalizeSandboxNetworkTransport(t *testing.T) {
	normalize := func(allow string) *NormalizedProjectSpec {
		return mustNormalizeCompose(t, `
name: network-transport
agents:
  worker:
    provider: codex
    policy:
      network:
        default: deny-all
        allow:
          - host: api.example.com
            port: 443
`+allow, nil)
	}
	omitted := normalize("")
	explicitTCP := normalize("            transport: tcp\n")
	udp := normalize("            transport: udp\n")
	any := normalize("            transport: any\n")

	transports := map[string]struct {
		spec *NormalizedProjectSpec
		want string
	}{
		"omitted":      {spec: omitted, want: ""},
		"explicit tcp": {spec: explicitTCP, want: ""},
		"udp":          {spec: udp, want: "udp"},
		"any":          {spec: any, want: "any"},
	}
	for name, test := range transports {
		network := test.spec.Agents[0].PolicyBlock().Network
		if network == nil || len(network.Allow) != 1 {
			t.Fatalf("%s: network = %+v, want one allowance", name, network)
		}
		if got := network.Allow[0].Transport; got != test.want {
			t.Fatalf("%s: normalized transport = %q, want %q", name, got, test.want)
		}
	}

	canonical := func(spec *NormalizedProjectSpec) string {
		data, err := spec.MarshalCanonicalJSON(false)
		if err != nil {
			t.Fatalf("MarshalCanonicalJSON() error = %v", err)
		}
		return string(data)
	}
	if body := canonical(omitted); strings.Contains(body, `"transport"`) {
		t.Fatalf("omitted transport appeared in canonical JSON: %s", body)
	}
	if body := canonical(explicitTCP); strings.Contains(body, `"transport"`) {
		t.Fatalf("explicit TCP default appeared in canonical JSON: %s", body)
	}
	if body := canonical(udp); !strings.Contains(body, `"transport":"udp"`) {
		t.Fatalf("canonical JSON for udp transport = %s, want transport udp", body)
	}

	if mustHash(t, omitted) != mustHash(t, explicitTCP) {
		t.Fatal("the omitted transport and an explicit tcp transport hashed differently")
	}
	baseHash := mustHash(t, omitted)
	if mustHash(t, udp) == baseHash || mustHash(t, any) == baseHash {
		t.Fatal("declaring a non-TCP transport did not change the spec hash")
	}
	if mustHash(t, udp) == mustHash(t, any) {
		t.Fatal("udp and any transports hashed the same")
	}
}

func TestNormalizeSandboxNetworkTransportRejectsInvalidAndL7(t *testing.T) {
	tests := []struct {
		name        string
		entry       string
		wantPath    string
		wantMessage string
	}{
		{
			name:        "invalid allow transport",
			entry:       "allow:\n          - host: api.example.com\n            port: 443\n            transport: sctp",
			wantPath:    "agents.worker.policy.network.allow[0].transport",
			wantMessage: "transport must be one of",
		},
		{
			name:        "invalid deny transport",
			entry:       "deny:\n          - host: api.example.com\n            port: 443\n            transport: sctp",
			wantPath:    "agents.worker.policy.network.deny[0].transport",
			wantMessage: "transport must be one of",
		},
		{
			name:        "udp transport rejects methods",
			entry:       "allow:\n          - host: dns.example.com\n            port: 53\n            transport: udp\n            methods: [GET]",
			wantPath:    "agents.worker.policy.network.allow[0].methods",
			wantMessage: `methods require transport "tcp", got "udp"`,
		},
		{
			name:        "udp transport rejects paths",
			entry:       "allow:\n          - host: dns.example.com\n            port: 53\n            transport: udp\n            paths: [/v1/*]",
			wantPath:    "agents.worker.policy.network.allow[0].paths",
			wantMessage: `paths require transport "tcp", got "udp"`,
		},
		{
			name:        "udp transport rejects injected headers",
			entry:       "allow:\n          - host: dns.example.com\n            port: 53\n            transport: udp\n            inject_headers:\n              Authorization: Bearer ${TOKEN}",
			wantPath:    "agents.worker.policy.network.allow[0].inject_headers",
			wantMessage: `inject_headers require transport "tcp", got "udp"`,
		},
		{
			name:        "any transport rejects methods",
			entry:       "allow:\n          - host: dns.example.com\n            port: 53\n            transport: any\n            methods: [GET]",
			wantPath:    "agents.worker.policy.network.allow[0].methods",
			wantMessage: `methods require transport "tcp", got "any"`,
		},
		{
			name:        "any transport rejects paths",
			entry:       "allow:\n          - host: dns.example.com\n            port: 53\n            transport: any\n            paths: [/v1/*]",
			wantPath:    "agents.worker.policy.network.allow[0].paths",
			wantMessage: `paths require transport "tcp", got "any"`,
		},
		{
			name:        "any transport rejects injected headers",
			entry:       "allow:\n          - host: dns.example.com\n            port: 53\n            transport: any\n            inject_headers:\n              Authorization: Bearer ${TOKEN}",
			wantPath:    "agents.worker.policy.network.allow[0].inject_headers",
			wantMessage: `inject_headers require transport "tcp", got "any"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw := "name: network-transport\nagents:\n  worker:\n    provider: codex\n    policy:\n      network:\n        default: deny-all\n        " + test.entry + "\n"
			parsed, err := Parse([]byte(raw))
			if err == nil {
				_, err = Normalize(parsed, NormalizeOptions{})
			}
			if err == nil {
				t.Fatal("declaration was accepted, want a validation error")
			}
			var validation *ValidationError
			if !errors.As(err, &validation) {
				t.Fatalf("error = %v, want a *ValidationError", err)
			}
			if validation.Path != test.wantPath {
				t.Fatalf("validation path = %q, want %q", validation.Path, test.wantPath)
			}
			if !strings.Contains(validation.Message, test.wantMessage) {
				t.Fatalf("validation message = %q, want containing %q", validation.Message, test.wantMessage)
			}
		})
	}
}

func TestNormalizeSandboxNetworkTransportAcceptsL4OnlyFields(t *testing.T) {
	spec := mustNormalizeCompose(t, `
name: network-transport
agents:
  worker:
    provider: codex
    policy:
      network:
        default: deny-all
        allow:
          - host: dns.example.com
            port: 53
            transport: udp
            allowed_ips: [198.51.100.7]
            binaries: [/usr/bin/dig]
            enforcement: audit
        deny:
          - host: blocked.example.com
            port: 53
            transport: any
            binaries: [/usr/bin/dig]
`, nil)
	network := spec.Agents[0].PolicyBlock().Network
	allow := network.Allow[0]
	if allow.Transport != "udp" || !reflect.DeepEqual(allow.AllowedIPs, []string{"198.51.100.7/32"}) ||
		!reflect.DeepEqual(allow.Binaries, []string{"/usr/bin/dig"}) || allow.Enforcement != string(egress.EnforcementAudit) {
		t.Fatalf("UDP allowance = %+v, want transport, address, binary, and audit fields carried", allow)
	}
	if network.Deny[0].Transport != "any" || !reflect.DeepEqual(network.Deny[0].Binaries, []string{"/usr/bin/dig"}) {
		t.Fatalf("deny allowance = %+v, want any transport with binaries", network.Deny[0])
	}
	declaration, err := network.EgressDeclaration()
	if err != nil {
		t.Fatalf("EgressDeclaration() error = %v", err)
	}
	if err := declaration.Validate(); err != nil {
		t.Fatalf("declaration.Validate() error = %v", err)
	}
	if declaration.Allow[0].Transport != egress.TransportUDP || declaration.Deny[0].Transport != egress.TransportAny {
		t.Fatalf("declaration = %+v, want the transports carried into the decision model", declaration)
	}
}

func TestNormalizeSandboxNetworkTransportDedupeAndOrdering(t *testing.T) {
	normalize := func(entries string) (*NormalizedProjectSpec, error) {
		raw := "name: network-transport\nagents:\n  worker:\n    provider: codex\n    policy:\n      network:\n        default: deny-all\n        allow:\n" + entries
		parsed, err := Parse([]byte(raw))
		if err != nil {
			return nil, err
		}
		return Normalize(parsed, NormalizeOptions{})
	}

	ordered, err := normalize(`          - host: api.example.com
            port: 443
            transport: udp
          - host: api.example.com
            port: 443
          - host: api.example.com
            port: 443
            transport: any
`)
	if err != nil {
		t.Fatalf("Normalize() error = %v", err)
	}
	allow := ordered.Agents[0].PolicyBlock().Network.Allow
	if len(allow) != 3 {
		t.Fatalf("allow = %+v, want one entry per transport", allow)
	}
	wantTransport := []string{"", "any", "udp"}
	for index := range allow {
		if allow[index].Transport != wantTransport[index] {
			t.Fatalf("allow[%d].Transport = %q, want %q (sorted host, port, transport)", index, allow[index].Transport, wantTransport[index])
		}
	}

	reordered, err := normalize(`          - host: api.example.com
            port: 443
            transport: any
          - host: api.example.com
            port: 443
            transport: udp
          - host: api.example.com
            port: 443
            transport: tcp
`)
	if err != nil {
		t.Fatalf("Normalize(reordered) error = %v", err)
	}
	if mustHash(t, ordered) != mustHash(t, reordered) {
		t.Fatal("allow entry order changed the hash across transports")
	}

	duplicates := map[string]string{
		"default and explicit tcp": `          - host: api.example.com
            port: 443
          - host: API.example.com
            port: 443
            transport: tcp
`,
		"same udp transport": `          - host: api.example.com
            port: 443
            transport: udp
          - host: api.example.com
            port: 443
            transport: UDP
`,
	}
	for name, entries := range duplicates {
		if _, err := normalize(entries); err == nil || !strings.Contains(err.Error(), "duplicate allow entry") {
			t.Fatalf("%s: error = %v, want duplicate allow entry", name, err)
		}
	}
}

func TestEgressDeclarationCarriesTransportAndRejectsTamperedL7(t *testing.T) {
	spec := mustNormalizeCompose(t, `
name: network-transport
agents:
  worker:
    provider: codex
    policy:
      network:
        default: deny-all
        allow:
          - host: a.example.com
            port: 443
            methods: [GET]
          - host: b.example.com
            port: 53
            transport: udp
          - host: c.example.com
            port: 8080
            transport: any
        deny:
          - host: blocked.example.com
            port: 80
`, nil)
	network := spec.Agents[0].PolicyBlock().Network
	declaration, err := network.EgressDeclaration()
	if err != nil {
		t.Fatalf("EgressDeclaration() error = %v", err)
	}
	if len(declaration.Allow) != 3 {
		t.Fatalf("declaration.Allow = %+v, want three entries", declaration.Allow)
	}
	for _, index := range []int{0, 1, 2} {
		want := []egress.Transport{egress.TransportTCP, egress.TransportUDP, egress.TransportAny}[index]
		if declaration.Allow[index].Transport != want {
			t.Fatalf("declaration.Allow[%d].Transport = %q, want %q", index, declaration.Allow[index].Transport, want)
		}
	}
	if declaration.Deny[0].Transport != egress.TransportTCP {
		t.Fatalf("declaration.Deny[0].Transport = %q, want tcp default", declaration.Deny[0].Transport)
	}
	if err := declaration.Validate(); err != nil {
		t.Fatalf("declaration.Validate() error = %v", err)
	}
	policy, err := egress.CompileNetworkPolicy(declaration, nil)
	if err != nil {
		t.Fatalf("CompileNetworkPolicy() error = %v", err)
	}
	if got := egress.Decide(policy, egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "b.example.com", Port: 53, Protocol: egress.ProtocolUDP})); !got.Allowed() {
		t.Fatalf("UDP request to the compiled policy = %+v, want allow", got)
	}
	if got := egress.Decide(policy, egress.NetworkRequest("sandbox-1", egress.Endpoint{Host: "b.example.com", Port: 53, Protocol: egress.ProtocolTCP})); got.Allowed() {
		t.Fatalf("TCP request to the UDP allowance = %+v, want deny", got)
	}

	tampered := &NormalizedSandboxNetworkSpec{
		Default: SandboxNetworkDefaultDenyAll,
		Allow: []NormalizedSandboxNetworkAllowSpec{{
			Host: "dns.example.com", Port: 53, Transport: "udp", Methods: []string{"GET"},
		}},
	}
	if _, err := tampered.EgressDeclaration(); err == nil || !strings.Contains(err.Error(), "transport") {
		t.Fatalf("EgressDeclaration(tampered L7 UDP) error = %v, want a transport rejection", err)
	}
}

func TestCanonicalJSONRoundTripPreservesTransport(t *testing.T) {
	spec := mustNormalizeCompose(t, `
name: network-transport
agents:
  worker:
    provider: codex
    policy:
      network:
        default: deny-all
        allow:
          - host: dns.example.com
            port: 53
            transport: udp
          - host: any.example.com
            port: 8080
            transport: any
        deny:
          - host: blocked.example.com
            port: 443
            transport: udp
`, nil)
	canonical, err := spec.MarshalCanonicalJSON(false)
	if err != nil {
		t.Fatalf("MarshalCanonicalJSON() error = %v", err)
	}
	decoded, err := ParseCanonicalJSON(canonical)
	if err != nil {
		t.Fatalf("ParseCanonicalJSON() error = %v", err)
	}
	if mustHash(t, spec) != mustHash(t, decoded) {
		t.Fatal("canonical JSON round trip changed the spec hash")
	}
	originalDeclaration, err := spec.Agents[0].PolicyBlock().Network.EgressDeclaration()
	if err != nil {
		t.Fatalf("original EgressDeclaration() error = %v", err)
	}
	decodedDeclaration, err := decoded.Agents[0].PolicyBlock().Network.EgressDeclaration()
	if err != nil {
		t.Fatalf("decoded EgressDeclaration() error = %v", err)
	}
	if !reflect.DeepEqual(originalDeclaration, decodedDeclaration) {
		t.Fatalf("round-trip declaration = %+v, want %+v", decodedDeclaration, originalDeclaration)
	}
	reencoded, err := decoded.MarshalCanonicalJSON(false)
	if err != nil {
		t.Fatalf("re-encode canonical JSON error = %v", err)
	}
	if string(reencoded) != string(canonical) {
		t.Fatalf("canonical JSON changed after round trip:\nbefore: %s\nafter:  %s", canonical, reencoded)
	}
}

func TestRemovedProtocolStillRejectedAlongsideTransport(t *testing.T) {
	raw := "name: network-transport\nagents:\n  worker:\n    provider: codex\n    policy:\n      network:\n        default: deny-all\n        allow:\n          - host: api.example.com\n            port: 443\n            transport: udp\n            protocol: https\n"
	parsed, err := Parse([]byte(raw))
	if err == nil {
		_, err = Normalize(parsed, NormalizeOptions{})
	}
	if err == nil || !strings.Contains(err.Error(), "protocol was removed from network entries") {
		t.Fatalf("error = %v, want the removed protocol rejection", err)
	}
	if !strings.Contains(err.Error(), "transport") || strings.Contains(err.Error(), "match any protocol") {
		t.Fatalf("error = %v, want the migration to point at transport rather than claim entries match any protocol", err)
	}

	canonical := []byte(`{"name":"legacy-transport","agents":[{"name":"worker","policy":{"network":{"default":"deny-all","allow":[{"host":"api.example.com","port":443,"transport":"udp","protocol":"https"}]}}}]}`)
	if _, err := ParseCanonicalJSON(canonical); err == nil || !strings.Contains(err.Error(), "removed protocol field") {
		t.Fatalf("ParseCanonicalJSON() error = %v, want the removed protocol rejection", err)
	}
}
