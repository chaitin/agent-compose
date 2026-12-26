package main

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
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
			authToken := t.Name()
			t.Setenv(config.RuntimeListenAddrEnvName, listen)
			t.Setenv("AGENT_COMPOSE_RUNTIME_BASE_URL", "")
			t.Setenv("AGENT_COMPOSE_AUTH_TOKEN", authToken)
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
				checkListenerStatus(t, control, http.MethodGet, "/api/version", nil, http.StatusUnauthorized)
				if tc.split {
					checkListenerStatus(t, control, http.MethodPost, "/api/runtime/sandboxes/demo/llm/openai/v1/responses", nil, http.StatusUnauthorized)
					checkListenerStatus(t, control, http.MethodPost, "/api/runtime/sandboxes/demo/llm/openai/v1/responses", http.Header{
						"Authorization": {"Bearer " + authToken},
					}, http.StatusNotFound)
					checkListenerStatus(t, control, http.MethodGet, "http://upstream.example/", nil, http.StatusUnauthorized)
					checkConnectStatus(t, control, "Basic ZGVtbzppbnZhbGlk", http.StatusUnauthorized)
				}
			}
			if tc.split {
				assertRuntimeRouterAllowlist(t, app)
				checkListenerStatus(t, runtime, http.MethodGet, "/api/version", nil, http.StatusNotFound)
				for _, path := range []string{
					agentcomposev2connect.ProjectServiceGetProjectProcedure,
					agentcomposev2connect.SandboxServiceListSandboxesProcedure,
					agentcomposev2connect.RunServiceListRunsProcedure,
					agentcomposev2connect.SettingsServiceGetGlobalEnvProcedure,
					agentcomposev2connect.CapabilityServiceListCapabilitySetsProcedure,
					healthv1connect.HealthServiceStatusProcedure,
					"/api/webhooks/demo", "/api/runtime/unknown",
				} {
					checkListenerStatus(t, runtime, http.MethodPost, path, nil, http.StatusNotFound)
				}
				// Invalid ingress-trusted headers must be ignored on the workload router.
				checkListenerStatus(t, runtime, http.MethodPost, "/api/runtime/sandboxes/demo/llm/openai/v1/responses", http.Header{
					"X-Mpi-Bad": {""},
				}, http.StatusUnauthorized)
			} else {
				runtime = control
			}
			for _, suffix := range []string{"openai/v1/responses", "openai/v1/chat/completions", "anthropic/v1/messages"} {
				checkListenerStatus(t, runtime, http.MethodPost, "/api/runtime/sandboxes/demo/llm/"+suffix, nil, http.StatusUnauthorized)
			}
			checkListenerStatus(t, runtime, http.MethodGet, "http://upstream.example/", nil, http.StatusProxyAuthRequired)
			checkConnectStatus(t, runtime, "Basic ZGVtbzppbnZhbGlk", http.StatusProxyAuthRequired)
		})
	}
}

func assertRuntimeRouterAllowlist(t *testing.T, app *DaemonApp) {
	t.Helper()
	if app.runtimeEcho == nil {
		t.Fatal("runtimeEcho is nil in split mode")
	}
	got := make([]string, 0, len(app.runtimeEcho.Routes()))
	for _, route := range app.runtimeEcho.Routes() {
		got = append(got, route.Method+" "+route.Path)
	}
	slices.Sort(got)
	want := []string{
		"POST /api/runtime/sandboxes/:sandbox_id/llm/anthropic/v1/messages",
		"POST /api/runtime/sandboxes/:sandbox_id/llm/openai/v1/chat/completions",
		"POST /api/runtime/sandboxes/:sandbox_id/llm/openai/v1/responses",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("runtimeEcho routes = %v, want %v", got, want)
	}
}

func checkListenerStatus(t *testing.T, address, method, target string, headers http.Header, want int) {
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
	for name, values := range headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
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

func checkConnectStatus(t *testing.T, address, proxyAuth string, want int) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	raw := fmt.Sprintf("CONNECT upstream.example:443 HTTP/1.1\r\nHost: upstream.example:443\r\nProxy-Authorization: %s\r\n\r\n", proxyAuth)
	if _, err := conn.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != want {
		t.Errorf("CONNECT upstream.example:443 via %s: got %d, want %d", address, resp.StatusCode, want)
	}
}
