package adapters

import (
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/samber/do/v2"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/deployment"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/egress"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestIntegrationRuntimeListenerEngineEndpoints(t *testing.T) {
	for _, tc := range []struct{ name, listen, base string }{
		{"derived address", "engine.example:7411", ""},
		{"explicit URL", ":7411", "http://engine.example:7411"},
		{"external endpoint", "", "http://engine.example:7411"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DATA_ROOT", t.TempDir())
			t.Setenv("HTTP_LISTEN", "127.0.0.1:7410")
			t.Setenv("AGENT_COMPOSE_RUNTIME_LISTEN_ADDR", tc.listen)
			t.Setenv("AGENT_COMPOSE_RUNTIME_BASE_URL", tc.base)
			t.Setenv("K8S_RUNTIME_BASE_URL", "")
			t.Setenv("AGENT_TELEMETRY_OTLP_ENDPOINT", "http://engine.example:4318")
			di := do.New()
			do.ProvideValue(di, slog.Default())
			cfg, err := appconfig.NewConfig(di)
			if err != nil {
				t.Fatal(err)
			}
			session := networkPolicyTestSession()
			session.EnvItems = []domain.SandboxEnvVar{{Name: "AGENT_COMPOSE_RUNTIME_BASE_URL", Value: "http://engine.example:7410"}}
			if got := egressProxyAddress(cfg, session); got != "engine.example:7411" {
				t.Fatalf("proxy address = %q", got)
			}
			bypass := egressProxyBypass(cfg, session)
			if slices.Contains(bypass, "engine.example") || !slices.Contains(bypass, "engine.example:7411") || !slices.Contains(bypass, "engine.example:4318") {
				t.Errorf("expected port-specific proxy bypass, got %v", bypass)
			}
			policies := driverSandboxNetworkPolicy{config: cfg, declarations: stubNetworkDeclarationResolver{
				declaration: &egress.NetworkDeclaration{Default: egress.Deny},
			}}
			driver, policy, err := policies.resolve(t.Context(), session)
			if err != nil {
				t.Fatal(err)
			}
			for _, endpoint := range []egress.Endpoint{
				{Host: "engine.example", Port: 7410, Protocol: egress.ProtocolHTTP},
				{Host: "engine.example", Port: 7410, Protocol: egress.ProtocolTCP},
				{Host: "engine.example", Port: 7411, Protocol: egress.ProtocolHTTP},
				{Host: "engine.example", Port: 4318, Protocol: egress.ProtocolHTTP},
			} {
				want := endpoint.Port != 7410
				if got := egress.Decide(policy, egress.NetworkRequest(session.Summary.ID, endpoint)); got.Allowed() != want {
					t.Errorf("proxy decision for %s = %v, want allowed=%t", endpoint.Name(), got.Action, want)
				}
				if got, err := driverpkg.DecideSandboxNetworkEgress(*driver, endpoint); err != nil || got.Allowed() != want {
					t.Errorf("driver decision for %s = %v, %v, want allowed=%t", endpoint.Name(), got.Action, err, want)
				}
			}
		})
	}
}

func TestEgressProxyBypassDefaultPortAndNamedControlPort(t *testing.T) {
	session := networkPolicyTestSession()

	externalDefaultPort := egressProxyBypass(&appconfig.Config{
		HttpListen:     "127.0.0.1:7410",
		RuntimeBaseURL: "http://engine.example",
	}, session)
	if slices.Contains(externalDefaultPort, "engine.example") || !slices.Contains(externalDefaultPort, "engine.example:80") {
		t.Fatalf("external default-port bypass = %v, want port-specific engine.example:80", externalDefaultPort)
	}

	sharedNamedControlPort := egressProxyBypass(&appconfig.Config{
		HttpListen:     "0.0.0.0:http",
		RuntimeBaseURL: "http://engine.example:80",
	}, session)
	if !slices.Contains(sharedNamedControlPort, "engine.example") || slices.Contains(sharedNamedControlPort, "engine.example:80") {
		t.Fatalf("shared named-port bypass = %v, want host-only engine.example", sharedNamedControlPort)
	}
}

func TestRuntimeListenerProxyAndEngineUseGuestEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   deployment.Mode
		driver string
		listen string
		want   string
	}{
		{"Pod override", deployment.ModeK8s, "k8s", ":7412", "pods.example:7412"},
		{"other drivers", deployment.ModeDocker, "docker", ":7412", "engine.example:7412"},
		{"external port without split", deployment.ModeDocker, "docker", "", "engine.example:7412"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &appconfig.Config{
				HttpListen:        ":7410",
				RuntimeListenAddr: tc.listen,
				RuntimeBaseURL:    "http://engine.example:7412",
				K8sRuntimeBaseURL: "http://pods.example:7412",
				DeploymentMode:    tc.mode,
			}
			session := networkPolicyTestSession()
			session.Summary.Driver = tc.driver
			mediation := NewSandboxEgressProxy(cfg, newEgressProxyTestStore(), egressProxyTestSandboxes{session: session},
				stubNetworkDeclarationResolver{declaration: denyDeclaration()}, nil)
			items, err := mediation.enable(t.Context(), session)
			if err != nil {
				t.Fatal(err)
			}
			env := envValues(items)
			address, err := url.Parse(env["HTTP_PROXY"])
			if err != nil || address.Host != tc.want {
				t.Fatalf("proxy must use %s", tc.want)
			}
			for _, key := range []string{"NO_PROXY", "no_proxy"} {
				if !slices.Equal(strings.Split(env[key], ","), []string{"127.0.0.1", "localhost", tc.want}) {
					t.Errorf("%s = %q, want only loopback and %s", key, env[key], tc.want)
				}
			}
			policy, _, err := mediation.networkPolicies.resolve(t.Context(), session)
			if err != nil {
				t.Fatal(err)
			}
			if len(policy.EngineEndpoints) != 1 || policy.EngineEndpoints[0].Endpoint.Name() != tc.want+"/http" {
				t.Errorf("engine endpoints = %+v, want only %s", policy.EngineEndpoints, tc.want)
			}
		})
	}
}
