package driver

import (
	"context"
	"errors"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestParseEnvEntry(t *testing.T) {
	tests := []struct {
		input     string
		wantKey   string
		wantValue string
		wantOK    bool
	}{
		{"KEY=VALUE", "KEY", "VALUE", true},
		{"KEY=VAL=UE", "KEY", "VAL=UE", true},
		{"KEY=", "KEY", "", true},
		{"=VALUE", "", "", false},
		{"NODELIM", "", "", false},
		{"  KEY  =  VALUE  ", "KEY", "  VALUE  ", true},
		{"", "", "", false},
	}
	for _, tt := range tests {
		key, value, ok := parseEnvEntry(tt.input)
		if ok != tt.wantOK || key != tt.wantKey || value != tt.wantValue {
			t.Errorf("parseEnvEntry(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tt.input, key, value, ok, tt.wantKey, tt.wantValue, tt.wantOK)
		}
	}
}

func TestSandboxEnvMapKeepsNonLLMSecretEnv(t *testing.T) {
	env := sandboxEnvMap([]SandboxEnvVar{
		{Name: "DATABASE_PASSWORD", Value: "db-secret", Secret: true},
		{Name: "OPENAI_API_KEY", Value: "provider-key", Secret: true},
		{Name: "OPENAI_BASE_URL", Value: "https://upstream.example", Secret: false},
		{Name: "LLM_API_HEADERS", Value: `{"X-Gateway-Token":"long-lived"}`, Secret: true},
	}, []SandboxEnvVar{
		{Name: "OPENAI_API_KEY", Value: "facade-token", Secret: false},
		{Name: "OPENAI_BASE_URL", Value: "http://daemon.test/llm/openai/v1", Secret: false},
	})
	if env["DATABASE_PASSWORD"] != "db-secret" {
		t.Fatalf("DATABASE_PASSWORD = %q, want non-LLM secret env to be preserved", env["DATABASE_PASSWORD"])
	}
	if env["OPENAI_API_KEY"] != "facade-token" {
		t.Fatalf("OPENAI_API_KEY = %q, want managed facade token", env["OPENAI_API_KEY"])
	}
	if env["OPENAI_BASE_URL"] != "http://daemon.test/llm/openai/v1" {
		t.Fatalf("OPENAI_BASE_URL = %q, want the managed facade address", env["OPENAI_BASE_URL"])
	}
	if _, ok := env["LLM_API_HEADERS"]; ok {
		t.Fatal("LLM_API_HEADERS must not be passed to the guest runtime")
	}
}

// TestSandboxEnvMapDropsDeclaredProviderEndpoints pins the half of the denylist
// that is not a credential. A declared upstream address is daemon configuration
// too: the guest is given the facade address, so a surviving declared endpoint
// would point the harness at an upstream its facade token cannot authenticate
// against.
func TestSandboxEnvMapDropsDeclaredProviderEndpoints(t *testing.T) {
	declared := []SandboxEnvVar{
		{Name: "LLM_API_ENDPOINT", Value: "https://upstream.example/v1"},
		{Name: "LLM_API_PROTOCOL", Value: "chat_completions"},
		{Name: "ANTHROPIC_BASE_URL", Value: "https://upstream.example/anthropic"},
		{Name: "ANTHROPIC_API_ENDPOINT", Value: "https://upstream.example/anthropic"},
		{Name: "DEEPSEEK_BASE_URL", Value: "https://upstream.example"},
		{Name: "OPENROUTER_BASE_URL", Value: "https://upstream.example/api"},
	}
	env := sandboxEnvMap(declared, nil)
	for _, item := range declared {
		if _, ok := env[item.Name]; ok {
			t.Errorf("%s reached the guest runtime, but it is daemon-owned provider configuration", item.Name)
		}
	}

	// The managed layer writes the same names, and those values must survive.
	managed := sandboxEnvMap(declared, []SandboxEnvVar{
		{Name: "LLM_API_ENDPOINT", Value: "http://daemon.test/llm/openai/v1"},
		{Name: "LLM_API_PROTOCOL", Value: "responses"},
	})
	if managed["LLM_API_ENDPOINT"] != "http://daemon.test/llm/openai/v1" ||
		managed["LLM_API_PROTOCOL"] != "responses" {
		t.Fatalf("managed facade values were dropped: %#v", managed)
	}
}

// TestLLMProviderCredentialEnvNameCoversEveryVendorAlias pins the driver-side
// denylist itself, including that an address is not a credential and that an
// unrecognized name is not reported as held by the daemon.
//
// This test cannot detect the drift that matters, because it restates the list it
// checks. That guarantee lives on the other side of the dependency edge: pkg/llms
// cannot be imported here, so
// llms.TestDeclaredCredentialNamesAreAllOnTheGuestDenylist walks the recognition
// table and asserts every name it knows is denied below. Adding a vendor alias to
// pkg/llms without adding it here therefore fails in pkg/llms — the package the
// new alias is written in, which is where the author sees it.
func TestLLMProviderCredentialEnvNameCoversEveryVendorAlias(t *testing.T) {
	denied := []string{
		"LLM_API_KEY", "LLM_API_HEADERS",
		"OPENAI_API_KEY", "CODEX_API_KEY",
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN",
		"DEEPSEEK_API_KEY", "OPENROUTER_API_KEY",
		"AZURE_OPENAI_API_KEY",
	}
	for _, name := range denied {
		if !LLMProviderCredentialEnvName(name) {
			t.Errorf("LLMProviderCredentialEnvName(%q) = false, want it denied", name)
		}
		if !LLMProviderEnvName(name) {
			t.Errorf("LLMProviderEnvName(%q) = false, want it denied", name)
		}
	}
	// An address is provider configuration but not a credential: the view keeps
	// showing it, so the two predicates must not agree here.
	if LLMProviderCredentialEnvName("OPENAI_BASE_URL") {
		t.Error("OPENAI_BASE_URL is an address, not a credential")
	}
	if !LLMProviderEnvName("OPENAI_BASE_URL") {
		t.Error("OPENAI_BASE_URL must still be kept off the guest")
	}
	// A name the daemon does not know is passed through, so it must not be
	// reported as credential material the daemon holds.
	// GOOGLE_API_KEY and GEMINI_API_KEY joined this group when the Gemini
	// provider was removed: the daemon no longer recognizes or strips them, so
	// the values really do reach the guest and must not be reported as held.
	for _, name := range []string{"MYCORP_API_KEY", "MYCORP_AUTH_TOKEN", "GOOGLE_API_KEY", "GEMINI_API_KEY", "MODE", ""} {
		if LLMProviderCredentialEnvName(name) {
			t.Errorf("LLMProviderCredentialEnvName(%q) = true, want an unrecognized name left visible", name)
		}
	}
}

// TestSandboxEnvMapTrustAsymmetryIsExplicit pins the two-source contract of
// sandboxEnvMap: a declared credential name is filtered, the same name written
// by the daemon's runtime layer survives. The runtime group carries the facade
// token the guest must present, so filtering it by name would break the very
// isolation the declared-side filter provides.
func TestSandboxEnvMapTrustAsymmetryIsExplicit(t *testing.T) {
	declared := []SandboxEnvVar{
		{Name: "OPENAI_API_KEY", Value: "upstream-key"},
		{Name: "OPENAI_BASE_URL", Value: "https://upstream.example"},
	}
	managed := []SandboxEnvVar{
		{Name: "OPENAI_API_KEY", Value: "facade-token"},
	}
	env := sandboxEnvMap(declared, managed)
	if _, ok := env["OPENAI_BASE_URL"]; ok {
		t.Fatal("a declared provider endpoint must not reach the guest")
	}
	if env["OPENAI_API_KEY"] != "facade-token" {
		t.Fatalf("OPENAI_API_KEY = %q, want the daemon-authored facade token", env["OPENAI_API_KEY"])
	}
}

// TestSandboxEnvMapPassesThroughUnabsorbedCredentials documents the deliberate
// limit of the env filter: a recognized non-LLM credential has no scoped
// endpoint to replace it yet, so dropping it would break the tool without
// isolating anything. It is enumerated by CredentialEnvName and owned by the
// deferred broker instead.
func TestSandboxEnvMapPassesThroughUnabsorbedCredentials(t *testing.T) {
	env := sandboxEnvMap([]SandboxEnvVar{
		{Name: "GITHUB_TOKEN", Value: "plaintext-git-token", Secret: true},
		{Name: "MCP_TOKEN", Value: "plaintext-mcp-token", Secret: true},
	}, nil)
	if env["GITHUB_TOKEN"] != "plaintext-git-token" || env["MCP_TOKEN"] != "plaintext-mcp-token" {
		t.Fatalf("unabsorbed credentials must still be delivered until the broker lands: %#v", env)
	}
	if surface, ok := CredentialEnvName("GITHUB_TOKEN"); !ok || surface.Absorbable {
		t.Fatalf("GITHUB_TOKEN surface = %#v/%v, want a recognized, not-yet-absorbable credential", surface, ok)
	}
}

// TestSandboxEnvMapWithProxyResolvesTheProviderOnce pins the seam a driver's
// creation path uses to obtain the proxy environment: the provider is consulted
// exactly once and its items are merged as runtime-authored values, not filtered
// by name. A driver that reuses a runtime never reaches this call, which is what
// keeps credential issuance to one per runtime creation.
func TestSandboxEnvMapWithProxyResolvesTheProviderOnce(t *testing.T) {
	calls := 0
	sandbox := &Sandbox{
		EnvItems:        []SandboxEnvVar{{Name: "PROJECT_VAR", Value: "declared"}},
		RuntimeEnvItems: []SandboxEnvVar{{Name: "SANDBOX_ID", Value: "sandbox-1"}},
		ProxyEnv: func(context.Context) ([]SandboxEnvVar, error) {
			calls++
			return []SandboxEnvVar{{Name: "HTTPS_PROXY", Value: "http://sandbox-1:credential@host:7410", Secret: true}}, nil
		},
	}
	env, err := sandboxEnvMapWithProxy(context.Background(), sandbox)
	if err != nil {
		t.Fatalf("sandboxEnvMapWithProxy() error = %v", err)
	}
	if calls != 1 {
		t.Fatalf("provider calls = %d, want exactly 1", calls)
	}
	if env["HTTPS_PROXY"] == "" {
		t.Fatalf("environment = %#v, want the resolved proxy", env)
	}
	if env["SANDBOX_ID"] != "sandbox-1" || env["PROJECT_VAR"] != "declared" {
		t.Fatalf("environment = %#v, want the runtime and declared values preserved", env)
	}
}

// TestSandboxEnvMapWithProxyPropagatesAProviderFailure keeps a failed credential
// issuance from producing a sandbox: a caller that cannot resolve the proxy
// environment must see the error rather than a runtime created without it.
func TestSandboxEnvMapWithProxyPropagatesAProviderFailure(t *testing.T) {
	wantErr := errors.New("credential store unavailable")
	sandbox := &Sandbox{
		ProxyEnv: func(context.Context) ([]SandboxEnvVar, error) {
			return nil, wantErr
		},
	}
	_, err := sandboxEnvMapWithProxy(context.Background(), sandbox)
	if !errors.Is(err, wantErr) {
		t.Fatalf("sandboxEnvMapWithProxy() error = %v, want %v", err, wantErr)
	}
}

// TestSandboxEnvMapWithProxyWithoutAProvider pins the undeclared case: a sandbox
// that carries no provider builds exactly the environment it did before the
// create-time seam existed.
func TestSandboxEnvMapWithProxyWithoutAProvider(t *testing.T) {
	sandbox := &Sandbox{EnvItems: []SandboxEnvVar{{Name: "PROJECT_VAR", Value: "declared"}}}
	env, err := sandboxEnvMapWithProxy(context.Background(), sandbox)
	if err != nil {
		t.Fatalf("sandboxEnvMapWithProxy() error = %v", err)
	}
	if len(env) != 1 || env["PROJECT_VAR"] != "declared" {
		t.Fatalf("environment = %#v, want only the declared value", env)
	}
}

func TestSandboxFromModelClonesRuntimeEnvAndPreservesFields(t *testing.T) {
	if SandboxFromModel(nil) != nil {
		t.Fatal("SandboxFromModel(nil) != nil")
	}
	session := &domain.Sandbox{
		Summary:         domain.SandboxSummary{ID: "sandbox-1", Driver: RuntimeDriverDocker, WorkspacePath: "/w"},
		Workspace:       &domain.SandboxWorkspace{Type: "file", ConfigJSON: `{}`},
		EnvItems:        []domain.SandboxEnvVar{{Name: "A", Value: "1", Secret: true}},
		VolumeMounts:    []domain.SandboxVolumeMount{{ID: "m1", Type: "bind", Source: "/s", Target: "/t", HostPath: "/s"}},
		RuntimeEnvItems: make([]domain.SandboxEnvVar, 1, 4),
	}
	session.RuntimeEnvItems[0] = domain.SandboxEnvVar{Name: "R", Value: "1"}

	wrapped := SandboxFromModel(session)
	wrapped.RuntimeEnvItems = append(wrapped.RuntimeEnvItems, SandboxEnvVar{Name: "INJECTED", Value: "2"})

	if wrapped.Summary.ID != "sandbox-1" || wrapped.Workspace != session.Workspace || len(wrapped.VolumeMounts) != 1 {
		t.Fatalf("SandboxFromModel() = %#v", wrapped)
	}
	if len(session.RuntimeEnvItems) != 1 || session.RuntimeEnvItems[0].Name != "R" {
		t.Fatalf("caller RuntimeEnvItems mutated: %#v", session.RuntimeEnvItems)
	}
	if len(wrapped.RuntimeEnvItems) != 2 || wrapped.RuntimeEnvItems[1].Name != "INJECTED" {
		t.Fatalf("wrapped RuntimeEnvItems = %#v", wrapped.RuntimeEnvItems)
	}
}

func TestExecResultDomainStripsSecurityFacts(t *testing.T) {
	result := ExecResult{
		ExitCode:      2,
		Stdout:        "out",
		Stderr:        "err",
		Output:        "outerr",
		Success:       false,
		SecurityFacts: ExecSecurityFacts{SeccompUnavailable: 1},
	}
	want := domain.ExecResult{ExitCode: 2, Stdout: "out", Stderr: "err", Output: "outerr", Success: false}
	if got := result.Domain(); got != want {
		t.Fatalf("ExecResult.Domain() = %#v, want %#v", got, want)
	}
}
