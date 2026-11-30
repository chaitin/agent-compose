package llms

import protocolbridge "github.com/chaitin/ai-api-protocol-bridge"

// mergeRuntimeLeadingSystemMessages adapts Responses instructions and leading
// developer messages (already normalized to system) to Chat templates that only
// accept a system message at index zero. Stop at the first conversation message:
// moving later instructions into the prefix would change their historical scope.
func mergeRuntimeLeadingSystemMessages(req *protocolbridge.LLMRequest) *protocolbridge.LLMRequest {
	if req == nil {
		return nil
	}
	leading := 0
	for leading < len(req.Prompt) && req.Prompt[leading].Role == protocolbridge.RoleSystem {
		leading++
	}
	if leading < 2 {
		return req
	}

	var parts []protocolbridge.Part
	for i, message := range req.Prompt[:leading] {
		if i > 0 {
			parts = append(parts, protocolbridge.Part{Type: protocolbridge.PartText, Text: &protocolbridge.TextPart{Text: "\n\n"}})
		}
		parts = append(parts, message.Parts...)
	}
	prompt := make([]protocolbridge.Message, 1, 1+len(req.Prompt)-leading)
	prompt[0] = req.Prompt[0]
	prompt[0].Parts = parts
	prompt = append(prompt, req.Prompt[leading:]...)

	normalized := *req
	normalized.Prompt = prompt
	return &normalized
}
