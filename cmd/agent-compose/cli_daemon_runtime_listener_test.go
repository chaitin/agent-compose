package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
	"github.com/chaitin/agent-compose/proto/health/v1/healthv1connect"
)

func TestIntegrationDaemonRuntimeListener(t *testing.T) {
	for _, tc := range []struct {
		name, management string
		split            bool
	}{
		{"shared", "127.0.0.1:0", false},
		{"split", "127.0.0.1:0", true},
		{"Unix management", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listen := ""
			if tc.split {
				listen = freeTCPListenAddress(t)
			}
			t.Setenv(config.RuntimeListenAddrEnvName, listen)
			t.Setenv("AGENT_COMPOSE_RUNTIME_BASE_URL", "")
			t.Setenv("AGENT_COMPOSE_AUTH_TOKEN", t.Name())
			app, cancel := newTestDaemonAppWithSocketAndTCP(t, shortUnixSocketPath(t), tc.management, nil)
			defer cancel()
			servers, err := app.listen()
			if err != nil {
				t.Fatal(err)
			}
			errCh := servers.serve(app.Logger)
			defer func() {
				if err := app.shutdown(servers); err != nil {
					t.Error(err)
				}
				for range servers.items {
					if err := <-errCh; err != nil {
						t.Error(err)
					}
				}
			}()

			addresses := map[string]string{}
			for _, server := range servers.items {
				addresses[server.name] = server.listener.Addr().String()
			}
			control := addresses["HTTP_LISTEN"]
			runtime := addresses[config.RuntimeListenAddrEnvName]
			if (control == "") != (tc.management == "") || runtime != listen {
				t.Fatalf("unexpected listeners: %v", addresses)
			}
			if control != "" {
				checkListenerStatus(t, control, http.MethodGet, "/api/version", http.StatusUnauthorized)
				if tc.split {
					checkListenerStatus(t, control, http.MethodPost, "/api/runtime/sandboxes/demo/llm/openai/v1/responses", http.StatusNotFound)
					checkListenerStatus(t, control, http.MethodGet, "http://upstream.example/", http.StatusUnauthorized)
				}
			}
			if tc.split {
				checkListenerStatus(t, runtime, http.MethodGet, "/api/version", http.StatusNotFound)
				for _, path := range []string{
					agentcomposev2connect.ProjectServiceGetProjectProcedure,
					agentcomposev2connect.SandboxServiceListSandboxesProcedure,
					agentcomposev2connect.RunServiceListRunsProcedure,
					agentcomposev2connect.SettingsServiceGetGlobalEnvProcedure,
					agentcomposev2connect.CapabilityServiceListCapabilitySetsProcedure,
					healthv1connect.HealthServiceStatusProcedure,
					"/api/webhooks/demo", "/api/runtime/unknown",
				} {
					checkListenerStatus(t, runtime, http.MethodPost, path, http.StatusNotFound)
				}
			} else {
				runtime = control
			}
			for _, suffix := range []string{"openai/v1/responses", "openai/v1/chat/completions", "anthropic/v1/messages"} {
				checkListenerStatus(t, runtime, http.MethodPost, "/api/runtime/sandboxes/demo/llm/"+suffix, http.StatusUnauthorized)
			}
			checkListenerStatus(t, runtime, http.MethodGet, "http://upstream.example/", http.StatusProxyAuthRequired)
		})
	}
}

func checkListenerStatus(t *testing.T, address, method, target string, want int) {
	t.Helper()
	transport := &http.Transport{DisableKeepAlives: true}
	if strings.HasPrefix(target, "/") {
		target = "http://" + address + target
	} else {
		transport.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: address})
	}
	client := http.Client{Transport: transport, Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(t.Context(), method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != want {
		t.Errorf("%s %s via %s: got %d, want %d", method, target, address, resp.StatusCode, want)
	}
}
