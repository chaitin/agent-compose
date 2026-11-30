package llms

import (
	"encoding/json"
	"reflect"
	"testing"

	protocolbridge "github.com/chaitin/ai-api-protocol-bridge"
)

func TestEncodeRuntimeResponsesToChatMergesLeadingInstructions(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "instructions and developer",
			body: `{"model":"probe-model","instructions":"You are a code analysis assistant.","input":[{"role":"developer","content":[{"type":"input_text","text":"Use only the synthetic input. Reply OK."}]},{"role":"user","content":[{"type":"input_text","text":"Compatibility probe."}]}],"max_output_tokens":32}`,
			want: `[{"role":"system","content":[{"type":"text","text":"You are a code analysis assistant."},{"type":"text","text":"\n\n"},{"type":"text","text":"Use only the synthetic input. Reply OK."}]},{"role":"user","content":"Compatibility probe."}]`,
		},
		{
			name: "multiple content blocks keep their order",
			body: `{"model":"probe-model","instructions":"A","input":[{"role":"developer","content":[{"type":"input_text","text":"B"},{"type":"input_text","text":"C"}]},{"role":"system","content":"D"},{"role":"user","content":"question"}]}`,
			want: `[{"role":"system","content":[{"type":"text","text":"A"},{"type":"text","text":"\n\n"},{"type":"text","text":"B"},{"type":"text","text":"C"},{"type":"text","text":"\n\n"},{"type":"text","text":"D"}]},{"role":"user","content":"question"}]`,
		},
		{
			name: "leading developers without instructions",
			body: `{"model":"probe-model","input":[{"role":"developer","content":"A"},{"role":"developer","content":"B"}]}`,
			want: `[{"role":"system","content":[{"type":"text","text":"A"},{"type":"text","text":"\n\n"},{"type":"text","text":"B"}]}]`,
		},
		{
			name: "mid-conversation instructions stay in place",
			body: `{"model":"probe-model","instructions":"A","input":[{"role":"developer","content":"B"},{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"developer","content":"later instruction"},{"role":"system","content":"another later instruction"},{"role":"user","content":"second"}]}`,
			want: `[{"role":"system","content":[{"type":"text","text":"A"},{"type":"text","text":"\n\n"},{"type":"text","text":"B"}]},{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"system","content":"later instruction"},{"role":"system","content":"another later instruction"},{"role":"user","content":"second"}]`,
		},
		{
			name: "leading systems without developer role",
			body: `{"model":"probe-model","instructions":"A","input":[{"role":"system","content":"B"},{"role":"user","content":"question"}]}`,
			want: `[{"role":"system","content":[{"type":"text","text":"A"},{"type":"text","text":"\n\n"},{"type":"text","text":"B"}]},{"role":"user","content":"question"}]`,
		},
		{
			name: "single leading instruction stays intact",
			body: `{"model":"probe-model","instructions":"A","input":"question"}`,
			want: `[{"role":"system","content":"A"},{"role":"user","content":"question"}]`,
		},
		{
			name: "no instructions",
			body: `{"model":"probe-model","input":"question"}`,
			want: `[{"role":"user","content":"question"}]`,
		},
		{
			name: "no leading instructions does not hoist later ones",
			body: `{"model":"probe-model","input":[{"role":"user","content":"question"},{"role":"developer","content":"A"},{"role":"developer","content":"B"}]}`,
			want: `[{"role":"user","content":"question"},{"role":"system","content":"A"},{"role":"system","content":"B"}]`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := protocolbridge.NewOpenAIResponsesAdapter().DecodeRequest([]byte(tc.body))
			if err != nil {
				t.Fatalf("decode Responses request: %v", err)
			}
			before, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := EncodeRuntimeUpstreamRequest(protocolbridge.ProtocolOpenAIResponses, protocolbridge.ProtocolOpenAIChat, ResolvedTarget{Model: Model{Name: "probe-model"}}, req)
			if err != nil {
				t.Fatalf("encode Chat request: %v", err)
			}
			var payload struct {
				Messages json.RawMessage `json:"messages"`
			}
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatal(err)
			}
			assertInstructionJSONEqual(t, payload.Messages, []byte(tc.want))
			after, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			assertInstructionJSONEqual(t, after, before)
		})
	}
}

// TestE2EResponsesToChatInstructionMerge runs the Responses-to-Chat leading
// instruction merge in the E2E coverage shape. The merge is what the runtime
// facade performs before forwarding a guest request, so the behavior belongs to
// every shape rather than only to unit coverage.
func TestE2EResponsesToChatInstructionMerge(t *testing.T) {
	TestEncodeRuntimeResponsesToChatMergesLeadingInstructions(t)
}

func TestEncodeRuntimeLeadingInstructionMergeIsLimitedToResponsesToChat(t *testing.T) {
	req, err := protocolbridge.NewOpenAIResponsesAdapter().DecodeRequest([]byte(`{"model":"probe-model","instructions":"A","input":[{"role":"developer","content":"B"},{"role":"user","content":"question"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	target := ResolvedTarget{Model: Model{Name: "probe-model"}}
	for _, inbound := range []protocolbridge.Protocol{protocolbridge.ProtocolOpenAIChat, protocolbridge.ProtocolAnthropicMessages} {
		t.Run(string(inbound), func(t *testing.T) {
			raw, err := EncodeRuntimeUpstreamRequest(inbound, protocolbridge.ProtocolOpenAIChat, target, req)
			if err != nil {
				t.Fatal(err)
			}
			var payload struct {
				Messages json.RawMessage `json:"messages"`
			}
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatal(err)
			}
			assertInstructionJSONEqual(t, payload.Messages, []byte(`[{"role":"system","content":"A"},{"role":"system","content":"B"},{"role":"user","content":"question"}]`))
		})
	}
}

func TestRewriteRuntimeRequestKeepsInstructionMessagesSeparate(t *testing.T) {
	tests := []struct {
		protocol protocolbridge.Protocol
		body     string
		want     string
	}{
		{
			protocol: protocolbridge.ProtocolOpenAIResponses,
			body:     `{"model":"probe-model","instructions":"A","input":[{"role":"developer","content":[{"type":"input_text","text":"B"}]},{"role":"user","content":"question"}]}`,
			want:     `{"model":"probe-model","instructions":"A","input":[{"role":"developer","content":[{"type":"input_text","text":"B"}]},{"role":"user","content":"question"}]}`,
		},
		{
			protocol: protocolbridge.ProtocolOpenAIChat,
			body:     `{"model":"probe-model","messages":[{"role":"system","content":"A"},{"role":"developer","content":"B"},{"role":"user","content":"question"}]}`,
			want:     `{"model":"probe-model","messages":[{"role":"system","content":"A"},{"role":"system","content":"B"},{"role":"user","content":"question"}]}`,
		},
	}
	for _, tc := range tests {
		t.Run(string(tc.protocol), func(t *testing.T) {
			got, err := RewriteRuntimeRequestForUpstream([]byte(tc.body), ResolvedTarget{Model: Model{Name: "probe-model"}}, tc.protocol)
			if err != nil {
				t.Fatal(err)
			}
			assertInstructionJSONEqual(t, got, []byte(tc.want))
		})
	}
}

func TestEncodeRuntimeResponsesToOtherUpstreamsKeepsExistingInstructionEncoding(t *testing.T) {
	for _, upstream := range []protocolbridge.Protocol{protocolbridge.ProtocolOpenAIResponses, protocolbridge.ProtocolAnthropicMessages} {
		t.Run(string(upstream), func(t *testing.T) {
			req, err := protocolbridge.NewOpenAIResponsesAdapter().DecodeRequest([]byte(`{"model":"probe-model","instructions":"A","input":[{"role":"developer","content":"B"},{"role":"user","content":"question"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			options := protocolbridge.EncodeRequestOptions{Model: "probe-model"}
			var want []byte
			if upstream == protocolbridge.ProtocolOpenAIResponses {
				want, err = protocolbridge.NewOpenAIResponsesAdapter().EncodeRequest(req, options)
			} else {
				bridge, bridgeErr := crossFamilyBridge(protocolbridge.ProtocolOpenAIResponses, upstream)
				if bridgeErr != nil {
					t.Fatal(bridgeErr)
				}
				want, err = bridge.EncodeUpstreamRequest(req, options)
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := EncodeRuntimeUpstreamRequest(protocolbridge.ProtocolOpenAIResponses, upstream, ResolvedTarget{Model: Model{Name: "probe-model"}}, req)
			if err != nil {
				t.Fatal(err)
			}
			assertInstructionJSONEqual(t, got, want)
		})
	}
}

func assertInstructionJSONEqual(t *testing.T, got, want []byte) {
	t.Helper()
	var gotValue, wantValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		t.Fatalf("decode actual JSON: %v", err)
	}
	if err := json.Unmarshal(want, &wantValue); err != nil {
		t.Fatalf("decode expected JSON: %v", err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("JSON = %s, want %s", got, want)
	}
}
