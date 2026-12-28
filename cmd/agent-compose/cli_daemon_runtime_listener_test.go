package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/agentcompose/proxy"
	"github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/egress"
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
			listen, base := "", ""
			if tc.split {
				listen = freeTCPListenAddress(t)
				_, port, _ := net.SplitHostPort(listen)
				base = "http://engine.example:" + port
			}
			authToken := t.Name()
			invalidProxyAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("demo:"+t.Name()+"/invalid"))
			t.Setenv(config.RuntimeListenAddrEnvName, listen)
			t.Setenv("AGENT_COMPOSE_RUNTIME_BASE_URL", base)
			t.Setenv("K8S_RUNTIME_BASE_URL", "")
			t.Setenv("AGENT_COMPOSE_AUTH_TOKEN", authToken)
			app, cancel := newTestDaemonAppWithSocketAndTCP(t, shortUnixSocketPath(t), tc.management, nil)
			defer cancel()
			app.EgressProxy = runtimeTestProxy(t)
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
					checkConnectStatus(t, control, "upstream.example:443", invalidProxyAuth, http.StatusUnauthorized)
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
			checkConnectStatus(t, runtime, "upstream.example:443", invalidProxyAuth, http.StatusProxyAuthRequired)

			auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("demo:"+t.Name()))
			headers := http.Header{"Proxy-Authorization": {auth}}
			port := "7410"
			if control != "" {
				_, port, _ = net.SplitHostPort(control)
			}
			target := "engine.example:" + port
			if tc.split && control != "" {
				checkConnectStatus(t, runtime, target, auth, http.StatusForbidden)
				checkListenerStatus(t, runtime, http.MethodGet, "http://"+target+"/api/version", headers, http.StatusForbidden)
				checkListenerStatus(t, runtime, http.MethodGet, base+"/", headers, http.StatusNoContent)
			} else {
				// Neither a shared listener nor a Unix-only API reserves a TCP port.
				checkListenerStatus(t, runtime, http.MethodGet, "http://"+target+"/", headers, http.StatusNoContent)
			}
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
	checkRuntimeResponse(t, resp, method+" "+target+" via "+address, want)
}

func checkConnectStatus(t *testing.T, address, target, proxyAuth string, want int) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	raw := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", target, target, proxyAuth)
	if _, err := conn.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	checkRuntimeResponse(t, resp, "CONNECT "+target+" via "+address, want)
}

func checkRuntimeResponse(t *testing.T, resp *http.Response, request string, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Errorf("%s: got %d, want %d", request, resp.StatusCode, want)
	}
	if want == http.StatusForbidden && resp.Header.Get("X-Agent-Compose-Egress-Rule") != proxy.EgressRuleBlockedPort {
		t.Errorf("%s: expected the engine to block the management port", request)
	}
}

// Allow all destinations so only the engine's own port guard can deny a request.
type runtimeProxyAccess string

func (a runtimeProxyAccess) AuthorizeEgressProxy(_ context.Context, sandbox, credential string) (string, error) {
	if sandbox != "demo" || credential != string(a) {
		return "", errors.New("unknown sandbox credential")
	}
	return sandbox, nil
}

func (runtimeProxyAccess) EgressProxyPolicy(context.Context, string) (egress.Policy, error) {
	return egress.NewPolicy(egress.Allow), nil
}

func runtimeTestProxy(t *testing.T) *proxy.EgressProxy {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	access := runtimeProxyAccess(t.Name())
	forward, err := proxy.NewEgressProxy(proxy.EgressProxyOptions{
		Authorizer: access,
		Policies:   access,
		LookupIP: func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("192.0.2.17")}, nil
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return forward
}
