package llms

import (
	"encoding/json"
	"fmt"
	"strings"

	protocolbridge "github.com/chaitin/ai-api-protocol-bridge"
)

func RewriteRuntimeRequestForUpstream(body []byte, target ResolvedTarget, upstreamProtocol protocolbridge.Protocol) ([]byte, error) {
	model := strings.TrimSpace(target.Model.Name)
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	changed := normalizeRuntimeRawRequestForUpstream(payload, upstreamProtocol, UseGenericResponsesTextParts(target, upstreamProtocol))
	var current string
	if model != "" {
		if err := json.Unmarshal(payload["model"], &current); err != nil || current != model {
			modelJSON, err := json.Marshal(model)
			if err != nil {
				return nil, err
			}
			payload["model"] = modelJSON
			changed = true
		}
	}
	if !changed {
		return body, nil
	}
	return json.Marshal(payload)
}

func normalizeRuntimeRawRequestForUpstream(payload map[string]json.RawMessage, upstreamProtocol protocolbridge.Protocol, genericResponsesTextParts bool) bool {
	switch upstreamProtocol {
	case protocolbridge.ProtocolOpenAIResponses:
		return normalizeRuntimeRawResponsesInput(payload, genericResponsesTextParts)
	case protocolbridge.ProtocolOpenAIChat:
		return normalizeRuntimeRawRoleItems(payload, "messages")
	default:
		return false
	}
}

func normalizeRuntimeRawResponsesInput(payload map[string]json.RawMessage, genericTextParts bool) bool {
	raw := payload["input"]
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return false
	}
	var changed bool
	for _, item := range items {
		if normalizeRuntimeRawResponsesContent(item, genericTextParts) {
			changed = true
		}
	}
	if !changed {
		return false
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		return false
	}
	payload["input"] = encoded
	return true
}

func normalizeRuntimeRawResponsesContent(item map[string]json.RawMessage, genericTextParts bool) bool {
	raw := item["content"]
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return false
	}
	textType := "input_text"
	if genericTextParts {
		textType = "text"
	} else {
		var role string
		if err := json.Unmarshal(item["role"], &role); err == nil && role == string(protocolbridge.RoleAssistant) {
			textType = "output_text"
		}
	}
	textTypeJSON, err := json.Marshal(textType)
	if err != nil {
		return false
	}
	var changed bool
	for _, part := range parts {
		if len(part["text"]) == 0 || string(part["text"]) == "null" {
			continue
		}
		if len(part["type"]) == 0 || string(part["type"]) == "null" {
			part["type"] = textTypeJSON
			changed = true
			continue
		}
		var partType string
		if err := json.Unmarshal(part["type"], &partType); err == nil &&
			(partType == "input_text" || partType == "output_text") && partType != textType {
			part["type"] = textTypeJSON
			changed = true
		}
	}
	if !changed {
		return false
	}
	encoded, err := json.Marshal(parts)
	if err != nil {
		return false
	}
	item["content"] = encoded
	return true
}

func normalizeRuntimeRawRoleItems(payload map[string]json.RawMessage, field string) bool {
	raw := payload[field]
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return false
	}
	var changed bool
	systemRole, err := json.Marshal(string(protocolbridge.RoleSystem))
	if err != nil {
		return false
	}
	for _, item := range items {
		var role string
		if err := json.Unmarshal(item["role"], &role); err == nil && role == string(protocolbridge.RoleDeveloper) {
			item["role"] = systemRole
			changed = true
		}
	}
	if !changed {
		return false
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		return false
	}
	payload[field] = encoded
	return true
}

// crossFamilyBridge returns the bridge that converts inbound into upstream.
//
// The library now selects a cross-family bridge by the exact protocol pair, so
// an Anthropic inbound reaches the OpenAI target it actually asks for: messages
// -> responses and messages -> chat are distinct bridges rather than one family
// lookup that can only return the first.
//
// The UpstreamProtocol check below stays as a correctness guard, not a
// redundant restatement of the request. The pair lookup is the library's
// implementation detail; if a future release returned a bridge for another
// protocol, this turns that into a local, explicit error instead of silently
// posting the wrong protocol upstream.
func crossFamilyBridge(inbound, upstream protocolbridge.Protocol) (protocolbridge.CrossFamilyBridge, error) {
	bridge, ok := protocolbridge.NewCrossFamilyBridgeForProtocol(inbound, upstream)
	if !ok {
		return nil, fmt.Errorf("unsupported llm protocol bridge from %q to %q", inbound, upstream)
	}
	if bridge.UpstreamProtocol() != upstream {
		return nil, fmt.Errorf("unsupported llm protocol bridge from %q to %q: the bridge converts to %q", inbound, upstream, bridge.UpstreamProtocol())
	}
	return bridge, nil
}

// EncodeRuntimeUpstreamRequest converts a decoded inbound request into the
// upstream wire format.
//
// Only an exact protocol match re-encodes through the upstream adapter. Every
// other pair goes through the bridge registered for that pair, including pairs
// inside one family: chat completions and Responses are different wire formats
// with different streaming contracts, and a bridge for the pair is the only
// thing that knows what that conversion costs. Assembling adapters by hand for
// those pairs skipped the bridge's stream handling, which is where the
// conversion is actually decided.
func EncodeRuntimeUpstreamRequest(inboundProtocol, upstreamProtocol protocolbridge.Protocol, target ResolvedTarget, req *protocolbridge.LLMRequest) ([]byte, error) {
	options := protocolbridge.EncodeRequestOptions{Model: target.Model.Name}
	normalized := normalizeRuntimeRequestForUpstream(req, upstreamProtocol)
	if inboundProtocol == protocolbridge.ProtocolOpenAIResponses && upstreamProtocol == protocolbridge.ProtocolOpenAIChat {
		normalized = mergeRuntimeLeadingSystemMessages(normalized)
	}
	if inboundProtocol == upstreamProtocol {
		adapter, err := ProtocolAdapter(upstreamProtocol)
		if err != nil {
			return nil, err
		}
		return adapter.EncodeRequest(normalized, options)
	}
	bridge, err := crossFamilyBridge(inboundProtocol, upstreamProtocol)
	if err != nil {
		return nil, err
	}
	return bridge.EncodeUpstreamRequest(normalized, options)
}

func normalizeRuntimeRequestForUpstream(req *protocolbridge.LLMRequest, upstreamProtocol protocolbridge.Protocol) *protocolbridge.LLMRequest {
	if req == nil || upstreamProtocol != protocolbridge.ProtocolOpenAIChat {
		return req
	}
	var changed bool
	prompt := make([]protocolbridge.Message, len(req.Prompt))
	copy(prompt, req.Prompt)
	for i := range prompt {
		if prompt[i].Role == protocolbridge.RoleDeveloper {
			prompt[i].Role = protocolbridge.RoleSystem
			changed = true
		}
	}
	if !changed {
		return req
	}
	normalized := *req
	normalized.Prompt = prompt
	return &normalized
}

func EncodeRuntimeClientResponse(inboundProtocol, upstreamProtocol protocolbridge.Protocol, target ResolvedTarget, upstreamBody []byte) ([]byte, error) {
	inboundAdapter, err := ProtocolAdapter(inboundProtocol)
	if err != nil {
		return nil, err
	}
	var llmResp *protocolbridge.LLMResponse
	if inboundProtocol == upstreamProtocol {
		upstreamAdapter, err := ProtocolAdapter(upstreamProtocol)
		if err != nil {
			return nil, err
		}
		llmResp, err = upstreamAdapter.DecodeResponse(upstreamBody)
		if err != nil {
			return nil, err
		}
	} else {
		bridge, err := crossFamilyBridge(inboundProtocol, upstreamProtocol)
		if err != nil {
			return nil, err
		}
		llmResp, err = bridge.DecodeUpstreamResponse(upstreamBody)
		if err != nil {
			return nil, err
		}
	}
	return inboundAdapter.EncodeResponse(llmResp, protocolbridge.EncodeResponseOptions{Model: target.Model.Name})
}

// RuntimeStreamBridge returns the decoder for the upstream stream and the
// encoder for the stream the client reads.
//
// As in the request path, only an exact protocol match uses one adapter on both
// ends. A differing pair uses its registered bridge, because that is where the
// stream rules live: an OpenAI Responses client reading a chat-completions
// stream needs response.completed held until the chat usage chunk arrives, and
// only the bridge for that pair knows to hold it.
func RuntimeStreamBridge(inboundProtocol, upstreamProtocol protocolbridge.Protocol, model string) (protocolbridge.StreamDecoder, protocolbridge.StreamEncoder, error) {
	if inboundProtocol == upstreamProtocol {
		adapter, err := ProtocolAdapter(inboundProtocol)
		if err != nil {
			return nil, nil, err
		}
		decoder, err := adapter.NewStreamDecoder(protocolbridge.StreamDecodeOptions{})
		if err != nil {
			return nil, nil, err
		}
		encoder, err := adapter.NewStreamEncoder(protocolbridge.StreamEncodeOptions{Model: model})
		if err != nil {
			return nil, nil, err
		}
		return decoder, encoder, nil
	}
	bridge, err := crossFamilyBridge(inboundProtocol, upstreamProtocol)
	if err != nil {
		return nil, nil, fmt.Errorf("llm stream bridge: %w", err)
	}
	decoder, err := bridge.NewStreamDecoder(protocolbridge.StreamDecodeOptions{})
	if err != nil {
		return nil, nil, err
	}
	encoder, err := bridge.NewStreamEncoder(protocolbridge.StreamEncodeOptions{Model: model})
	if err != nil {
		return nil, nil, err
	}
	return decoder, encoder, nil
}
