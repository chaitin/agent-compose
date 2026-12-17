package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/llms"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	"github.com/chaitin/agent-compose/pkg/storage/configstore"
	storagesqlite "github.com/chaitin/agent-compose/pkg/storage/sqlite"
)

func TestSchedulerLLMUsesAgentDeclaredUpstream(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, path, authHeader, authValue, response string
		agentOverride                                         bool
	}{
		{"project gateway", "responses", "/v1/responses", "Authorization", "Bearer test-key", `{"id":"r1","status":"completed","output_text":"ok"}`, false},
		{"agent overrides project gateway", "anthropic_messages", "/v1/messages", "x-api-key", "test-key", `{"id":"r1","content":[{"type":"text","text":"ok"}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, runner := newSchedulerLLMTestRunner(t)
			// A daemon-wide connection is available, but must never see this call,
			// even when the explicit model also matches the catalog.
			fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Error("declared connection unexpectedly fell back to the catalog")
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer fallback.Close()
			const projectModel = "provider/project-model"
			modelOverride, wantModel := "", projectModel
			if tc.agentOverride {
				modelOverride = "provider/model-override"
				wantModel = modelOverride
			}
			seedSchedulerLLMConnection(t, store, "global", fallback.URL, "responses", wantModel)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Model string `json:"model"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body.Model != wantModel || r.URL.Path != tc.path || r.Header.Get(tc.authHeader) != tc.authValue {
					t.Errorf("unexpected request path=%q model=%q auth header matches=%t", r.URL.Path, body.Model, r.Header.Get(tc.authHeader) == tc.authValue)
				}
				_, _ = io.WriteString(w, tc.response)
			}))
			defer server.Close()
			projectEnv := []domain.SandboxEnvVar{
				{Name: "LLM_API_ENDPOINT", Value: server.URL + "/v1"}, {Name: "LLM_API_PROTOCOL", Value: tc.protocol},
				{Name: "LLM_API_KEY", Value: "test-key", Secret: true}, {Name: "LLM_MODEL", Value: projectModel},
			}
			var agentEnv []domain.SandboxEnvVar
			if tc.agentOverride {
				agentEnv = []domain.SandboxEnvVar{projectEnv[0], projectEnv[2], {Name: "LLM_MODEL", Value: "provider/agent-model"}}
				projectEnv[0].Value = fallback.URL + "/v1"
				projectEnv[2].Value = "project-key"
			}
			scheduler := createNativeTestScheduler(t, ctx, store, domain.Scheduler{
				Summary: domain.SchedulerSummary{ID: "scheduler", DefaultAgent: "claude", Enabled: true},
				Script:  "scheduler.llm('hello')", ProjectEnvItems: projectEnv, EnvItems: agentEnv,
			})
			if len(scheduler.EnvItems) != len(agentEnv) {
				t.Fatalf("project variables leaked into sandbox environment")
			}
			host := schedulers.NewRuntimeHost(schedulers.RunHostDependencies{LLM: runner}, scheduler,
				schedulers.RuntimeExecutionContext{}, schedulers.TriggerEventMetadata{})
			result, err := host.LLM(ctx, "hello", domain.SchedulerLLMRequest{Model: modelOverride})
			if err != nil || result.Text != "ok" || result.Model != wantModel {
				t.Fatalf("result = %+v, err = %v", result, err)
			}
			providers, err := store.ListEnabledLLMProviders(ctx)
			if err != nil || len(providers) != 1 || providers[0].ID != "global" {
				t.Fatalf("scheduler persisted its temporary connection: count=%d, err=%v", len(providers), err)
			}
		})
	}
}

func TestSchedulerLLMUsesAgentCatalogProtocolPreference(t *testing.T) {
	store, runner := newSchedulerLLMTestRunner(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/responses":
			_, _ = io.WriteString(w, `{"output_text":"responses"}`)
		case "/v1/messages":
			_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"messages"}]}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	seedSchedulerLLMConnection(t, store, "responses", upstream.URL, "responses", "shared")
	seedSchedulerLLMConnection(t, store, "messages", upstream.URL, "anthropic_messages", "shared")
	ctx := context.Background()
	got, err := runner.Generate(ctx, schedulers.HostLLMGenerateRequest{Prompt: "hello", Model: "shared", AgentKind: "claude"})
	if err != nil || got.Text != "messages" {
		t.Fatalf("Scheduler result = %+v, err = %v", got, err)
	}
	direct, err := runner.Client.Generate(ctx, "hello", "shared", "")
	if err != nil || direct.Text != "responses" {
		t.Fatalf("daemon Generate result = %+v, err = %v", direct, err)
	}
}

func TestSchedulerLLMUsesCatalogForUnmanagedCredential(t *testing.T) {
	store, runner := newSchedulerLLMTestRunner(t)
	request := schedulers.HostLLMGenerateRequest{
		Prompt: "hello", Model: "catalog-model", AgentKind: "codex",
		EnvItems: []domain.SandboxEnvVar{{Name: "AZURE_OPENAI_API_KEY", Value: "unmanaged-key", Secret: true}},
	}
	ctx := context.Background()
	if _, err := runner.Generate(ctx, request); !errors.Is(err, llms.ErrNoConnection) {
		t.Fatalf("expected the catalog configuration error, got %v", err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer catalog-key" {
			t.Error("expected the catalog credential")
		}
		_, _ = io.WriteString(w, `{"output_text":"from catalog"}`)
	}))
	defer upstream.Close()
	seedSchedulerLLMConnection(t, store, "catalog", upstream.URL, "responses", request.Model)
	got, err := runner.Generate(ctx, request)
	if err != nil || got.Text != "from catalog" {
		t.Fatalf("catalog fallback result = %+v, err = %v", got, err)
	}
}

func TestSchedulerLLMDoesNotRetryRejectedModelOnAnotherConnection(t *testing.T) {
	store, runner := newSchedulerLLMTestRunner(t)
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("a rejected model must not be retried against the catalog")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer fallback.Close()
	seedSchedulerLLMConnection(t, store, "global", fallback.URL, "responses", "other-model")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"model is disabled"}}`)
	}))
	defer upstream.Close()
	env := []domain.SandboxEnvVar{{Name: "LLM_API_ENDPOINT", Value: upstream.URL + "/v1"}, {Name: "LLM_API_KEY", Value: "test-key", Secret: true}}
	_, err := runner.Generate(context.Background(), schedulers.HostLLMGenerateRequest{Prompt: "hello", Model: "other-model", AgentKind: "codex", EnvItems: env})
	if err == nil || !strings.Contains(err.Error(), "model is disabled") {
		t.Fatalf("expected upstream rejection, got %v", err)
	}
}

func newSchedulerLLMTestRunner(t *testing.T) (*configstore.ConfigStore, SchedulerHostLLMRunner) {
	t.Helper()
	db, err := storagesqlite.Open(":memory:", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	store := configstore.FromDB(db.DB())
	return store, SchedulerHostLLMRunner{Client: NewLLMClient(&appconfig.Config{LLMTimeout: 5 * time.Second}, store)}
}

func seedSchedulerLLMConnection(t *testing.T, store *configstore.ConfigStore, id, baseURL, protocol, model string) {
	t.Helper()
	key := "catalog-key"
	_, err := store.CreateLLMProvider(context.Background(), llms.ProviderReplacement{
		ID: id, BaseURL: baseURL + "/v1", Protocol: protocol, APIKey: &key, Models: &[]llms.ModelSpec{{ID: model}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSchedulerLLMDoesNotForwardDeclaredCredentialAcrossRedirect(t *testing.T) {
	_, runner := newSchedulerLLMTestRunner(t)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("Scheduler followed a redirect from a declared connection")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer other.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer upstream.Close()
	_, err := runner.Generate(context.Background(), schedulers.HostLLMGenerateRequest{
		Prompt: "hello", Model: "model", AgentKind: "claude",
		EnvItems: []domain.SandboxEnvVar{{Name: "ANTHROPIC_BASE_URL", Value: upstream.URL}, {Name: "ANTHROPIC_API_KEY", Value: "test-key", Secret: true}},
	})
	if err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("expected redirect rejection, got %v", err)
	}
}
