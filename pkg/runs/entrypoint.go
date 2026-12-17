package runs

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/chaitin/agent-compose/pkg/execution"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

const (
	SandboxTagEntrypointDigest   = "agent_entrypoint_digest"
	SandboxTagEntrypointRevision = "agent_entrypoint_revision"
)

// EntrypointSandboxTags binds agent-created sandboxes to their original
// command and revision, regardless of which component creates them.
func EntrypointSandboxTags(definition *domain.AgentDefinition) ([]domain.SandboxTag, error) {
	entrypoint, err := execution.AgentEntrypointFromDefinition(definition)
	if err != nil {
		return nil, err
	}
	if entrypoint == nil {
		return nil, nil
	}
	return []domain.SandboxTag{
		{Name: SandboxTagEntrypointDigest, Value: entrypoint.ConfigDigest()},
		{Name: SandboxTagEntrypointRevision, Value: strconv.FormatInt(definition.ProjectRevision, 10)},
	}, nil
}

// An argv list cannot prove where a script or its dependencies come from.
// A reused sandbox keeps both its old workspace and its original image.
func validateReusedSandboxEntrypoint(sandbox *domain.Sandbox, expected []domain.SandboxTag) error {
	for _, name := range []string{SandboxTagEntrypointDigest, SandboxTagEntrypointRevision} {
		if execution.SessionTagValue(sandbox.Summary.Tags, name) != execution.SessionTagValue(expected, name) {
			return domain.ClassifyError(domain.ErrFailedPrecondition, fmt.Sprintf("sandbox %s entrypoint configuration or revision changed; start a new conversation or sandbox", sandbox.Summary.ID), nil)
		}
	}
	return nil
}

// requireEntrypointSupported verifies that the sandbox's guest runtime
// explicitly reports entrypoint capability. It always fails closed on older
// guests or unreachable probes so an entrypoint-declared agent can never fall
// back to autonomous provider execution.
func (c *Controller) requireEntrypointSupported(ctx context.Context, sandbox *domain.Sandbox) error {
	if c == nil || c.store == nil || c.runtime == nil || sandbox == nil {
		return fmt.Errorf("%w: agent entrypoint requires an active sandbox runtime", domain.ErrUnsupported)
	}
	vmState, err := c.store.GetVMState(sandbox.Summary.ID)
	if err != nil {
		return fmt.Errorf("load sandbox %s vm state for entrypoint check: %w", sandbox.Summary.ID, err)
	}
	runtime, err := c.runtime(sandbox)
	if err != nil {
		return fmt.Errorf("resolve runtime for entrypoint check: %w", err)
	}
	caps, ok := c.guestCapabilities(ctx, runtime, sandbox, vmState)
	if !ok || !caps.Entrypoint {
		return fmt.Errorf("%w: guest runtime in sandbox %s does not support agent entrypoint; refusing to fall back to autonomous provider", domain.ErrUnsupported, sandbox.Summary.ID)
	}
	return nil
}

func buildEntrypointContext(
	run domain.ProjectRunRecord,
	agentConfig execution.AgentConfig,
	outputSchemaJSON string,
) (execution.AgentEntrypointContext, error) {
	var schema json.RawMessage
	if trimmed := strings.TrimSpace(outputSchemaJSON); trimmed != "" {
		if trimmed[0] != '{' || !json.Valid([]byte(trimmed)) {
			return execution.AgentEntrypointContext{}, fmt.Errorf("%w: output_schema_json must be a JSON object", ErrInvalidRequest)
		}
		schema = json.RawMessage(trimmed)
	}
	var labels map[string]string
	if len(run.Labels) > 0 {
		labels = maps.Clone(run.Labels)
	}
	return execution.AgentEntrypointContext{
		RunID:           run.RunID,
		ProjectID:       run.ProjectID,
		ProjectRevision: run.ProjectRevision,
		AgentName:       run.AgentName,
		Source:          run.Source,
		TriggerID:       run.TriggerID,
		Labels:          labels,
		EffectiveConfig: &execution.AgentEntrypointEffectiveConfig{
			Provider: agentConfig.Provider,
			Model:    agentConfig.Model,
		},
		OutputSchema: schema,
	}, nil
}
