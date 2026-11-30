package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/chaitin/agent-compose/pkg/llms"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestIntegrationRuntimeResponsesMergesLeadingInstructionsThroughToolContinuation(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			upstream := newInstructionChatUpstream(t)
			e := echo.New()
			RegisterRuntimeLLMFacadeRoutes(e, RuntimeLLMOptions{
				Tokens: fakeRuntimeLLMTokens{token: llms.FacadeToken{
					SandboxID: "sandbox-1", Model: "probe-model", ProviderID: "provider-1",
					WireAPI: llms.APIProtocolResponses, ExpiresAt: time.Now().Add(time.Hour),
				}},
				Sandboxes: fakeRuntimeLLMSessions{session: &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sandbox-1", VMStatus: domain.VMStatusRunning}}},
				Connections: func(context.Context, string, string) (llms.ResolvedTarget, error) {
					return llms.ResolvedTarget{
						Provider: llms.Provider{ID: "provider-1", ProviderType: llms.ProviderFamilyOpenAI, BaseURL: upstream.URL + "/v1"},
						Model:    llms.Model{Name: "probe-model"}, WireAPI: llms.APIProtocolChatCompletions,
					}, nil
				},
				Client: upstream.Client(),
			})
			for _, continuation := range []bool{false, true} {
				input := `[{"role":"developer","content":[{"type":"input_text","text":"Reply using the tool."}]},{"role":"user","content":"Find the answer."}`
				if continuation {
					input += `,{"type":"function_call","call_id":"call_1","name":"search_demo","arguments":"{\"query\":\"demo\"}"},{"type":"function_call_output","call_id":"call_1","output":"tool-output"}`
				}
				body := fmt.Sprintf(`{"model":"probe-model","instructions":"Synthetic instructions.","stream":%t,"max_output_tokens":32,"input":%s]}`, stream, input)
				req := httptest.NewRequest(http.MethodPost, "/api/runtime/sandboxes/sandbox-1/llm/openai/v1/responses", strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer facade-token")
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("continuation=%t: status=%d body=%s", continuation, rec.Code, rec.Body.String())
				}
				want := []string{"call_1", "search_demo"}
				if continuation {
					want = []string{"tool-output"}
				}
				if stream {
					want = append(want, "response.completed")
				}
				for _, text := range want {
					if !strings.Contains(rec.Body.String(), text) {
						t.Fatalf("continuation=%t: response is missing %q: %s", continuation, text, rec.Body.String())
					}
				}
			}
		})
	}
}

// This upstream enforces the observed template restriction and checks the full
// conversation, so a role rewrite that drops or reorders a tool result fails.
func newInstructionChatUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model     string           `json:"model"`
			Messages  []map[string]any `json:"messages"`
			Stream    bool             `json:"stream"`
			MaxTokens int              `json:"max_completion_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		want := `[{"role":"system","content":[{"type":"text","text":"Synthetic instructions."},{"type":"text","text":"\n\n"},{"type":"text","text":"Reply using the tool."}]},{"role":"user","content":"Find the answer."}`
		continuation := len(request.Messages) == 4
		if continuation {
			want += `,{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"search_demo","arguments":"{\"query\":\"demo\"}"}}]},{"role":"tool","content":"tool-output","tool_call_id":"call_1"}`
		}
		var expected []map[string]any
		if err := json.Unmarshal([]byte(want+"]"), &expected); err != nil {
			t.Errorf("decode fixture: %v", err)
			http.Error(w, "invalid test fixture", http.StatusInternalServerError)
			return
		}
		if r.URL.Path != "/v1/chat/completions" || request.Model != "probe-model" || request.MaxTokens != 32 || !reflect.DeepEqual(request.Messages, expected) {
			http.Error(w, fmt.Sprintf("unexpected Chat request: %+v", request), http.StatusBadRequest)
			return
		}
		body := instructionChatReply(request.Stream, continuation)
		contentType := "application/json"
		if request.Stream {
			contentType = "text/event-stream"
		}
		w.Header().Set("Content-Type", contentType)
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write Chat response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func instructionChatReply(stream, continuation bool) string {
	message := `{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"search_demo","arguments":"{\"query\":\"demo\"}"}}]}`
	delta := `{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"search_demo","arguments":"{\"query\":\"demo\"}"}}]}`
	finish := "tool_calls"
	if continuation {
		message = `{"role":"assistant","content":"tool-output"}`
		delta = message
		finish = "stop"
	}
	if !stream {
		return fmt.Sprintf(`{"id":"chatcmpl-probe","object":"chat.completion","created":1,"model":"probe-model","choices":[{"index":0,"message":%s,"finish_reason":%q}],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13}}`, message, finish)
	}
	return fmt.Sprintf(`data: {"id":"chatcmpl-probe","object":"chat.completion.chunk","model":"probe-model","choices":[{"index":0,"delta":%s,"finish_reason":null}]}

data: {"id":"chatcmpl-probe","choices":[{"index":0,"delta":{},"finish_reason":%q}]}

data: {"id":"chatcmpl-probe","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13}}

data: [DONE]

`, delta, finish)
}
