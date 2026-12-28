package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/chaitin/agent-compose/pkg/egress"
	"github.com/chaitin/agent-compose/pkg/llms"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// A client that ignores a port-qualified NO_PROXY entry uses the workload
// listener as both the forward proxy and the destination of its LLM request.
func TestIntegrationEgressProxyStreamsRuntimeLLMFacade(t *testing.T) {
	finish := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-finish:
			_, _ = io.WriteString(w, "data: second\n\n")
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()

	router := echo.New()
	RegisterRuntimeLLMFacadeRoutes(router, RuntimeLLMOptions{
		Tokens: fakeRuntimeLLMTokens{token: llms.FacadeToken{
			SandboxID: testSandboxID, Model: "gpt", ProviderID: "provider-1",
			WireAPI: llms.APIProtocolResponses, ExpiresAt: time.Now().Add(time.Hour),
		}},
		Sandboxes: fakeRuntimeLLMSessions{session: &domain.Sandbox{
			Summary: domain.SandboxSummary{ID: testSandboxID, VMStatus: domain.VMStatusRunning},
		}},
		Connections: fakeRuntimeLLMTargetResolver(upstream.URL + "/v1"),
		Client:      upstream.Client(),
	})
	const base = "http://engine.example:7412"
	endpoints, err := egress.EngineEndpoints(egress.EngineEndpointConfig{RuntimeBaseURL: base})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := egress.EffectiveNetworkPolicy(&egress.NetworkDeclaration{Default: egress.Deny}, endpoints)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	forward, _ := newTestEgressProxy(t, &proxyTestPolicies{policies: []egress.Policy{policy}}, func(options *EgressProxyOptions) {
		options.Dial = dialUpstreamFunc(server.Listener.Addr())
	})
	server.Config.Handler = EgressDispatchHandler(router, forward.WithManagementPort(7410))
	server.Start()
	defer server.Close()
	release := sync.OnceFunc(func() { close(finish) })
	defer release()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	target := fmt.Sprintf("%s/api/runtime/sandboxes/%s/llm/openai/v1/responses", base, testSandboxID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(`{"model":"gpt","input":"hi","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+t.Name())
	req.Header.Set("Content-Type", "application/json")
	resp, err := proxyHTTPClient(t, server).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("facade via proxy: %s", resp.Status)
	}
	reader := bufio.NewReader(resp.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "data: first\n" {
		t.Fatalf("first event before upstream completion = %q, %v", line, err)
	}
	release()
	if rest, err := io.ReadAll(reader); err != nil || string(rest) != "\ndata: second\n\n" {
		t.Fatalf("remaining stream = %q, %v", rest, err)
	}
}
