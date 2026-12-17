package runs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chaitin/agent-compose/pkg/compose"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/execution"
	"github.com/chaitin/agent-compose/pkg/llms"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// promptAttachFacadeStore is the AgentLLMStore surface prompt attach needs: a
// catalog snapshot plus the facade tokens it mints.
type promptAttachFacadeStore struct {
	ControllerStore
	providers   []llms.Provider
	models      []llms.Model
	bindings    []llms.ProviderModelBinding
	defProvider string
	defModel    string
	hasDefault  bool
	tokens      []llms.FacadeToken
}

var _ llms.AgentLLMStore = (*promptAttachFacadeStore)(nil)

func (s *promptAttachFacadeStore) UpsertDefaultLLMConfig(context.Context, llms.Provider, llms.Model) error {
	return nil
}

func (s *promptAttachFacadeStore) ListEnabledLLMProviders(context.Context) ([]llms.Provider, error) {
	return s.providers, nil
}

func (s *promptAttachFacadeStore) ListEnabledLLMModels(context.Context) ([]llms.Model, error) {
	return s.models, nil
}

func (s *promptAttachFacadeStore) ListLLMProviderModelConfigs(context.Context) ([]llms.ProviderModelBinding, error) {
	return s.bindings, nil
}

func (s *promptAttachFacadeStore) DefaultLLMModelReference(context.Context) (string, string, bool, error) {
	return s.defProvider, s.defModel, s.hasDefault, nil
}

func (s *promptAttachFacadeStore) LLMProviderModelWireAPI(_ context.Context, providerID, _ string) (string, bool, error) {
	if providerID == "openai-test" {
		return llms.APIProtocolResponses, true, nil
	}
	return llms.APIProtocolMessages, true, nil
}

func (s *promptAttachFacadeStore) ListGlobalEnv(context.Context) ([]domain.SandboxEnvVar, error) {
	return nil, nil
}

func (s *promptAttachFacadeStore) SaveLLMFacadeToken(_ context.Context, token llms.FacadeToken) error {
	s.tokens = append(s.tokens, token)
	return nil
}

// UpsertDeclaredConnection records the connection and makes it visible to the
// catalog snapshot a prepare call reloads, which is what a real store does.
func (s *promptAttachFacadeStore) UpsertDeclaredConnection(_ context.Context, provider llms.Provider) error {
	s.providers = append(s.providers, provider)
	return nil
}

// openAIFacadeStore serves gpt-test over responses from one connection and makes
// it the catalog default.
func openAIFacadeStore() *promptAttachFacadeStore {
	return &promptAttachFacadeStore{
		providers: []llms.Provider{{
			ID:             "openai-test",
			ProviderType:   llms.ProviderFamilyOpenAI,
			DefaultWireAPI: llms.APIProtocolResponses,
			BaseURL:        "https://openai.example.test/v1",
			APIKey:         "openai-key",
			Enabled:        true,
		}},
		models:      []llms.Model{{ID: "gpt-test", Name: "gpt-test", DefaultModel: true, Enabled: true}},
		bindings:    []llms.ProviderModelBinding{{ProviderID: "openai-test", ModelID: "gpt-test"}},
		defProvider: "openai-test", defModel: "gpt-test", hasDefault: true,
	}
}

func TestEnsurePromptAttachLLMFacadeEnvClaudeUsesControllerStore(t *testing.T) {
	ctx := context.Background()
	config := &appconfig.Config{
		RuntimeBaseURL: "http://agent-compose.test:7410",
		GuestHomePath:  "/root",
	}
	store := &promptAttachFacadeStore{
		providers: []llms.Provider{{
			ID:             "anthropic-test",
			ProviderType:   llms.ProviderFamilyAnthropic,
			DefaultWireAPI: llms.APIProtocolMessages,
			BaseURL:        "https://anthropic.example.test",
			APIKey:         "anthropic-key",
			Enabled:        true,
		}},
		models:      []llms.Model{{ID: "claude-test", Name: "claude-test", DefaultModel: true, Enabled: true}},
		bindings:    []llms.ProviderModelBinding{{ProviderID: "anthropic-test", ModelID: "claude-test"}},
		defProvider: "anthropic-test", defModel: "claude-test", hasDefault: true,
	}
	sandbox := &domain.Sandbox{
		Summary: domain.SandboxSummary{
			ID:     "sandbox-claude-attach",
			Driver: driver.RuntimeDriverDocker,
		},
	}
	controller := &Controller{config: config, configDB: store}

	env, err := promptAttachTestEnv(controller.preparePromptAttachLLMFacade(ctx, sandbox, execution.AgentConfig{Provider: "claude"}, "run-claude-attach"))
	if err != nil {
		t.Fatalf("ensurePromptAttachLLMFacadeEnv returned error: %v", err)
	}
	if env["LLM_API_PROTOCOL"] != llms.APIProtocolMessages {
		t.Fatalf("Claude facade env = %#v", env)
	}
	if env["ANTHROPIC_BASE_URL"] != "http://agent-compose.test:7410/api/runtime/sandboxes/sandbox-claude-attach/llm/anthropic" {
		t.Fatalf("ANTHROPIC_BASE_URL = %q", env["ANTHROPIC_BASE_URL"])
	}
	if env[llms.GuestModelEnvName] != "claude-test" {
		t.Fatalf("Claude resolved model = %q", env[llms.GuestModelEnvName])
	}
	if env["AGENT_COMPOSE_SANDBOX_TOKEN"] == "" || len(store.tokens) != 1 {
		t.Fatalf("Claude facade token env = %q, saved tokens = %#v", env["AGENT_COMPOSE_SANDBOX_TOKEN"], store.tokens)
	}
	token := store.tokens[0]
	if token.SandboxID != sandbox.Summary.ID || token.Source != "agent" || token.RunID != "run-claude-attach" ||
		token.ProviderID != "anthropic-test" || token.Model != "claude-test" || token.WireAPI != llms.APIProtocolMessages {
		t.Fatalf("stored token = %#v", token)
	}
}

func TestEnsurePromptAttachLLMFacadeEnvRejectsManagedCodexWithoutReachableFacade(t *testing.T) {
	isolatePromptAttachLLMEnv(t)
	store := openAIFacadeStore()
	sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sandbox-codex-no-facade", Driver: driver.RuntimeDriverDocker}}
	controller := &Controller{
		config:   &appconfig.Config{HttpListen: "127.0.0.1:7410", GuestHomePath: "/root"},
		configDB: store,
	}

	env, err := promptAttachTestEnv(controller.preparePromptAttachLLMFacade(
		context.Background(),
		sandbox,
		execution.AgentConfig{Provider: "codex", Model: "gpt-test"},
		"run-codex-no-facade",
	))
	if !errors.Is(err, domain.ErrFailedPrecondition) {
		t.Fatalf("ensurePromptAttachLLMFacadeEnv error = %v, want failed precondition", err)
	}
	if len(env) != 0 || len(store.tokens) != 0 {
		t.Fatalf("facade env = %#v, tokens = %#v; want no partial configuration", env, store.tokens)
	}
}

func TestEnsurePromptAttachLLMFacadeEnvOpenCodeUsesSharedRuntimeConfig(t *testing.T) {
	isolatePromptAttachLLMEnv(t)
	root := t.TempDir()
	config := &appconfig.Config{
		RuntimeBaseURL: "http://agent-compose.test:7410",
		GuestHomePath:  "/root",
	}
	store := openAIFacadeStore()
	sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{
		ID:            "sandbox-opencode-attach",
		Driver:        driver.RuntimeDriverDocker,
		WorkspacePath: filepath.Join(root, "sandbox", "workspace"),
	}}
	controller := &Controller{config: config, configDB: store}

	env, err := promptAttachTestEnv(controller.preparePromptAttachLLMFacade(
		context.Background(),
		sandbox,
		execution.AgentConfig{Provider: "opencode", Model: "gpt-test"},
		"run-opencode-attach",
	))
	if err != nil {
		t.Fatalf("ensurePromptAttachLLMFacadeEnv returned error: %v", err)
	}
	// LLM_API_PROTOCOL is the protocol the resolved upstream serves (this
	// provider's responses default); the guest's chat-completions ingress is
	// pinned by the facade token instead.
	if env["LLM_API_PROTOCOL"] != llms.APIProtocolResponses ||
		env["OPENCODE_CONFIG"] != "/root/.config/opencode/opencode.json" ||
		env["LLM_MODEL"] != "agent-compose/gpt-test" ||
		env["OPENCODE_MODEL"] != "agent-compose/gpt-test" {
		t.Fatalf("OpenCode facade env = %#v", env)
	}
	if env["AGENT_COMPOSE_SANDBOX_TOKEN"] == "" || len(store.tokens) != 1 {
		t.Fatalf("OpenCode token env = %q, saved tokens = %#v", env["AGENT_COMPOSE_SANDBOX_TOKEN"], store.tokens)
	}
	token := store.tokens[0]
	if token.Model != "gpt-test" || token.ProviderID != "openai-test" || token.WireAPI != llms.APIProtocolChatCompletions ||
		token.Source != "agent" || token.RunID != "run-opencode-attach" {
		t.Fatalf("stored token = %#v", token)
	}
	configPath := filepath.Join(root, "sandbox", "home", ".config", "opencode", "opencode.json")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read OpenCode runtime config: %v", err)
	}
	if !strings.Contains(string(data), `"gpt-test"`) ||
		!strings.Contains(string(data), `"agent-compose"`) ||
		strings.Contains(string(data), `"agent-compose agent-compose"`) {
		t.Fatalf("OpenCode runtime config = %s", data)
	}
}

// Every console conversation turn mints a fresh facade token and rewrites the
// provider configuration through this entry point. Starting the sandbox wrote
// the project's MCP servers into the same provider files, so a turn that
// refreshes the facade configuration must not leave the guest CLI without them.
func TestEnsurePromptAttachLLMFacadeEnvKeepsProviderMCPConfig(t *testing.T) {
	isolatePromptAttachLLMEnv(t)
	mcps := map[string]compose.NormalizedMCPServerSpec{
		"docs": {Type: "remote", Transport: "http", URL: "https://docs.example/mcp"},
	}
	tests := []struct {
		provider string
		relPath  string
		marker   string
	}{
		{provider: "codex", relPath: filepath.Join(".codex", "config.toml"), marker: "[mcp_servers.docs]"},
		{provider: "opencode", relPath: filepath.Join(".config", "opencode", "opencode.json"), marker: `"docs"`},
	}
	for _, tc := range tests {
		t.Run(tc.provider, func(t *testing.T) {
			root := t.TempDir()
			config := &appconfig.Config{
				RuntimeBaseURL: "http://agent-compose.test:7410",
				GuestHomePath:  "/root",
			}
			sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{
				ID:            "sandbox-" + tc.provider + "-mcp",
				Driver:        driver.RuntimeDriverDocker,
				WorkspacePath: filepath.Join(root, "sandbox", "workspace"),
			}}
			seedMCPConfig := llms.WriteOpenCodeMCPConfig
			if tc.provider == "codex" {
				seedMCPConfig = llms.WriteCodexMCPConfig
			}
			if err := seedMCPConfig(context.Background(), config, sandbox, mcps, nil); err != nil {
				t.Fatalf("seed %s mcp config: %v", tc.provider, err)
			}
			controller := &Controller{config: config, configDB: openAIFacadeStore()}
			if _, err := promptAttachTestEnv(controller.preparePromptAttachLLMFacade(
				context.Background(),
				sandbox,
				execution.AgentConfig{Provider: tc.provider, Model: "gpt-test"},
				"run-"+tc.provider+"-mcp",
			)); err != nil {
				t.Fatalf("ensurePromptAttachLLMFacadeEnv returned error: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(root, "sandbox", "home", tc.relPath))
			if err != nil {
				t.Fatalf("read %s runtime config: %v", tc.provider, err)
			}
			if !strings.Contains(string(data), tc.marker) {
				t.Fatalf("%s prompt attach dropped the managed MCP config: %s", tc.provider, data)
			}
		})
	}
}

func isolatePromptAttachLLMEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"LLM_API_ENDPOINT",
		"LLM_API_PROTOCOL",
		"LLM_API_KEY",
		"LLM_API_HEADERS",
		"OPENAI_API_KEY",
		"LLM_MODEL",
		"ANTHROPIC_BASE_URL",
		"ANTHROPIC_API_ENDPOINT",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"ANTHROPIC_MODEL",
		"CLAUDE_MODEL",
	} {
		t.Setenv(key, "")
	}
}

func TestEnsurePromptAttachLLMFacadeEnvPiUsesSharedRuntimeConfig(t *testing.T) {
	root := t.TempDir()
	config := &appconfig.Config{
		RuntimeBaseURL: "http://agent-compose.test:7410",
		GuestHomePath:  "/root",
	}
	store := openAIFacadeStore()
	sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{
		ID:            "sandbox-pi-attach",
		Driver:        driver.RuntimeDriverDocker,
		WorkspacePath: filepath.Join(root, "sandbox", "workspace"),
	}}
	controller := &Controller{config: config, configDB: store}

	env, err := promptAttachTestEnv(controller.preparePromptAttachLLMFacade(
		context.Background(),
		sandbox,
		execution.AgentConfig{Provider: "pi", Model: "gpt-test"},
		"run-pi-attach",
	))
	if err != nil {
		t.Fatalf("ensurePromptAttachLLMFacadeEnv returned error: %v", err)
	}
	if env["LLM_API_PROTOCOL"] != llms.APIProtocolResponses || env["PI_CODING_AGENT_DIR"] != "/root/.pi/agent" {
		t.Fatalf("Pi facade env = %#v", env)
	}
	if env[llms.GuestModelEnvName] != "agent-compose/gpt-test" {
		t.Fatalf("Pi resolved model = %q", env[llms.GuestModelEnvName])
	}
	if env["AGENT_COMPOSE_SANDBOX_TOKEN"] == "" || len(store.tokens) != 1 {
		t.Fatalf("Pi token env = %q, saved tokens = %#v", env["AGENT_COMPOSE_SANDBOX_TOKEN"], store.tokens)
	}
	token := store.tokens[0]
	if token.Model != "gpt-test" || token.ProviderID != "openai-test" || token.Source != "agent" || token.RunID != "run-pi-attach" {
		t.Fatalf("stored token = %#v", token)
	}
	configPath := filepath.Join(root, "sandbox", "home", ".pi", "agent", "models.json")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read Pi runtime config: %v", err)
	}
	if !strings.Contains(string(data), `"gpt-test"`) || !strings.Contains(string(data), `"openai-responses"`) {
		t.Fatalf("Pi runtime config = %s", data)
	}
}

// TestEnsurePromptAttachLLMFacadeEnvDshMintsRunScopedFacade guards the pairing
// between promptAttachProviders and the shared facade entry point: dsh is an
// accepted attach provider, so it must also get a facade environment here. That
// environment is per-exec and never persisted onto the sandbox, so a missing
// case leaves the guest with no endpoint, no token and no model.
func TestEnsurePromptAttachLLMFacadeEnvDshMintsRunScopedFacade(t *testing.T) {
	isolatePromptAttachLLMEnv(t)
	config := &appconfig.Config{
		RuntimeBaseURL: "http://agent-compose.test:7410",
		GuestHomePath:  "/root",
	}
	store := openAIFacadeStore()
	sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sandbox-dsh-attach", Driver: driver.RuntimeDriverDocker}}
	controller := &Controller{config: config, configDB: store}

	env, err := promptAttachTestEnv(controller.preparePromptAttachLLMFacade(
		context.Background(),
		sandbox,
		execution.AgentConfig{Provider: "dsh", Model: "gpt-test"},
		"run-dsh-attach",
	))
	if err != nil {
		t.Fatalf("ensurePromptAttachLLMFacadeEnv returned error: %v", err)
	}
	if env["DSH_MODEL"] != "gpt-test" || env["DSH_WIRE_API"] != "openai-responses" ||
		env["LLM_API_PROTOCOL"] != llms.APIProtocolResponses {
		t.Fatalf("DSH facade env = %#v", env)
	}
	if env["LLM_API_ENDPOINT"] != "http://agent-compose.test:7410/api/runtime/sandboxes/sandbox-dsh-attach/llm/openai/v1" {
		t.Fatalf("LLM_API_ENDPOINT = %q", env["LLM_API_ENDPOINT"])
	}
	if env["AGENT_COMPOSE_SANDBOX_TOKEN"] == "" || env["LLM_API_KEY"] != env["AGENT_COMPOSE_SANDBOX_TOKEN"] || len(store.tokens) != 1 {
		t.Fatalf("DSH token env = %#v, saved tokens = %#v", env, store.tokens)
	}
	if token := store.tokens[0]; token.Model != "gpt-test" || token.ProviderID != "openai-test" ||
		token.Source != "agent" || token.RunID != "run-dsh-attach" {
		t.Fatalf("stored token = %#v", token)
	}
}

// TestPromptAttachProvidersAllHaveFacadeCases is the general form of the bug
// above: every provider prompt attach accepts must resolve a facade
// environment, or its guest starts with no LLM credentials at all.
func TestPromptAttachProvidersAllHaveFacadeCases(t *testing.T) {
	isolatePromptAttachLLMEnv(t)
	store := openAIFacadeStore()
	models := map[string]string{"codex": "gpt-test", "claude": "", "opencode": "gpt-test", "pi": "gpt-test", "dsh": "gpt-test"}
	for provider := range promptAttachProviders {
		root := t.TempDir()
		sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{
			ID:            "sandbox-" + provider,
			Driver:        driver.RuntimeDriverDocker,
			WorkspacePath: filepath.Join(root, "sandbox", "workspace"),
		}}
		controller := &Controller{
			config:   &appconfig.Config{RuntimeBaseURL: "http://agent-compose.test:7410", GuestHomePath: "/root"},
			configDB: store,
		}
		env, err := promptAttachTestEnv(controller.preparePromptAttachLLMFacade(
			context.Background(),
			sandbox,
			execution.AgentConfig{Provider: provider, Model: models[provider]},
			"run-"+provider,
		))
		if err != nil {
			t.Fatalf("%s: ensurePromptAttachLLMFacadeEnv returned error: %v", provider, err)
		}
		if env["AGENT_COMPOSE_SANDBOX_TOKEN"] == "" {
			t.Fatalf("%s: prompt attach accepts the provider but mints no facade token: %#v", provider, env)
		}
	}
}

// The start frame's model becomes the agent's --model, which overrides the model
// variable the facade just exported. It therefore has to carry the facade's
// resolved reference: pi and opencode address models through the provider key
// written into their config, so the runner must forward the namespaced value
// rather than the configured one.
func TestPromptAttachRuntimeModelUsesFacadeResolvedModel(t *testing.T) {
	managedEnv := map[string]string{llms.GuestModelEnvName: "agent-compose/gpt-test"}
	for _, provider := range []string{"codex", "claude", "opencode", "pi", "dsh"} {
		agent := execution.AgentConfig{Provider: provider, Model: "gpt-test"}
		if model := promptAttachRuntimeModel(agent, managedEnv); model != "agent-compose/gpt-test" {
			t.Fatalf("%s runtime model = %q, want the facade-resolved model", provider, model)
		}
	}
}

// A facade that resolved no model leaves the agent to authenticate on its own,
// so the configured model must reach the runner untouched.
func TestPromptAttachRuntimeModelKeepsConfiguredModelWithoutFacadeModel(t *testing.T) {
	agent := execution.AgentConfig{Provider: "pi", Model: "openai/gpt-test"}
	if model := promptAttachRuntimeModel(agent, map[string]string{}); model != "openai/gpt-test" {
		t.Fatalf("runtime model without facade model = %q", model)
	}
}

// Provider-specific model variables stay the agent CLI's own input; only the
// facade-resolved variable decides which model the runner is told to use.
func TestPromptAttachRuntimeModelIgnoresProviderSpecificModelEnv(t *testing.T) {
	managedEnv := map[string]string{"OPENCODE_MODEL": "agent-compose/gpt-test", "CODEX_MODEL": "agent-compose/gpt-test"}
	agent := execution.AgentConfig{Provider: "codex", Model: "openai/gpt-test"}
	if model := promptAttachRuntimeModel(agent, managedEnv); model != "openai/gpt-test" {
		t.Fatalf("runtime model = %q, want the configured model", model)
	}
}

func promptAttachTestEnv(prepared *llms.AgentLLM, err error) (map[string]string, error) {
	if prepared == nil {
		return nil, err
	}
	return prepared.Env, err
}
