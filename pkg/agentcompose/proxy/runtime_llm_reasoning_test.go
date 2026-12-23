package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/chaitin/agent-compose/pkg/llms"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestRuntimeLLMFacadeClaudeExplicitOff(t *testing.T) {
	for _, tc := range []struct {
		name         string
		preference   string
		resolve      RuntimeLLMConnectionResolver
		wantThinking string
		wantEffort   string
	}{
		{"no override", "", fakeRuntimeLLMAnthropicTargetResolver("http://upstream.test/v1"), "adaptive", "high"},
		{"native messages", "off", fakeRuntimeLLMAnthropicTargetResolver("http://upstream.test/v1"), "disabled", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := echo.New()
			var forwardedHeader string
			client := &fakeRuntimeLLMHTTPClient{status: http.StatusOK, body: `{"id":"msg_1","type":"message","role":"assistant","model":"claude","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn"}`}
			RegisterRuntimeLLMFacadeRoutes(e, RuntimeLLMOptions{
				Tokens:      fakeRuntimeLLMTokens{token: llms.FacadeToken{SandboxID: "sandbox-1", Model: "claude", ProviderID: "provider-1", WireAPI: llms.APIProtocolMessages, ExpiresAt: time.Now().Add(time.Hour)}},
				Sandboxes:   fakeRuntimeLLMSessions{session: &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sandbox-1", VMStatus: domain.VMStatusRunning}}},
				Connections: tc.resolve,
				Client: reasoningHTTPDoer(func(req *http.Request) (*http.Response, error) {
					forwardedHeader = req.Header.Get(llms.RuntimeReasoningHeader)
					return client.Do(req)
				}),
			})
			req := httptest.NewRequest(http.MethodPost, "/api/runtime/sandboxes/sandbox-1/llm/anthropic/v1/messages", strings.NewReader(`{"model":"claude","max_tokens":256,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"adaptive"},"output_config":{"effort":"high","format":{"type":"json_schema","schema":{"type":"object"}}}}`))
			req.Header.Set("Authorization", "Bearer raw-token")
			if tc.preference != "" {
				req.Header.Set(llms.RuntimeReasoningHeader, tc.preference)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || client.calls != 1 || forwardedHeader != "" {
				t.Fatalf("status=%d calls=%d forwardedHeader=%q", rec.Code, client.calls, forwardedHeader)
			}
			var payload struct {
				Thinking struct{ Type string }
				Output   struct {
					Effort string
					Format json.RawMessage
				} `json:"output_config"`
			}
			if err := json.Unmarshal([]byte(client.requestBody), &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Thinking.Type != tc.wantThinking || payload.Output.Effort != tc.wantEffort || len(payload.Output.Format) == 0 {
				t.Fatalf("unexpected upstream body %s", client.requestBody)
			}
		})
	}
}

type reasoningHTTPDoer func(*http.Request) (*http.Response, error)

func (f reasoningHTTPDoer) Do(req *http.Request) (*http.Response, error) { return f(req) }
