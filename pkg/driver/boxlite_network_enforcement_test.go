//go:build linux && cgo && boxlitecgo

package driver

import (
	"context"
	"errors"
	"testing"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/egress"
)

// TestBoxliteEnsureSandboxRefusesDeclaredDefaultDeny pins that the BoxLite
// driver invokes the fail-closed gate before it creates any box. The driver
// reports no egress strength, so a deployment that configured
// EGRESS_UNENFORCEABLE_POLICY=refuse must get the machine-consumable reason
// rather than a sandbox with unrestricted egress - the exact gap that let a deny
// declaration silently start an open sandbox on BoxLite. The mode is set here
// because it is a deployment choice: the default starts the sandbox and reports.
func TestBoxliteEnsureSandboxRefusesDeclaredDefaultDeny(t *testing.T) {
	runtime := &cgoSandboxRuntime{config: &appconfig.Config{EgressUnenforceablePolicy: appconfig.EgressUnenforceableRefuse}}
	sandbox := &Sandbox{
		Summary:       SandboxSummary{ID: "sandbox-boxlite-deny"},
		NetworkPolicy: &SandboxNetworkPolicy{Default: egress.Deny},
	}

	_, err := runtime.EnsureSandbox(context.Background(), sandbox, VMState{}, ProxyState{})
	if !errors.Is(err, ErrSandboxNetworkEnforcementUnavailable) {
		t.Fatalf("EnsureSandbox() error = %v, want ErrSandboxNetworkEnforcementUnavailable", err)
	}
}

// TestBoxliteEnsureSandboxUDPCapabilityFollowsSandboxInitConfiguration pins
// that the BoxLite creation gate derives its UDP capability from whether the
// sandbox actually uses sandbox-init egress enforcement, not from a hardcoded
// proxy-only assumption. BoxLite runs the same sandbox-init mediation and
// capability handshake as Docker and Kubernetes, so an init-enforcing sandbox
// relays declared UDP through the forward proxy and does not refuse a
// restricting policy, while a sandbox without init enforcement keeps the
// refusal. The error the gate-passing cases return comes from the deliberately
// undecodable workspace mount, before any BoxLite FFI call, so these cases need
// no KVM host; a live BoxLite UDP relay run remains separately outstanding.
func TestBoxliteEnsureSandboxUDPCapabilityFollowsSandboxInitConfiguration(t *testing.T) {
	udpAllow := []egress.AllowEntry{{Host: "dns.example.com", Port: 53, Protocol: egress.ProtocolAny, Transport: egress.TransportUDP}}
	mediated := func(policy SandboxNetworkPolicy) SandboxNetworkPolicy {
		policy.MediatedByForwardProxy = true
		return policy
	}
	refuse := appconfig.EgressUnenforceableRefuse
	tests := []struct {
		name        string
		config      *appconfig.Config
		vmState     VMState
		policy      SandboxNetworkPolicy
		wantRefusal bool
	}{
		{
			name: "init enabled with egress enforce relays declared UDP",
			config: &appconfig.Config{
				SandboxInitEnabled:        true,
				SandboxInitEgress:         "enforce",
				EgressUnenforceablePolicy: refuse,
			},
			policy: mediated(SandboxNetworkPolicy{Default: egress.Deny, Allow: udpAllow}),
		},
		{
			name: "init disabled leaves declared UDP unenforced and refuses it",
			config: &appconfig.Config{
				SandboxInitEgress:         "enforce",
				EgressUnenforceablePolicy: refuse,
			},
			policy:      mediated(SandboxNetworkPolicy{Default: egress.Deny, Allow: udpAllow}),
			wantRefusal: true,
		},
		{
			name: "init enabled without egress enforce keeps UDP unenforced",
			config: &appconfig.Config{
				SandboxInitEnabled:        true,
				SandboxInitEgress:         "audit",
				EgressUnenforceablePolicy: refuse,
			},
			policy:      mediated(SandboxNetworkPolicy{Default: egress.Deny, Allow: udpAllow}),
			wantRefusal: true,
		},
		{
			name: "init enabled with egress enforce covers implicit UDP default deny",
			config: &appconfig.Config{
				SandboxInitEnabled:        true,
				SandboxInitEgress:         "enforce",
				EgressUnenforceablePolicy: refuse,
			},
			policy: mediated(SandboxNetworkPolicy{Default: egress.Deny, Allow: []egress.AllowEntry{mustAllow(t, "api.example.com", 443, egress.ProtocolHTTPS)}}),
		},
		{
			name: "recorded init enabled state enables relay when the flag is now off",
			config: &appconfig.Config{
				SandboxInitEgress:         "enforce",
				EgressUnenforceablePolicy: refuse,
			},
			vmState: VMState{SandboxInitState: SandboxInitStateEnabled},
			policy:  mediated(SandboxNetworkPolicy{Default: egress.Deny, Allow: udpAllow}),
		},
		{
			name: "recorded init disabled state keeps UDP unenforced when the flag is now on",
			config: &appconfig.Config{
				SandboxInitEnabled:        true,
				SandboxInitEgress:         "enforce",
				EgressUnenforceablePolicy: refuse,
			},
			vmState:     VMState{SandboxInitState: SandboxInitStateDisabled},
			policy:      mediated(SandboxNetworkPolicy{Default: egress.Deny, Allow: udpAllow}),
			wantRefusal: true,
		},
		{
			name: "unmediated init-enabled sandbox is still refused by the driver gate",
			config: &appconfig.Config{
				SandboxInitEnabled:        true,
				SandboxInitEgress:         "enforce",
				EgressUnenforceablePolicy: refuse,
			},
			policy:      SandboxNetworkPolicy{Default: egress.Deny, Allow: udpAllow},
			wantRefusal: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runtime := &cgoSandboxRuntime{config: test.config}
			policy := test.policy
			sandbox := &Sandbox{
				Summary:       SandboxSummary{ID: "sandbox-boxlite-udp"},
				NetworkPolicy: &policy,
				// An undecodable workspace mount fails right after the gate so
				// the test never reaches a BoxLite FFI call.
				Workspace: &SandboxWorkspace{Type: "file", ConfigJSON: "{"},
			}
			_, err := runtime.EnsureSandbox(context.Background(), sandbox, test.vmState, ProxyState{})
			if errors.Is(err, ErrSandboxNetworkEnforcementUnavailable) != test.wantRefusal {
				t.Fatalf("EnsureSandbox() error = %v, want refusal = %v", err, test.wantRefusal)
			}
			if !test.wantRefusal && err == nil {
				t.Fatal("EnsureSandbox() error = nil, want the workspace failure after the gate passed")
			}
		})
	}
}
