//go:build k8scompose

package driver

import (
	"context"
	"testing"

	"github.com/chaitin/agent-compose/pkg/egress"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestK8sEnforceCreatesDefaultDenyEgressNetworkPolicy(t *testing.T) {
	r, clientset := newTestK8sRuntime()
	r.config.SandboxInitEnabled = true
	r.config.SandboxInitEgress = "enforce"
	sandbox := testSandbox(t, "sandbox-egress-policy")
	sandbox.NetworkPolicy = &SandboxNetworkPolicy{
		Default:                egress.Deny,
		MediatedByForwardProxy: true,
		EngineEndpoints: []egress.EngineEndpoint{{
			Purpose: egress.PurposeLLMFacade,
			Endpoint: egress.Endpoint{
				Host: "10.2.96.126", Port: 17413, Protocol: egress.ProtocolAny,
			},
			Source: "AGENT_COMPOSE_RUNTIME_BASE_URL",
		}},
	}
	pod, err := r.createPod(context.Background(), clientset, sandbox, VMState{}, ProxyState{})
	if err != nil {
		t.Fatalf("createPod() error = %v", err)
	}
	if err := r.ensureK8sEgressNetworkPolicy(context.Background(), clientset, pod, sandbox, VMState{}); err != nil {
		t.Fatalf("ensureK8sEgressNetworkPolicy() error = %v", err)
	}
	policies, err := clientset.NetworkingV1().NetworkPolicies("default").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list NetworkPolicies: %v", err)
	}
	if len(policies.Items) != 1 {
		t.Fatalf("NetworkPolicies = %d, want one per-sandbox egress policy", len(policies.Items))
	}
	policy := policies.Items[0]
	if len(policy.Spec.PolicyTypes) != 1 || policy.Spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress {
		t.Fatalf("policy types = %v, want egress", policy.Spec.PolicyTypes)
	}
	if len(policy.Spec.Egress) != 1 {
		t.Fatalf("egress rules = %+v, want one engine endpoint rule", policy.Spec.Egress)
	}
	rule := policy.Spec.Egress[0]
	if len(rule.To) != 1 || rule.To[0].IPBlock == nil || rule.To[0].IPBlock.CIDR != "10.2.96.126/32" {
		t.Fatalf("egress destination = %+v, want 10.2.96.126/32", rule.To)
	}
	if len(rule.Ports) != 2 {
		t.Fatalf("egress ports = %+v, want TCP and UDP 17413", rule.Ports)
	}
}

func TestK8sEnforceWithoutPolicyDoesNotCreateNetworkPolicy(t *testing.T) {
	r, clientset := newTestK8sRuntime()
	r.config.SandboxInitEnabled = true
	r.config.SandboxInitEgress = "enforce"
	sandbox := testSandbox(t, "sandbox-no-policy")
	pod, err := r.createPod(context.Background(), clientset, sandbox, VMState{}, ProxyState{})
	if err != nil {
		t.Fatalf("createPod() error = %v", err)
	}
	if err := r.ensureK8sEgressNetworkPolicy(context.Background(), clientset, pod, sandbox, VMState{}); err != nil {
		t.Fatalf("ensureK8sEgressNetworkPolicy() error = %v", err)
	}
	policies, err := clientset.NetworkingV1().NetworkPolicies("default").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list NetworkPolicies: %v", err)
	}
	if len(policies.Items) != 0 {
		t.Fatalf("NetworkPolicies = %d, want none for an unmediated sandbox", len(policies.Items))
	}
}

func TestK8sRuntimeListenerPodAndNetworkPolicy(t *testing.T) {
	for _, tc := range []struct{ name, override, host string }{
		{"daemon address", "", "192.0.2.10"},
		{"Pod override", "http://192.0.2.20:7412", "192.0.2.20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, clientset := newTestK8sRuntime()
			r.config.HttpListen = ":7410"
			r.config.RuntimeListenAddr = ":7412"
			r.config.RuntimeBaseURL = "http://192.0.2.10:7412"
			r.config.K8sRuntimeBaseURL = tc.override
			sandbox := testSandbox(t, "sandbox-runtime")
			sandbox.RuntimeEnvItems = []SandboxEnvVar{{Name: "AGENT_COMPOSE_RUNTIME_BASE_URL", Value: "http://192.0.2.10:7410"}}
			pod, err := r.createPod(t.Context(), clientset, sandbox, VMState{}, ProxyState{})
			if err != nil {
				t.Fatal(err)
			}
			var base string
			for _, item := range pod.Spec.Containers[0].Env {
				if item.Name == "AGENT_COMPOSE_RUNTIME_BASE_URL" {
					base = item.Value
				}
			}
			if base != "http://"+tc.host+":7412" {
				t.Fatalf("Pod runtime URL = %q, want %s on the workload port", base, tc.host)
			}
			endpoints, err := egress.EngineEndpoints(egress.EngineEndpointConfig{RuntimeBaseURL: base})
			if err != nil {
				t.Fatal(err)
			}
			policy, err := k8sEgressNetworkPolicy(t.Context(), pod, &SandboxNetworkPolicy{EngineEndpoints: endpoints})
			if err != nil {
				t.Fatal(err)
			}
			rules := policy.Spec.Egress
			if len(rules) != 1 || len(rules[0].To) != 1 || len(rules[0].Ports) != 1 {
				t.Fatalf("expected one Pod egress destination and port, got %+v", rules)
			}
			block, port := rules[0].To[0].IPBlock, rules[0].Ports[0]
			if block == nil || block.CIDR != tc.host+"/32" || port.Port == nil || port.Port.IntValue() != 7412 ||
				port.Protocol == nil || *port.Protocol != corev1.ProtocolTCP {
				t.Errorf("unexpected Pod egress destination or port: %+v, %+v", block, port)
			}
		})
	}
}
