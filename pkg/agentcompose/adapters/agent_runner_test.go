package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/execution"
	"github.com/chaitin/agent-compose/pkg/internal/testutil"
	"github.com/chaitin/agent-compose/pkg/llms"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/storage/sandboxstore"
)

func TestPromptEffortArgs(t *testing.T) {
	for _, effort := range []string{"", "medium", "minimal"} {
		args := agentPromptArgs(&appconfig.Config{}, AgentExecSpecRequest{Agent: "codex", Effort: effort})
		if strings.Contains(strings.Join(args, " "), "--effort") != (effort != "") || effort != "" && args[len(args)-1] != effort {
			t.Fatalf("effort %q: %v", effort, args)
		}
	}
}

type fakeAgentDefinitionStore struct {
	agent domain.AgentDefinition
	err   error
}

func (s fakeAgentDefinitionStore) GetAgentDefinition(context.Context, string) (domain.AgentDefinition, error) {
	if s.err != nil {
		return domain.AgentDefinition{}, s.err
	}
	return s.agent, nil
}

type fakeAgentRuntime struct {
	specs        []domain.ExecSpec
	streamChunks []domain.ExecChunk
	result       domain.ExecResult
	err          error
}

// The managed environment configures the selected agent's own family. The
// startup facade publishes both families on top of that, so a codex sandbox also
// carries the Anthropic aliases for an image whose entrypoint reads them.
func TestAgentRunnerPrepareSandboxAgentEnvironmentConfiguresTheCurrentAgent(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	config := &appconfig.Config{
		DataRoot:             root,
		DbAddr:               filepath.Join(root, "data.db"),
		SandboxRoot:          filepath.Join(root, "sandboxes"),
		RuntimeDriver:        driverpkg.RuntimeDriverBoxlite,
		DefaultImage:         "guest:latest",
		GuestWorkspacePath:   "/workspace",
		GuestStateRoot:       "/state",
		GuestHomePath:        "/root",
		RuntimeBaseURL:       "http://agent-compose.test:7410",
		LLMAPIEndpoint:       "https://llm.example.test/v1",
		LLMAPIKey:            "provider-key",
		LLMModel:             "gpt-default",
		LLMAPIProtocol:       "responses",
		SandboxStartTimeout:  2 * time.Second,
		JupyterProxyBasePath: "/agent-compose/session",
	}
	configDB, store, err := testutil.OpenStores(t, config)
	if err != nil {
		t.Fatalf("OpenStores returned error: %v", err)
	}
	if err := configDB.UpsertDefaultLLMConfig(ctx, llms.Provider{
		ID:           "anthropic-primary",
		Name:         "Anthropic",
		ProviderType: llms.ProviderFamilyAnthropic,
		BaseURL:      "https://anthropic.upstream.test",
		APIKey:       "anthropic-upstream-secret",
		Scope:        llms.ProviderScopeSystem,
	}, llms.Model{ID: "claude-agent", Name: "claude-agent", Enabled: true, Scope: llms.ProviderScopeSystem}); err != nil {
		t.Fatalf("save Anthropic provider: %v", err)
	}
	// The codex agent declares gpt-agent, so bind it to exactly one connection.
	// Connection selection is not family-based: an unbound model with several
	// configured connections is ambiguous by design.
	if err := configDB.UpsertDefaultLLMConfig(ctx, llms.Provider{
		ID:             "openai-primary",
		Name:           "OpenAI",
		ProviderType:   llms.ProviderFamilyOpenAI,
		DefaultWireAPI: llms.APIProtocolResponses,
		BaseURL:        "https://openai.upstream.test/v1",
		APIKey:         "openai-upstream-secret",
		Scope:          llms.ProviderScopeSystem,
	}, llms.Model{ID: "gpt-agent", Name: "gpt-agent", Enabled: true, Scope: llms.ProviderScopeSystem}); err != nil {
		t.Fatalf("save OpenAI provider: %v", err)
	}
	session, err := store.CreateSandbox(ctx, "agent environment", "", driverpkg.RuntimeDriverBoxlite, "guest:latest", "", domain.SandboxTypeManual, nil, nil, []domain.SandboxTag{
		{Name: domain.AgentSandboxTagSource, Value: domain.AgentSandboxTagSourceVal},
		{Name: domain.AgentSandboxTagID, Value: "agent-1"},
	})
	if err != nil {
		t.Fatalf("CreateSandbox returned error: %v", err)
	}
	payload, err := json.Marshal(map[string]any{
		"mcp_servers": map[string]any{
			"filesystem": map[string]any{"type": "local", "command": "npx", "args": []string{"server"}},
		},
	})
	if err != nil {
		t.Fatalf("Marshal returned error: %v", err)
	}
	definition := &domain.AgentDefinition{
		ID:           "agent-1",
		Enabled:      true,
		Provider:     "codex",
		Model:        "gpt-agent",
		SystemPrompt: "Use the configured agent identity",
		ConfigJSON:   string(payload),
	}
	runner := NewAgentRunner(AgentRunnerDeps{
		Config:   config,
		Store:    store,
		ConfigDB: configDB,
		Agents:   fakeAgentDefinitionStore{agent: *definition},
		Runtimes: nil,
	})
	if err := runner.PrepareSandboxAgentEnvironmentFromTags(ctx, session); err != nil {
		t.Fatalf("PrepareSandboxAgentEnvironmentFromTags returned error: %v", err)
	}

	env := domain.SandboxEnvMap(session.RuntimeEnvItems)
	if env["OPENAI_API_KEY"] == "" || env["OPENAI_BASE_URL"] == "" {
		t.Fatalf("missing current Codex environment: %#v", env)
	}
	if env := domain.SandboxEnvMap(session.RuntimeEnvItems); env["ANTHROPIC_API_KEY"] == "" || !strings.HasSuffix(env["ANTHROPIC_BASE_URL"], "/llm/anthropic") {
		t.Fatalf("Codex is missing the Anthropic startup facade: %#v", env)
	}
	if data, err := os.ReadFile(execution.HostAgentSystemPromptPath(session)); err != nil || string(data) != definition.SystemPrompt {
		t.Fatalf("system prompt = %q err=%v", string(data), err)
	}
	if data, err := os.ReadFile(execution.HostAgentMCPConfigPath(session)); err != nil || !strings.Contains(string(data), `"filesystem"`) {
		t.Fatalf("generic MCP config = %q err=%v", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Join(execution.HostSandboxHome(session), ".codex", "config.toml")); err != nil || !strings.Contains(string(data), "[mcp_servers.filesystem]") {
		t.Fatalf("Codex config = %q err=%v", string(data), err)
	}
	token, err := configDB.GetLLMFacadeToken(ctx, env["AGENT_COMPOSE_SANDBOX_TOKEN"])
	if err != nil {
		t.Fatalf("GetLLMFacadeToken returned error: %v", err)
	}
	if token.Model != "gpt-agent" || token.ProviderID != "openai-primary" || token.Source != "session" || token.RunID != "" {
		t.Fatalf("sandbox token = %#v", token)
	}
	if err := store.UpdateSandbox(ctx, session); err != nil {
		t.Fatalf("UpdateSandbox returned error: %v", err)
	}
	reloaded, err := store.GetSandbox(ctx, session.Summary.ID)
	if err != nil {
		t.Fatalf("GetSandbox returned error: %v", err)
	}
	if len(reloaded.RuntimeEnvItems) != 0 || domain.SandboxEnvMap(reloaded.EnvItems)["ANTHROPIC_API_KEY"] != "" || domain.SandboxEnvMap(reloaded.EnvItems)["OPENAI_API_KEY"] != "" {
		t.Fatalf("transient facade environment persisted: %#v", reloaded)
	}
}

func TestAgentRunnerPrepareSandboxAgentEnvironmentFromTagsRejectsInvalidDefinition(t *testing.T) {
	session := &domain.Sandbox{Summary: domain.SandboxSummary{Tags: []domain.SandboxTag{
		{Name: domain.AgentSandboxTagSource, Value: domain.AgentSandboxTagSourceVal},
		{Name: domain.AgentSandboxTagID, Value: "agent-1"},
		{Name: domain.AgentSandboxTagProvider, Value: "opencode"},
	}}}

	t.Run("definition lookup failure", func(t *testing.T) {
		lookupErr := errors.New("definition unavailable")
		runner := NewAgentRunner(AgentRunnerDeps{
			Config:   nil,
			Store:    nil,
			ConfigDB: nil,
			Agents:   fakeAgentDefinitionStore{err: lookupErr},
			Runtimes: nil,
		})
		err := runner.PrepareSandboxAgentEnvironmentFromTags(context.Background(), session)
		if !errors.Is(err, lookupErr) {
			t.Fatalf("PrepareSandboxAgentEnvironmentFromTags error = %v, want %v", err, lookupErr)
		}
	})

	t.Run("disabled definition", func(t *testing.T) {
		runner := NewAgentRunner(AgentRunnerDeps{
			Config:   nil,
			Store:    nil,
			ConfigDB: nil,
			Agents:   fakeAgentDefinitionStore{agent: domain.AgentDefinition{ID: "agent-1", Enabled: false}},
			Runtimes: nil,
		})
		err := runner.PrepareSandboxAgentEnvironmentFromTags(context.Background(), session)
		if err == nil || !strings.Contains(err.Error(), "is disabled") {
			t.Fatalf("PrepareSandboxAgentEnvironmentFromTags error = %v, want disabled definition", err)
		}
	})
}

func (r *fakeAgentRuntime) EnsureSandbox(context.Context, *domain.Sandbox, domain.VMState, domain.ProxyState) (domain.SandboxVMInfo, error) {
	return domain.SandboxVMInfo{}, nil
}

func (r *fakeAgentRuntime) StopSandbox(context.Context, *domain.Sandbox, domain.VMState) (bool, error) {
	return false, nil
}

func (r *fakeAgentRuntime) RemoveSandbox(context.Context, *domain.Sandbox, domain.VMState) error {
	return nil
}

func (r *fakeAgentRuntime) Exec(context.Context, *domain.Sandbox, domain.VMState, domain.ExecSpec) (domain.ExecResult, error) {
	return domain.ExecResult{}, nil
}

func (r *fakeAgentRuntime) ExecStream(_ context.Context, _ *domain.Sandbox, _ domain.VMState, spec domain.ExecSpec, stream domain.ExecStreamWriter) (domain.ExecResult, error) {
	r.specs = append(r.specs, spec)
	for _, chunk := range r.streamChunks {
		if stream != nil {
			stream(chunk)
		}
	}
	if r.err != nil {
		return domain.ExecResult{}, r.err
	}
	if r.result.Stdout != "" || r.result.Stderr != "" || r.result.Output != "" || r.result.ExitCode != 0 || r.result.Success {
		return r.result, nil
	}
	payload := execution.AgentResultPrefix + `{"provider":"codex","threadId":"agent-thread-1","finalText":"done","transcript":"trace","stopReason":"completed"}`
	return domain.ExecResult{Stdout: payload, Output: payload, ExitCode: 0, Success: true}, nil
}

func TestAgentRunnerRetainsFacadeTokenOnlyWhenExecTerminationIsUnconfirmed(t *testing.T) {
	tests := []struct {
		name         string
		runtimeErr   error
		wantRetained bool
	}{
		{name: "confirmed cancellation", runtimeErr: context.Canceled},
		{name: "unconfirmed termination", runtimeErr: domain.ErrExecTerminationUnconfirmed, wantRetained: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			config := &appconfig.Config{
				DataRoot:            root,
				DbAddr:              filepath.Join(root, "data.db"),
				SandboxRoot:         filepath.Join(root, "sandboxes"),
				RuntimeDriver:       driverpkg.RuntimeDriverDocker,
				DefaultImage:        "guest:latest",
				GuestWorkspacePath:  "/workspace",
				GuestStateRoot:      "/data/state",
				GuestRuntimeRoot:    "/data/runtime",
				GuestHomePath:       "/root",
				RuntimeBaseURL:      "http://agent-compose.test:7410",
				LLMAPIKey:           "provider-key",
				SandboxStartTimeout: 2 * time.Second,
			}
			configDB, store, err := testutil.OpenStores(t, config)
			if err != nil {
				t.Fatalf("OpenStores returned error: %v", err)
			}
			// The agent declares no model, so the catalog default supplies one
			// and the run is managed: a facade token must be minted for the
			// retention assertions below.
			if err := configDB.UpsertDefaultLLMConfig(context.Background(), llms.Provider{
				ID: "anthropic-primary", Name: "Anthropic", ProviderType: llms.ProviderFamilyAnthropic,
				BaseURL: "https://anthropic.upstream.test", APIKey: "anthropic-upstream-secret", Scope: llms.ProviderScopeSystem,
			}, llms.Model{ID: "claude-agent", Name: "claude-agent", DefaultModel: true, Enabled: true, Scope: llms.ProviderScopeSystem}); err != nil {
				t.Fatalf("seed llm catalog: %v", err)
			}
			session, err := store.CreateSandbox(context.Background(), "token lifecycle", "", driverpkg.RuntimeDriverDocker, "guest:latest", "", domain.SandboxTypeManual, nil, nil, nil)
			if err != nil {
				t.Fatalf("CreateSandbox returned error: %v", err)
			}
			session.Summary.VMStatus = domain.VMStatusRunning
			if err := store.UpdateSandbox(context.Background(), session); err != nil {
				t.Fatalf("UpdateSandbox returned error: %v", err)
			}
			if err := store.SaveVMState(session.Summary.ID, domain.VMState{Driver: driverpkg.RuntimeDriverDocker, BoxID: "container-1"}); err != nil {
				t.Fatalf("SaveVMState returned error: %v", err)
			}
			runtime := &fakeAgentRuntime{err: tt.runtimeErr}
			runner := NewAgentRunner(AgentRunnerDeps{
				Config:   config,
				Store:    store,
				ConfigDB: configDB,
				Agents:   nil,
				Runtimes: fakeRuntimeProvider{runtime: runtime},
			})
			_, _, err = runner.ExecuteAgentRun(context.Background(), AgentRunRequest{
				Session:           session,
				Agent:             "claude",
				AgentDefinitionID: "",
				Model:             "",
				RunID:             "run-1",
				Message:           "wait",
				OutputSchemaJSON:  "",
			}, nil)
			if !errors.Is(err, tt.runtimeErr) {
				t.Fatalf("ExecuteAgentRun error = %v, want %v", err, tt.runtimeErr)
			}
			if len(runtime.specs) != 1 {
				t.Fatalf("runtime specs = %#v", runtime.specs)
			}
			token := runtime.specs[0].Env["AGENT_COMPOSE_SANDBOX_TOKEN"]
			if token == "" {
				t.Fatal("runtime spec missing facade token")
			}
			_, tokenErr := configDB.GetLLMFacadeToken(context.Background(), token)
			if tt.wantRetained && tokenErr != nil {
				t.Fatalf("facade token was removed after unconfirmed termination: %v", tokenErr)
			}
			if !tt.wantRetained && !errors.Is(tokenErr, domain.ErrNotFound) {
				t.Fatalf("facade token after confirmed termination error = %v, want not found", tokenErr)
			}
		})
	}
}

func TestAgentRunnerExecuteAgentRunHonoursTheSandboxProviderEnv(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	config := &appconfig.Config{
		DataRoot:            root,
		DbAddr:              filepath.Join(root, "data.db"),
		SandboxRoot:         filepath.Join(root, "sandboxes"),
		RuntimeDriver:       driverpkg.RuntimeDriverDocker,
		DefaultImage:        "guest:latest",
		GuestWorkspacePath:  "/workspace",
		GuestStateRoot:      "/data/state",
		GuestRuntimeRoot:    "/data/runtime",
		GuestHomePath:       "/root",
		RuntimeBaseURL:      "http://agent-compose.test:7410",
		LLMAPIKey:           "provider-key",
		SandboxStartTimeout: 2 * time.Second,
	}
	configDB, store, err := testutil.OpenStores(t, config)
	if err != nil {
		t.Fatalf("OpenStores returned error: %v", err)
	}
	// A catalog connection serves claude here, so a run that decided managed
	// instead of honouring the sandbox's declaration would mint a facade token
	// and point the CLI at the facade route.
	if err := configDB.UpsertDefaultLLMConfig(ctx, llms.Provider{
		ID: "anthropic-primary", Name: "Anthropic", ProviderType: llms.ProviderFamilyAnthropic,
		BaseURL: "https://anthropic.upstream.test", APIKey: "anthropic-upstream-secret", Scope: llms.ProviderScopeSystem,
	}, llms.Model{ID: "claude-agent", Name: "claude-agent", DefaultModel: true, Enabled: true, Scope: llms.ProviderScopeSystem}); err != nil {
		t.Fatalf("seed llm catalog: %v", err)
	}
	session, err := store.CreateSandbox(ctx, "declared upstream", "", driverpkg.RuntimeDriverDocker, "guest:latest", "", domain.SandboxTypeManual, nil, nil, nil)
	if err != nil {
		t.Fatalf("CreateSandbox returned error: %v", err)
	}
	session.Summary.VMStatus = domain.VMStatusRunning
	if err := store.UpdateSandbox(ctx, session); err != nil {
		t.Fatalf("UpdateSandbox returned error: %v", err)
	}
	if err := store.SaveVMState(session.Summary.ID, domain.VMState{Driver: driverpkg.RuntimeDriverDocker, BoxID: "container-1"}); err != nil {
		t.Fatalf("SaveVMState returned error: %v", err)
	}
	// This is the declaration the sandbox start path decided from: a project
	// variable published the credential before the sandbox existed, so the
	// definition this run resolves carries no environment of its own.
	session.SetProviderEnvItems([]domain.SandboxEnvVar{
		{Name: "LLM_API_ENDPOINT", Value: "https://declared.upstream.test"},
		{Name: "LLM_API_KEY", Value: "declared-upstream-key"},
		{Name: "LLM_MODEL", Value: "declared-model"},
	})
	payload := execution.AgentResultPrefix + `{"provider":"claude","threadId":"declared-thread","finalText":"done","transcript":"trace","stopReason":"completed"}`
	runtime := &fakeAgentRuntime{result: domain.ExecResult{Stdout: payload, Output: payload, ExitCode: 0, Success: true}}
	runner := NewAgentRunner(AgentRunnerDeps{Config: config, Store: store, ConfigDB: configDB, Runtimes: fakeRuntimeProvider{runtime: runtime}})

	if _, _, err := runner.ExecuteAgentRun(ctx, AgentRunRequest{Session: session, Agent: "claude", RunID: "run-declared", Message: "hello"}, nil); err != nil {
		t.Fatalf("ExecuteAgentRun returned error: %v", err)
	}
	if len(runtime.specs) != 1 {
		t.Fatalf("runtime specs = %#v", runtime.specs)
	}
	env := runtime.specs[0].Env
	// The declared upstream is imported into the daemon's connection
	// configuration and proxied, so the run presents only a facade token and the
	// declared key never reaches the guest.
	token := env["AGENT_COMPOSE_SANDBOX_TOKEN"]
	if token == "" {
		t.Fatalf("run did not proxy the declared upstream: %#v", env)
	}
	if env["ANTHROPIC_API_KEY"] != token || env["ANTHROPIC_AUTH_TOKEN"] != token {
		t.Fatalf("declared run did not present the facade token: %#v", env)
	}
	if env["ANTHROPIC_BASE_URL"] == "https://declared.upstream.test" {
		t.Fatalf("guest still points at the declared upstream: %#v", env)
	}
	for name, value := range env {
		if strings.Contains(value, "declared-upstream-key") {
			t.Fatalf("env[%s] carries the declared upstream key", name)
		}
	}
	if env["ANTHROPIC_MODEL"] != "declared-model" || env["CLAUDE_MODEL"] != "declared-model" {
		t.Fatalf("run did not use the declared model: %#v", env)
	}
	var tokens int
	if err := configDB.DB().QueryRowContext(ctx, `SELECT COUNT(1) FROM llm_facade_token WHERE sandbox_id = ?`, session.Summary.ID).Scan(&tokens); err != nil {
		t.Fatalf("count facade tokens: %v", err)
	}
	if tokens != 0 {
		t.Fatalf("facade tokens still live after a completed declared run = %d, want 0", tokens)
	}
	// The declaration was imported into the daemon's own connection
	// configuration, which is what let the run proxy it.
	var apiKey string
	if err := configDB.DB().QueryRowContext(ctx, `SELECT api_key FROM llm_provider WHERE id LIKE ?`, llms.DeclaredConnectionPrefix+session.Summary.ID+":%").Scan(&apiKey); err != nil {
		t.Fatalf("read declared connection for sandbox %s: %v", session.Summary.ID, err)
	}
	if apiKey != "declared-upstream-key" {
		t.Error("the daemon-side connection does not carry the declared credential")
	}
}

func TestAgentRunnerExecuteAgentRunRecoversLegacyProviderEnv(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	config := &appconfig.Config{
		DataRoot:            root,
		DbAddr:              filepath.Join(root, "data.db"),
		SandboxRoot:         filepath.Join(root, "sandboxes"),
		RuntimeDriver:       driverpkg.RuntimeDriverDocker,
		DefaultImage:        "guest:latest",
		GuestWorkspacePath:  "/workspace",
		GuestStateRoot:      "/data/state",
		GuestRuntimeRoot:    "/data/runtime",
		GuestHomePath:       "/root",
		RuntimeBaseURL:      "http://agent-compose.test:7410",
		SandboxStartTimeout: 2 * time.Second,
	}
	configDB, store, err := testutil.OpenStores(t, config)
	if err != nil {
		t.Fatalf("OpenStores returned error: %v", err)
	}
	// A catalog connection serves codex here, so a run that decided managed
	// instead of recovering the sandbox's own declaration would mint a facade
	// token and use the catalog model.
	if err := configDB.UpsertDefaultLLMConfig(ctx, llms.Provider{
		ID: "openai-primary", Name: "OpenAI", ProviderType: llms.ProviderFamilyOpenAI,
		DefaultWireAPI: llms.APIProtocolResponses,
		BaseURL:        "https://openai.upstream.test/v1", APIKey: "openai-upstream-secret", Scope: llms.ProviderScopeSystem,
	}, llms.Model{ID: "gpt-agent", Name: "gpt-agent", DefaultModel: true, Enabled: true, Scope: llms.ProviderScopeSystem}); err != nil {
		t.Fatalf("seed llm catalog: %v", err)
	}
	// Provider provenance did not exist when this sandbox was created, so its
	// persisted environment is the only record of the upstream it declared.
	session, err := store.CreateSandbox(ctx, "legacy provider env", "", driverpkg.RuntimeDriverDocker, "guest:latest", "", domain.SandboxTypeManual, nil, []domain.SandboxEnvVar{
		{Name: "OPENAI_BASE_URL", Value: "https://legacy.upstream.test/v1"},
		{Name: "OPENAI_API_KEY", Value: "legacy-upstream-key", Secret: true},
		{Name: "CODEX_MODEL", Value: "legacy-model"},
	}, nil)
	if err != nil {
		t.Fatalf("CreateSandbox returned error: %v", err)
	}
	if session.ProviderEnvOverrideNames != nil {
		t.Fatalf("fixture is not provenance-less: %#v", session.ProviderEnvOverrideNames)
	}
	session.Summary.VMStatus = domain.VMStatusRunning
	if err := store.UpdateSandbox(ctx, session); err != nil {
		t.Fatalf("UpdateSandbox returned error: %v", err)
	}
	if err := store.SaveVMState(session.Summary.ID, domain.VMState{Driver: driverpkg.RuntimeDriverDocker, BoxID: "container-1"}); err != nil {
		t.Fatalf("SaveVMState returned error: %v", err)
	}
	payload := execution.AgentResultPrefix + `{"provider":"codex","threadId":"legacy-thread","finalText":"done","transcript":"trace","stopReason":"completed"}`
	runtime := &fakeAgentRuntime{result: domain.ExecResult{Stdout: payload, Output: payload, ExitCode: 0, Success: true}}
	runner := NewAgentRunner(AgentRunnerDeps{Config: config, Store: store, ConfigDB: configDB, Runtimes: fakeRuntimeProvider{runtime: runtime}})

	if _, _, err := runner.ExecuteAgentRun(ctx, AgentRunRequest{Session: session, Agent: "codex", RunID: "run-legacy", Message: "hello"}, nil); err != nil {
		t.Fatalf("ExecuteAgentRun returned error: %v", err)
	}
	if len(runtime.specs) != 1 {
		t.Fatalf("runtime specs = %#v", runtime.specs)
	}
	env := runtime.specs[0].Env
	// The recovered legacy declaration is proxied like any other: the run
	// presents the facade token and the recovered key stays on the daemon.
	token := env["AGENT_COMPOSE_SANDBOX_TOKEN"]
	if token == "" {
		t.Fatalf("run did not proxy the recovered legacy upstream: %#v", env)
	}
	if env["OPENAI_API_KEY"] != token {
		t.Fatalf("recovered legacy run did not present the facade token: %#v", env)
	}
	if env["OPENAI_BASE_URL"] == "https://legacy.upstream.test/v1" {
		t.Fatalf("guest still points at the recovered legacy upstream: %#v", env)
	}
	for name, value := range env {
		if strings.Contains(value, "legacy-upstream-key") {
			t.Fatalf("env[%s] carries the recovered legacy key", name)
		}
	}
	if env["CODEX_MODEL"] != "legacy-model" {
		t.Fatalf("run did not use the recovered legacy model: %#v", env)
	}
	var tokens int
	if err := configDB.DB().QueryRowContext(ctx, `SELECT COUNT(1) FROM llm_facade_token WHERE sandbox_id = ?`, session.Summary.ID).Scan(&tokens); err != nil {
		t.Fatalf("count facade tokens: %v", err)
	}
	if tokens != 0 {
		t.Fatalf("facade tokens still live after a completed recovered legacy run = %d, want 0", tokens)
	}
	// The recovered declaration was imported into the daemon's own connection
	// configuration, which is what let the run proxy it.
	var apiKey string
	if err := configDB.DB().QueryRowContext(ctx, `SELECT api_key FROM llm_provider WHERE id LIKE ?`, llms.DeclaredConnectionPrefix+session.Summary.ID+":%").Scan(&apiKey); err != nil {
		t.Fatalf("read declared connection for sandbox %s: %v", session.Summary.ID, err)
	}
	if apiKey != "legacy-upstream-key" {
		t.Error("the daemon-side connection does not carry the recovered legacy credential")
	}
}

func TestAgentRunnerExecuteAgentRunWritesSystemPromptAndParsesResult(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	config := &appconfig.Config{
		DataRoot:             root,
		SandboxRoot:          filepath.Join(root, "sandboxes"),
		RuntimeDriver:        driverpkg.RuntimeDriverBoxlite,
		DefaultImage:         "guest:latest",
		GuestWorkspacePath:   "/workspace",
		GuestStateRoot:       "/data/state",
		GuestHomePath:        "/root",
		JupyterProxyBasePath: "/agent-compose/session",
		SandboxStartTimeout:  2 * time.Second,
	}
	store, err := sandboxstore.NewWithConfig(config)
	if err != nil {
		t.Fatalf("NewWithConfig returned error: %v", err)
	}
	session, err := store.CreateSandbox(ctx, "agent session", "", driverpkg.RuntimeDriverBoxlite, "guest:latest", "", domain.SandboxTypeManual, nil, nil, nil)
	if err != nil {
		t.Fatalf("CreateSession returned error: %v", err)
	}
	session.Summary.VMStatus = domain.VMStatusRunning
	if err := store.UpdateSandbox(ctx, session); err != nil {
		t.Fatalf("UpdateSession returned error: %v", err)
	}
	runtime := &fakeAgentRuntime{}
	skillSource := filepath.Join(root, "skill-source", "pdf")
	if err := os.MkdirAll(skillSource, 0o755); err != nil {
		t.Fatalf("create skill source: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillSource, "SKILL.md"), []byte("---\nname: pdf\ndescription: PDF skill\n---\n"), 0o644); err != nil {
		t.Fatalf("write skill source: %v", err)
	}
	runner := NewAgentRunner(AgentRunnerDeps{
		Config:   config,
		Store:    store,
		ConfigDB: nil,
		Agents: fakeAgentDefinitionStore{agent: domain.AgentDefinition{
			ID:           "agent-1",
			SystemPrompt: "Reply only in Chinese",
			Skills:       []domain.AgentSkill{{Name: "pdf", Provider: "file", Path: skillSource}},
		}},
		Runtimes: fakeRuntimeProvider{runtime: runtime},
	})

	result, parsed, err := runner.ExecuteAgentRun(ctx, AgentRunRequest{
		Session:           session,
		Agent:             "codex",
		AgentDefinitionID: "agent-1",
		Model:             "",
		RunID:             "",
		Message:           "hello",
		OutputSchemaJSON:  "",
	}, nil)
	if err != nil {
		t.Fatalf("ExecuteAgentRun returned error: %v", err)
	}
	if !result.Success || !parsed.Success || parsed.FinalText != "done" {
		t.Fatalf("result = %#v parsed = %#v", result, parsed)
	}
	contentBytes, err := os.ReadFile(execution.HostAgentSystemPromptPath(session))
	if err != nil {
		t.Fatalf("ReadFile(system prompt) returned error: %v", err)
	}
	content := string(contentBytes)
	if content != "Reply only in Chinese" {
		t.Fatalf("system prompt = %q", content)
	}
	if len(runtime.specs) != 1 || !strings.Contains(runtime.specs[0].Args[1], "agent-compose-runtime prompt") {
		t.Fatalf("runtime specs = %#v", runtime.specs)
	}
	if !strings.Contains(runtime.specs[0].Args[1], " --skill 'pdf'") {
		t.Fatalf("runtime command missing skill flag: %s", runtime.specs[0].Args[1])
	}
	if _, err := os.Stat(filepath.Join(execution.HostAgentSkillsDir(session), "pdf", "SKILL.md")); err != nil {
		t.Fatalf("projected skill missing: %v", err)
	}
}

func TestBuildAgentExecSpecRelaysTraceContext(t *testing.T) {
	const traceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	const tracestate = "vendor=value"
	config := &appconfig.Config{AgentTelemetry: appconfig.AgentTelemetryConfig{Endpoint: "http://collector:4318"}}
	session := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sandbox-1"}}
	ctx := domain.NewContextWithTraceContext(context.Background(), domain.TraceContext{Traceparent: traceparent, Tracestate: tracestate})

	spec := BuildAgentExecSpec(ctx, config, AgentExecSpecRequest{Session: session, Agent: "codex", PromptPath: "/prompt"})
	var payload struct {
		Traceparent string `json:"traceparent"`
		Tracestate  string `json:"tracestate"`
	}
	if err := json.Unmarshal([]byte(spec.Env["AGENT_COMPOSE_TELEMETRY"]), &payload); err != nil {
		t.Fatalf("decode agent telemetry payload: %v", err)
	}
	if payload.Traceparent != traceparent || payload.Tracestate != tracestate {
		t.Fatalf("agent exec spec did not relay the trace context: %+v", payload)
	}
	if config.GuestHomePath != "" {
		t.Fatalf("BuildAgentExecSpec mutated caller configuration: %q", config.GuestHomePath)
	}
}

func TestAgentRunnerExecuteAgentRunFallsBackToDefinitionModel(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	config := &appconfig.Config{
		DataRoot:             root,
		SandboxRoot:          filepath.Join(root, "sandboxes"),
		RuntimeDriver:        driverpkg.RuntimeDriverBoxlite,
		DefaultImage:         "guest:latest",
		GuestWorkspacePath:   "/workspace",
		GuestStateRoot:       "/data/state",
		GuestHomePath:        "/root",
		JupyterProxyBasePath: "/agent-compose/session",
		SandboxStartTimeout:  2 * time.Second,
	}
	store, err := sandboxstore.NewWithConfig(config)
	if err != nil {
		t.Fatalf("NewWithConfig returned error: %v", err)
	}
	session, err := store.CreateSandbox(ctx, "agent session", "", driverpkg.RuntimeDriverBoxlite, "guest:latest", "", domain.SandboxTypeManual, nil, nil, nil)
	if err != nil {
		t.Fatalf("CreateSession returned error: %v", err)
	}
	session.Summary.VMStatus = domain.VMStatusRunning
	if err := store.UpdateSandbox(ctx, session); err != nil {
		t.Fatalf("UpdateSession returned error: %v", err)
	}
	runtime := &fakeAgentRuntime{}
	runner := NewAgentRunner(AgentRunnerDeps{
		Config:   config,
		Store:    store,
		ConfigDB: nil,
		Agents: fakeAgentDefinitionStore{agent: domain.AgentDefinition{
			ID:       "agent-1",
			Provider: "opencode",
			Model:    "openai/qwen3-coder-plus",
		}},
		Runtimes: fakeRuntimeProvider{runtime: runtime},
	})

	if _, _, err := runner.ExecuteAgentRun(ctx, AgentRunRequest{
		Session:           session,
		Agent:             "opencode",
		AgentDefinitionID: "agent-1",
		Model:             "",
		RunID:             "",
		Message:           "hello",
		OutputSchemaJSON:  "",
	}, nil); err != nil {
		t.Fatalf("ExecuteAgentRun returned error: %v", err)
	}
	if len(runtime.specs) != 1 {
		t.Fatalf("runtime specs = %#v", runtime.specs)
	}
	if !strings.Contains(runtime.specs[0].Args[1], " --model 'openai/qwen3-coder-plus'") {
		t.Fatalf("runtime command missing definition model: %s", runtime.specs[0].Args[1])
	}
}

func TestAgentRunnerExecuteAgentRunUsesResolvedOpenCodeFacadeModel(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	config := &appconfig.Config{
		DataRoot:             root,
		DbAddr:               filepath.Join(root, "data.db"),
		SandboxRoot:          filepath.Join(root, "sandboxes"),
		RuntimeDriver:        driverpkg.RuntimeDriverBoxlite,
		DefaultImage:         "guest:latest",
		GuestWorkspacePath:   "/workspace",
		GuestStateRoot:       "/data/state",
		GuestHomePath:        "/root",
		RuntimeBaseURL:       "http://agent-compose.test:7410",
		JupyterProxyBasePath: "/agent-compose/session",
		SandboxStartTimeout:  2 * time.Second,
	}
	configDB, store, err := testutil.OpenStores(t, config)
	if err != nil {
		t.Fatalf("OpenStores returned error: %v", err)
	}
	baseURL := "https://gateway.example.test/api/openai"
	protocol := llms.APIProtocolChatCompletions
	apiKey := "catalog-key"
	if err := configDB.ApplyModelCatalog(ctx, llms.ModelCatalog{
		Default: llms.CatalogDefault("baizhi/deepseek-v4-flash"),
		Providers: map[string]llms.CatalogProvider{
			"baizhi": {
				BaseURL:  &baseURL,
				Protocol: &protocol,
				APIKey:   &apiKey,
				Models:   []llms.CatalogModel{{ID: "deepseek-v4-flash"}},
			},
		},
	}); err != nil {
		t.Fatalf("ApplyModelCatalog returned error: %v", err)
	}
	session, err := store.CreateSandbox(ctx, "agent session", "", driverpkg.RuntimeDriverBoxlite, "guest:latest", "", domain.SandboxTypeManual, nil, nil, nil)
	if err != nil {
		t.Fatalf("CreateSandbox returned error: %v", err)
	}
	session.Summary.VMStatus = domain.VMStatusRunning
	if err := store.UpdateSandbox(ctx, session); err != nil {
		t.Fatalf("UpdateSandbox returned error: %v", err)
	}
	runtime := &fakeAgentRuntime{}
	runner := NewAgentRunner(AgentRunnerDeps{
		Config:   config,
		Store:    store,
		ConfigDB: configDB,
		Agents:   nil,
		Runtimes: fakeRuntimeProvider{runtime: runtime},
	})

	if _, _, err := runner.ExecuteAgentRun(ctx, AgentRunRequest{
		Session:           session,
		Agent:             "opencode",
		AgentDefinitionID: "",
		Model:             "deepseek-v4-flash",
		RunID:             "run-1",
		Message:           "hello",
		OutputSchemaJSON:  "",
	}, nil); err != nil {
		t.Fatalf("ExecuteAgentRun returned error: %v", err)
	}
	if len(runtime.specs) != 1 {
		t.Fatalf("runtime specs = %#v", runtime.specs)
	}
	command := runtime.specs[0].Args[1]
	if !strings.Contains(command, " --model 'agent-compose/deepseek-v4-flash'") {
		t.Fatalf("runtime command missing resolved facade model: %s", command)
	}
	if strings.Contains(command, " --model 'baizhi/deepseek-v4-flash'") {
		t.Fatalf("runtime command contains unresolved catalog model: %s", command)
	}
}

func TestAgentRunnerExecuteAgentRunContinuesWhenDefinitionLookupFails(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	config := &appconfig.Config{
		DataRoot:             root,
		SandboxRoot:          filepath.Join(root, "sandboxes"),
		RuntimeDriver:        driverpkg.RuntimeDriverBoxlite,
		DefaultImage:         "guest:latest",
		GuestWorkspacePath:   "/workspace",
		GuestStateRoot:       "/data/state",
		GuestHomePath:        "/root",
		JupyterProxyBasePath: "/agent-compose/session",
		SandboxStartTimeout:  2 * time.Second,
	}
	store, err := sandboxstore.NewWithConfig(config)
	if err != nil {
		t.Fatalf("NewWithConfig returned error: %v", err)
	}
	session, err := store.CreateSandbox(ctx, "agent session", "", driverpkg.RuntimeDriverBoxlite, "guest:latest", "", domain.SandboxTypeManual, nil, nil, nil)
	if err != nil {
		t.Fatalf("CreateSession returned error: %v", err)
	}
	session.Summary.VMStatus = domain.VMStatusRunning
	if err := store.UpdateSandbox(ctx, session); err != nil {
		t.Fatalf("UpdateSession returned error: %v", err)
	}
	runtime := &fakeAgentRuntime{}
	runner := NewAgentRunner(AgentRunnerDeps{
		Config:   config,
		Store:    store,
		ConfigDB: nil,
		Agents:   fakeAgentDefinitionStore{err: errors.New("store unavailable")},
		Runtimes: fakeRuntimeProvider{runtime: runtime},
	})

	result, parsed, err := runner.ExecuteAgentRun(ctx, AgentRunRequest{
		Session:           session,
		Agent:             "codex",
		AgentDefinitionID: "agent-1",
		Model:             "",
		RunID:             "",
		Message:           "hello",
		OutputSchemaJSON:  "",
	}, nil)
	if err != nil {
		t.Fatalf("ExecuteAgentRun returned error: %v", err)
	}
	if !result.Success || !parsed.Success || parsed.FinalText != "done" {
		t.Fatalf("result = %#v parsed = %#v", result, parsed)
	}
	if len(runtime.specs) != 1 {
		t.Fatalf("runtime specs = %#v", runtime.specs)
	}
	contentBytes, err := os.ReadFile(execution.HostAgentSystemPromptPath(session))
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		t.Fatalf("ReadFile(system prompt) returned error: %v", err)
	}
	if string(contentBytes) != "" {
		t.Fatalf("system prompt = %q, want empty", string(contentBytes))
	}
}

func TestAgentSkillEnvReturnsScopedMap(t *testing.T) {
	env := agentSkillEnv([]domain.SandboxEnvVar{{Name: "GIT_TOKEN", Value: "agent-token"}})
	if env["GIT_TOKEN"] != "agent-token" {
		t.Fatalf("agentSkillEnv = %#v", env)
	}
	empty := agentSkillEnv(nil)
	if empty == nil {
		t.Fatalf("agentSkillEnv(nil) returned nil")
	}
}

func TestAgentRunnerResolveAgentSystemPromptBranches(t *testing.T) {
	ctx := context.Background()
	session := &domain.Sandbox{Summary: domain.SandboxSummary{Tags: []domain.SandboxTag{
		{Name: domain.AgentSandboxTagID, Value: "agent-tagged"},
		{Name: domain.AgentSandboxTagSource, Value: domain.AgentSandboxTagSourceVal},
	}}}
	runner := NewAgentRunner(AgentRunnerDeps{
		Config:   nil,
		Store:    nil,
		ConfigDB: nil,
		Agents:   fakeAgentDefinitionStore{agent: domain.AgentDefinition{SystemPrompt: "  tagged prompt  "}},
		Runtimes: nil,
	})
	if prompt, err := runner.ResolveAgentSystemPrompt(ctx, session, ""); err != nil || prompt != "tagged prompt" {
		t.Fatalf("tagged prompt = %q err=%v", prompt, err)
	}
	runner.agents = fakeAgentDefinitionStore{err: errors.New("store unavailable")}
	if prompt, err := runner.ResolveAgentSystemPrompt(ctx, session, "agent-tagged"); err != nil || prompt != "" {
		t.Fatalf("store error prompt = %q err=%v", prompt, err)
	}
	if prompt, err := (*AgentRunner)(nil).ResolveAgentSystemPrompt(ctx, session, "agent-tagged"); err != nil || prompt != "" {
		t.Fatalf("nil runner prompt = %q err=%v", prompt, err)
	}
	if prompt, err := NewAgentRunner(AgentRunnerDeps{
		Config:   nil,
		Store:    nil,
		ConfigDB: nil,
		Agents:   nil,
		Runtimes: nil,
	}).ResolveAgentSystemPrompt(ctx, session, "agent-tagged"); err != nil || prompt != "" {
		t.Fatalf("nil store prompt = %q err=%v", prompt, err)
	}
	if prompt, err := runner.ResolveAgentSystemPrompt(ctx, nil, "agent-tagged"); err != nil || prompt != "" {
		t.Fatalf("nil session prompt = %q err=%v", prompt, err)
	}
	untagged := &domain.Sandbox{Summary: domain.SandboxSummary{Tags: []domain.SandboxTag{{Name: domain.AgentSandboxTagID, Value: "agent-tagged"}}}}
	if prompt, err := runner.ResolveAgentSystemPrompt(ctx, untagged, ""); err != nil || prompt != "" {
		t.Fatalf("untagged prompt = %q err=%v", prompt, err)
	}
}

func TestAgentRunnerPrepareManagedMCPConfigForProviders(t *testing.T) {
	t.Run("codex writes state and native config", func(t *testing.T) {
		root := t.TempDir()
		session := &domain.Sandbox{Summary: domain.SandboxSummary{WorkspacePath: filepath.Join(root, "workspace")}}
		payload, err := json.Marshal(map[string]any{
			"mcp_servers": map[string]any{
				"filesystem": map[string]any{"type": "local", "command": "npx", "args": []string{"-y", "server"}},
				"docs":       map[string]any{"type": "remote", "transport": "http", "url": "https://docs.example/mcp"},
			},
		})
		if err != nil {
			t.Fatalf("Marshal returned error: %v", err)
		}
		definition := &domain.AgentDefinition{ConfigJSON: string(payload)}
		if err := (&AgentRunner{}).prepareAgentMCPConfig(context.Background(), session, "codex", definition); err != nil {
			t.Fatalf("prepareAgentMCPConfig returned error: %v", err)
		}
		stateConfig, err := os.ReadFile(execution.HostAgentMCPConfigPath(session))
		if err != nil || !strings.Contains(string(stateConfig), `"filesystem"`) {
			t.Fatalf("state mcp config=%q err=%v", string(stateConfig), err)
		}
		codexConfig, err := os.ReadFile(filepath.Join(execution.HostSandboxHome(session), ".codex", "config.toml"))
		if err != nil || !strings.Contains(string(codexConfig), `[mcp_servers.filesystem]`) {
			t.Fatalf("codex mcp config=%q err=%v", string(codexConfig), err)
		}
	})

	t.Run("opencode writes state and native config", func(t *testing.T) {
		root := t.TempDir()
		session := &domain.Sandbox{Summary: domain.SandboxSummary{WorkspacePath: filepath.Join(root, "workspace")}}
		payload, err := json.Marshal(map[string]any{
			"mcp_servers": map[string]any{
				"filesystem": map[string]any{"type": "local", "command": "npx", "args": []string{"-y", "server"}, "env": map[string]any{"TOKEN": map[string]any{"value": "secret"}}},
			},
		})
		if err != nil {
			t.Fatalf("Marshal returned error: %v", err)
		}
		definition := &domain.AgentDefinition{ConfigJSON: string(payload)}
		if err := (&AgentRunner{}).prepareAgentMCPConfig(context.Background(), session, "opencode", definition); err != nil {
			t.Fatalf("prepareAgentMCPConfig returned error: %v", err)
		}
		openCodeConfig, err := os.ReadFile(filepath.Join(execution.HostSandboxHome(session), ".config", "opencode", "opencode.json"))
		if err != nil || !strings.Contains(string(openCodeConfig), `"mcp"`) || !strings.Contains(string(openCodeConfig), `"filesystem"`) {
			t.Fatalf("opencode mcp config=%q err=%v", string(openCodeConfig), err)
		}
	})

	t.Run("claude writes only unified state config", func(t *testing.T) {
		root := t.TempDir()
		session := &domain.Sandbox{Summary: domain.SandboxSummary{WorkspacePath: filepath.Join(root, "workspace")}}
		payload, err := json.Marshal(map[string]any{
			"mcp_servers": map[string]any{
				"docs": map[string]any{"type": "remote", "transport": "sse", "url": "https://docs.example/sse"},
			},
		})
		if err != nil {
			t.Fatalf("Marshal returned error: %v", err)
		}
		definition := &domain.AgentDefinition{ConfigJSON: string(payload)}
		if err := (&AgentRunner{}).prepareAgentMCPConfig(context.Background(), session, "claude", definition); err != nil {
			t.Fatalf("prepareAgentMCPConfig returned error: %v", err)
		}
		if _, err := os.Stat(execution.HostAgentMCPConfigPath(session)); err != nil {
			t.Fatalf("expected state mcp config, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(execution.HostSandboxHome(session), ".codex", "config.toml")); !os.IsNotExist(err) {
			t.Fatalf("unexpected codex config stat err=%v", err)
		}
	})

	t.Run("dsh writes only unified state config", func(t *testing.T) {
		root := t.TempDir()
		session := &domain.Sandbox{Summary: domain.SandboxSummary{WorkspacePath: filepath.Join(root, "workspace")}}
		payload, err := json.Marshal(map[string]any{
			"mcp_servers": map[string]any{
				"filesystem": map[string]any{"type": "local", "command": "npx", "args": []string{"-y", "server"}},
			},
		})
		if err != nil {
			t.Fatalf("Marshal returned error: %v", err)
		}
		definition := &domain.AgentDefinition{ConfigJSON: string(payload)}
		if err := (&AgentRunner{}).prepareAgentMCPConfig(context.Background(), session, "dsh", definition); err != nil {
			t.Fatalf("prepareAgentMCPConfig returned error: %v", err)
		}
		stateConfig, err := os.ReadFile(execution.HostAgentMCPConfigPath(session))
		if err != nil || !strings.Contains(string(stateConfig), `"filesystem"`) {
			t.Fatalf("state mcp config=%q err=%v", string(stateConfig), err)
		}
		if _, err := os.Stat(filepath.Join(execution.HostSandboxHome(session), ".codex", "config.toml")); !os.IsNotExist(err) {
			t.Fatalf("unexpected codex config stat err=%v", err)
		}
	})

	t.Run("missing agent clears stale provider config", func(t *testing.T) {
		root := t.TempDir()
		session := &domain.Sandbox{Summary: domain.SandboxSummary{WorkspacePath: filepath.Join(root, "workspace")}}
		if err := os.MkdirAll(filepath.Join(execution.HostSandboxHome(session), ".codex"), 0o755); err != nil {
			t.Fatalf("MkdirAll returned error: %v", err)
		}
		_ = os.WriteFile(execution.HostAgentMCPConfigPath(session), []byte(`{"mcp_servers":{"old":{}}}`), 0o644)
		if err := os.WriteFile(filepath.Join(execution.HostSandboxHome(session), ".codex", "config.toml"), []byte("# agent-compose managed mcp start\n[mcp_servers.old]\ncommand = \"old\"\n# agent-compose managed mcp end\n"), 0o644); err != nil {
			t.Fatalf("WriteFile returned error: %v", err)
		}
		if err := (&AgentRunner{}).prepareAgentMCPConfig(context.Background(), session, "codex", nil); err != nil {
			t.Fatalf("prepareAgentMCPConfig returned error: %v", err)
		}
		if _, err := os.Stat(execution.HostAgentMCPConfigPath(session)); !os.IsNotExist(err) {
			t.Fatalf("expected state mcp config removed, err=%v", err)
		}
		data, err := os.ReadFile(filepath.Join(execution.HostSandboxHome(session), ".codex", "config.toml"))
		if os.IsNotExist(err) {
			return
		}
		if err != nil {
			t.Fatalf("ReadFile returned error: %v", err)
		}
		if strings.Contains(string(data), "mcp_servers.old") {
			t.Fatalf("stale codex config not cleared: %q", string(data))
		}
	})
}

// An older guest image reads the provider-specific variables of the startup
// compatibility facade, not the generic LLM_* contract. Those variables are
// published into the sandbox environment, which is where an image that reads
// them at startup finds them, and every model name among them must be the model
// the delivered facade token authorizes.
//
// The startup facade publishes its variables before the selected agent's own
// configuration, so a name the managed dialect writer does not write keeps the
// startup facade's value. A daemon LLM_MODEL that the catalog does not resolve
// is the case that separates the two.
func TestAgentRunnerPublishesProviderAliasesAuthorizedByTheFacadeToken(t *testing.T) {
	tests := []struct {
		name           string
		agent          string
		legacyLLMModel string
		seedCatalog    bool
		globalEnv      []domain.SandboxEnvVar
		wantKeys       []string
		absentKeys     []string
		tokenKey       string
		endpointKey    string
		routeSuffix    string
		modelKeys      []string
		wantModel      string
	}{
		{
			// The reported failure: a legacy Claude image on a sandbox whose only
			// credential is the persisted global environment. No connection is
			// configured, so the daemon cannot manage the run and the startup
			// facade is the whole facade.
			name:  "unmanaged Claude publishes the global provider variables",
			agent: "claude",
			globalEnv: []domain.SandboxEnvVar{
				{Name: "ANTHROPIC_API_KEY", Value: "global-anthropic-secret", Secret: true},
				{Name: "ANTHROPIC_BASE_URL", Value: "https://anthropic.request.test"},
				{Name: "ANTHROPIC_MODEL", Value: "claude-global"},
			},
			wantKeys:    []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL", "CLAUDE_MODEL"},
			absentKeys:  []string{"OPENAI_API_KEY", "OPENAI_BASE_URL", "CODEX_MODEL", "OPENAI_MODEL"},
			tokenKey:    "ANTHROPIC_API_KEY",
			endpointKey: "ANTHROPIC_BASE_URL",
			routeSuffix: "/llm/anthropic",
			modelKeys:   []string{"ANTHROPIC_MODEL", "CLAUDE_MODEL"},
			wantModel:   "claude-global",
		},
		{
			// The catalog default wins over the Anthropic binding and the Claude
			// dialect is served by converting to it, so the legacy Anthropic
			// variables name the OpenAI model the token authorizes. The OpenAI
			// aliases stay too: they come from the startup facade, which serves
			// an image whose entrypoint reads them.
			name: "managed Claude publishes the catalog provider variables", agent: "claude", seedCatalog: true,
			wantKeys:    []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL", "CLAUDE_MODEL"},
			tokenKey:    "ANTHROPIC_API_KEY",
			endpointKey: "ANTHROPIC_BASE_URL",
			routeSuffix: "/llm/anthropic",
			modelKeys:   []string{"ANTHROPIC_MODEL", "CLAUDE_MODEL"},
			wantModel:   "gpt-agent",
		},
		{
			name:  "managed Codex overrides a daemon model the catalog does not resolve",
			agent: "codex", seedCatalog: true, legacyLLMModel: "gpt-default",
			wantKeys:    []string{"OPENAI_API_KEY", "OPENAI_BASE_URL", "CODEX_MODEL", "OPENAI_MODEL"},
			tokenKey:    "OPENAI_API_KEY",
			endpointKey: "OPENAI_BASE_URL",
			routeSuffix: "/llm/openai/v1",
			modelKeys:   []string{"CODEX_MODEL", "OPENAI_MODEL"},
			wantModel:   "gpt-agent",
		},
		{
			name:  "managed opencode overrides a daemon model the catalog does not resolve",
			agent: "opencode", seedCatalog: true, legacyLLMModel: "gpt-default",
			wantKeys:    []string{"OPENAI_API_KEY", "OPENAI_BASE_URL", "CODEX_MODEL", "OPENAI_MODEL"},
			tokenKey:    "OPENAI_API_KEY",
			endpointKey: "OPENAI_BASE_URL",
			routeSuffix: "/llm/openai/v1",
			modelKeys:   []string{"CODEX_MODEL", "OPENAI_MODEL"},
			wantModel:   "gpt-agent",
		},
		{
			// pi publishes the credential of the family it addresses, so the
			// endpoint and model names of that family must come from this run
			// too rather than from the startup facade.
			name:  "managed pi publishes the family endpoint and model it authorizes",
			agent: "pi", seedCatalog: true, legacyLLMModel: "gpt-default",
			wantKeys:    []string{"OPENAI_API_KEY", "OPENAI_BASE_URL", "CODEX_MODEL", "OPENAI_MODEL"},
			tokenKey:    "OPENAI_API_KEY",
			endpointKey: "OPENAI_BASE_URL",
			routeSuffix: "/llm/openai/v1",
			modelKeys:   []string{"CODEX_MODEL", "OPENAI_MODEL"},
			wantModel:   "gpt-agent",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			config := &appconfig.Config{
				DataRoot:             root,
				DbAddr:               filepath.Join(root, "data.db"),
				SandboxRoot:          filepath.Join(root, "sandboxes"),
				RuntimeDriver:        driverpkg.RuntimeDriverBoxlite,
				DefaultImage:         "guest:latest",
				GuestWorkspacePath:   "/workspace",
				GuestStateRoot:       "/data/state",
				GuestRuntimeRoot:     "/data/runtime",
				GuestHomePath:        "/root",
				RuntimeBaseURL:       "http://agent-compose.test:7410",
				JupyterProxyBasePath: "/agent-compose/session",
				SandboxStartTimeout:  2 * time.Second,
				LLMModel:             tt.legacyLLMModel,
			}
			configDB, store, err := testutil.OpenStores(t, config)
			if err != nil {
				t.Fatalf("OpenStores returned error: %v", err)
			}
			if len(tt.globalEnv) > 0 {
				if _, err := configDB.ReplaceGlobalEnv(ctx, tt.globalEnv); err != nil {
					t.Fatalf("ReplaceGlobalEnv returned error: %v", err)
				}
			}
			if tt.seedCatalog {
				if err := configDB.UpsertDefaultLLMConfig(ctx, llms.Provider{
					ID: "anthropic-primary", Name: "Anthropic", ProviderType: llms.ProviderFamilyAnthropic,
					DefaultWireAPI: llms.APIProtocolMessages, BaseURL: "https://anthropic.upstream.test",
					APIKey: "anthropic-upstream-secret", Scope: llms.ProviderScopeSystem, Weight: 1,
				}, llms.Model{ID: "claude-agent", Name: "claude-agent", Enabled: true, Scope: llms.ProviderScopeSystem}); err != nil {
					t.Fatalf("seed Anthropic provider: %v", err)
				}
				if err := configDB.UpsertDefaultLLMConfig(ctx, llms.Provider{
					ID: "openai-primary", Name: "OpenAI", ProviderType: llms.ProviderFamilyOpenAI,
					DefaultWireAPI: llms.APIProtocolResponses, BaseURL: "https://openai.upstream.test/v1",
					APIKey: "openai-upstream-secret", Scope: llms.ProviderScopeSystem, Weight: 2,
				}, llms.Model{ID: "gpt-agent", Name: "gpt-agent", Enabled: true, DefaultModel: true, Scope: llms.ProviderScopeSystem}); err != nil {
					t.Fatalf("seed OpenAI provider: %v", err)
				}
			}
			session, err := store.CreateSandbox(ctx, "provider aliases", "", driverpkg.RuntimeDriverBoxlite, "guest:latest", "", domain.SandboxTypeManual, nil, nil, []domain.SandboxTag{
				{Name: domain.AgentSandboxTagSource, Value: domain.AgentSandboxTagSourceVal},
				{Name: domain.AgentSandboxTagProvider, Value: tt.agent},
				{Name: domain.AgentSandboxTagID, Value: "agent-aliases"},
			})
			if err != nil {
				t.Fatalf("CreateSandbox returned error: %v", err)
			}
			if err := store.SaveVMState(session.Summary.ID, domain.VMState{Driver: driverpkg.RuntimeDriverDocker, BoxID: "container-aliases"}); err != nil {
				t.Fatalf("SaveVMState returned error: %v", err)
			}
			definition := domain.AgentDefinition{
				ID: "agent-aliases", Enabled: true, Provider: tt.agent, Model: "",
				SystemPrompt: "aliases", ConfigJSON: "{}",
			}
			runner := NewAgentRunner(AgentRunnerDeps{
				Config: config, Store: store, ConfigDB: configDB,
				Agents: fakeAgentDefinitionStore{agent: definition},
				// pi republishes its model catalog into a reused guest, which
				// resolves the session runtime before the environment is built.
				Runtimes: fakeRuntimeProvider{runtime: &fakeAgentRuntime{}},
			})

			if err := runner.PrepareSandboxAgentEnvironmentFromTags(ctx, session); err != nil {
				t.Fatalf("PrepareSandboxAgentEnvironmentFromTags returned error: %v", err)
			}
			env := domain.SandboxEnvMap(session.RuntimeEnvItems)
			for _, name := range tt.wantKeys {
				if strings.TrimSpace(env[name]) == "" {
					t.Fatalf("sandbox env[%s] is empty: %#v", name, env)
				}
			}
			for _, name := range tt.absentKeys {
				if value, ok := env[name]; ok {
					t.Fatalf("sandbox env[%s] = %q, want the unselected family to stay absent", name, value)
				}
			}
			for _, secret := range []string{"anthropic-upstream-secret", "openai-upstream-secret", "global-anthropic-secret"} {
				for name, value := range env {
					if strings.Contains(value, secret) {
						t.Fatalf("sandbox env[%s] carries the upstream credential", name)
					}
				}
			}
			token, err := configDB.GetLLMFacadeToken(ctx, env[tt.tokenKey])
			if err != nil {
				t.Fatalf("GetLLMFacadeToken returned error: %v", err)
			}
			// An alias must publish the model this run resolved, which is the
			// model its token records. The facade no longer refuses a name that
			// token does not record — it forwards it — so the check below is an
			// invariant on what the daemon publishes, not on what the facade
			// accepts. A startup facade token records no model on purpose: the
			// image decides which one to send, so there the alias is advice
			// rather than a constraint.
			for _, name := range tt.modelKeys {
				if env[name] != tt.wantModel {
					t.Fatalf("sandbox env[%s] = %q, want %q", name, env[name], tt.wantModel)
				}
				if token.Model != "" && env[name] != token.Model {
					t.Fatalf("sandbox env[%s] = %q, but the facade token authorizes %q", name, env[name], token.Model)
				}
			}
			// The endpoint names the family route the credential is presented
			// at, so it must belong to the same family as the credential.
			if endpoint := env[tt.endpointKey]; !strings.HasSuffix(endpoint, tt.routeSuffix) {
				t.Fatalf("sandbox env[%s] = %q, want a route ending in %q", tt.endpointKey, endpoint, tt.routeSuffix)
			}
		})
	}
}
