package execution

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestAgentEntrypointFromDefinition(t *testing.T) {
	t.Run("nil definition", func(t *testing.T) {
		got, err := AgentEntrypointFromDefinition(nil)
		if err != nil || got != nil {
			t.Fatalf("got (%+v, %v), want (nil, nil)", got, err)
		}
	})
	t.Run("no entrypoint configured", func(t *testing.T) {
		got, err := AgentEntrypointFromDefinition(&domain.AgentDefinition{ConfigJSON: `{}`})
		if err != nil || got != nil {
			t.Fatalf("got (%+v, %v), want (nil, nil)", got, err)
		}
	})
	t.Run("valid entrypoint", func(t *testing.T) {
		got, err := AgentEntrypointFromDefinition(&domain.AgentDefinition{
			ConfigJSON: `{"entrypoint":{"command":["node","/opt/router.mjs"],"cwd":"/opt"}}`,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := &AgentEntrypointSpec{Command: []string{"node", "/opt/router.mjs"}, Cwd: "/opt"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
	t.Run("empty command rejected", func(t *testing.T) {
		if _, err := AgentEntrypointFromDefinition(&domain.AgentDefinition{
			ConfigJSON: `{"entrypoint":{"command":[]}}`,
		}); err == nil {
			t.Fatal("expected error for empty command")
		}
	})
	t.Run("malformed config json", func(t *testing.T) {
		if _, err := AgentEntrypointFromDefinition(&domain.AgentDefinition{
			ConfigJSON: `{bad json`,
		}); err == nil {
			t.Fatal("expected error for malformed config json")
		}
	})
}

func TestAgentEntrypointConfigDigestDeterministic(t *testing.T) {
	a := &AgentEntrypointSpec{Command: []string{"node", "/opt/a.mjs"}, Cwd: "/opt"}
	b := &AgentEntrypointSpec{Command: []string{"node", "/opt/a.mjs"}, Cwd: "/opt"}
	c := &AgentEntrypointSpec{Command: []string{"node", "/opt/b.mjs"}, Cwd: "/opt"}

	if a.ConfigDigest() == "" {
		t.Fatal("ConfigDigest() returned empty string")
	}
	if a.ConfigDigest() != b.ConfigDigest() {
		t.Fatalf("identical specs produced different digests: %q vs %q", a.ConfigDigest(), b.ConfigDigest())
	}
	if a.ConfigDigest() == c.ConfigDigest() {
		t.Fatalf("different specs produced identical digests: %q", a.ConfigDigest())
	}
}

func TestWriteAgentEntrypointRequestFile(t *testing.T) {
	dir := t.TempDir()
	cfg := &appconfig.Config{GuestStateRoot: "/state"}
	session := &domain.Sandbox{
		Summary: domain.SandboxSummary{ID: "sb-1", WorkspacePath: filepath.Join(dir, "workspace")},
	}
	reqCtx := AgentEntrypointContext{
		RunID:           "run-1",
		Source:          "manual",
		ProjectID:       "proj-1",
		ProjectRevision: 3,
		AgentName:       "router",
		EffectiveConfig: &AgentEntrypointEffectiveConfig{
			Provider: "codex",
			Model:    "gpt-5",
			Skills:   []string{"review"},
		},
	}
	files := []ResolvedFile{
		{Name: "report.pdf", GuestPath: "/workspace/.agent-compose/uploads/run-1/turn-1/report.pdf", MediaType: "application/pdf", SizeBytes: 42},
	}

	var syncedGuestPath string
	guestPath, err := WriteAgentEntrypointRequestFile(t.Context(), cfg, session, EntrypointInput{Context: reqCtx, Prompt: "deploy release", Files: files}, func(_ context.Context, path string, content []byte) error {
		syncedGuestPath = path
		if len(content) == 0 {
			t.Fatal("synced content was empty")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WriteAgentEntrypointRequestFile() error = %v", err)
	}
	wantGuestPath := "/state/runs/run-1/entrypoint-request.json"
	if guestPath != wantGuestPath {
		t.Fatalf("guestPath = %q, want %q", guestPath, wantGuestPath)
	}
	if syncedGuestPath != wantGuestPath {
		t.Fatalf("syncedGuestPath = %q, want %q", syncedGuestPath, wantGuestPath)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "state", "runs", "run-1", "entrypoint-request.json"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var decoded EntrypointInput
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	want := EntrypointInput{
		Context: reqCtx,
		Prompt:  "deploy release",
		Files:   files,
	}
	if !reflect.DeepEqual(decoded, want) {
		t.Fatalf("decoded = %+v, want %+v", decoded, want)
	}
}

func TestParseDetachCapabilitiesWithEntrypoint(t *testing.T) {
	caps, ok, err := ParseDetachCapabilities(`{"detach":true,"entrypoint":true}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok || !caps.Detach || !caps.Entrypoint {
		t.Fatalf("got ok=%v caps=%+v, want detach=true entrypoint=true", ok, caps)
	}

	legacy, ok, err := ParseDetachCapabilities(`{"detach":true}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok || !legacy.Detach || legacy.Entrypoint {
		t.Fatalf("got ok=%v caps=%+v, want detach=true entrypoint=false", ok, legacy)
	}
}
