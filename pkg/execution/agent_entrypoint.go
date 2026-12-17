package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	posixpath "path"
	"path/filepath"
	"strings"

	"github.com/chaitin/agent-compose/pkg/compose"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// AgentEntrypointSpec is the decoded deterministic entrypoint declared on an
// agent definition's ConfigJSON.
type AgentEntrypointSpec compose.EntrypointSpec

// ConfigDigest returns a stable SHA-256 hex digest of the entrypoint command
// and working directory so sandbox reuse can detect definition changes.
func (s *AgentEntrypointSpec) ConfigDigest() string {
	if s == nil {
		return ""
	}
	data, err := json.Marshal(s)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// AgentEntrypointFromDefinition decodes the entrypoint block stored in an
// agent definition's ConfigJSON. A nil return with nil error means no
// entrypoint was declared (default autonomous provider execution).
func AgentEntrypointFromDefinition(definition *domain.AgentDefinition) (*AgentEntrypointSpec, error) {
	if definition == nil {
		return nil, nil
	}
	raw := strings.TrimSpace(definition.ConfigJSON)
	if raw == "" || raw == "{}" {
		return nil, nil
	}
	var config struct {
		Entrypoint *AgentEntrypointSpec `json:"entrypoint"`
	}
	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		return nil, fmt.Errorf("decode agent %s config json: %w", definition.Name, err)
	}
	if config.Entrypoint == nil {
		return nil, nil
	}
	if len(config.Entrypoint.Command) == 0 || strings.TrimSpace(config.Entrypoint.Command[0]) == "" {
		return nil, fmt.Errorf("agent %s has invalid empty entrypoint command", definition.Name)
	}
	return config.Entrypoint, nil
}

// AgentEntrypointEffectiveConfig carries the resolved agent defaults the guest
// SDK inherits inside an entrypoint turn.
type AgentEntrypointEffectiveConfig struct {
	Provider string   `json:"provider,omitempty"`
	Model    string   `json:"model,omitempty"`
	Skills   []string `json:"skills,omitempty"`
}

// AgentEntrypointContext carries run-level metadata passed into the guest
// entrypoint turn input.
type AgentEntrypointContext struct {
	RunID           string                          `json:"runId,omitempty"`
	ProjectID       string                          `json:"projectId,omitempty"`
	ProjectRevision int64                           `json:"projectRevision,omitempty"`
	AgentName       string                          `json:"agentName,omitempty"`
	Source          string                          `json:"source,omitempty"`
	TriggerID       string                          `json:"triggerId,omitempty"`
	Labels          map[string]string               `json:"labels,omitempty"`
	EffectiveConfig *AgentEntrypointEffectiveConfig `json:"effectiveConfig,omitempty"`
	OutputSchema    json.RawMessage                 `json:"outputSchema,omitempty"`
}

// AgentEntrypointRun carries the same command and context for both transports.
type AgentEntrypointRun struct {
	AgentEntrypointSpec
	Context AgentEntrypointContext
}

// EntrypointInput is the guest request for a single non-interactive turn.
type EntrypointInput struct {
	Context AgentEntrypointContext `json:"context"`
	Prompt  string                 `json:"prompt"`
	Files   []ResolvedFile         `json:"files"`
}

// WriteAgentEntrypointRequestFile writes entrypoint-request.json on the host
// and pushes it to the guest when the runtime driver does not share a
// filesystem. It returns the guest path passed to `agent-compose-runtime entrypoint --request-file`.
func WriteAgentEntrypointRequestFile(ctx context.Context, config *appconfig.Config, sandbox *domain.Sandbox, input EntrypointInput, writeFile GuestFileWriterFunc) (string, error) {
	if sandbox == nil {
		return "", fmt.Errorf("sandbox is required to write entrypoint request")
	}
	cfg := *config
	appconfig.ApplyDefaultGuestPaths(&cfg)
	segment := runStateSegment(input.Context.RunID)
	hostDir := filepath.Join(HostSandboxDir(sandbox), "state", "runs", segment)
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		return "", fmt.Errorf("create entrypoint run dir: %w", err)
	}
	if input.Files == nil {
		input.Files = []ResolvedFile{}
	}
	hostPath := filepath.Join(hostDir, "entrypoint-request.json")
	guestPath := posixpath.Join(cfg.GuestStateRoot, "runs", segment, "entrypoint-request.json")
	if err := WriteJSONArtifact(hostPath, input); err != nil {
		return "", fmt.Errorf("write entrypoint request: %w", err)
	}
	if err := SyncHostFileToGuest(ctx, hostPath, guestPath, writeFile); err != nil {
		return "", fmt.Errorf("sync entrypoint request to guest: %w", err)
	}
	return guestPath, nil
}
