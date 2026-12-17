package compose

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestNormalizeEntrypointValidAndCanonicalRoundTrip(t *testing.T) {
	normalized := mustNormalizeCompose(t, `
name: entrypoint-demo
agents:
  router:
    provider: codex
    entrypoint:
      command: ["node", "/opt/agent/router.mjs", "--flag=${LITERAL}"]
      cwd: /opt/agent
  worker:
    provider: claude
    entrypoint:
      command:
        - python3
        - /workspace/scripts/run.py
`, nil)

	if len(normalized.Agents) != 2 {
		t.Fatalf("len(Agents) = %d, want 2", len(normalized.Agents))
	}
	router := normalized.Agents[0]
	if router.Name != "router" || router.Entrypoint == nil {
		t.Fatalf("router = %+v", router)
	}
	wantCmd := []string{"node", "/opt/agent/router.mjs", "--flag=${LITERAL}"}
	if len(router.Entrypoint.Command) != len(wantCmd) {
		t.Fatalf("router command = %v, want %v", router.Entrypoint.Command, wantCmd)
	}
	for i := range wantCmd {
		if router.Entrypoint.Command[i] != wantCmd[i] {
			t.Fatalf("router command[%d] = %q, want %q", i, router.Entrypoint.Command[i], wantCmd[i])
		}
	}
	if router.Entrypoint.Cwd != "/opt/agent" {
		t.Fatalf("router cwd = %q, want /opt/agent", router.Entrypoint.Cwd)
	}

	worker := normalized.Agents[1]
	if worker.Entrypoint == nil || worker.Entrypoint.Cwd != "" {
		t.Fatalf("worker entrypoint = %+v, want empty cwd", worker.Entrypoint)
	}

	data, err := normalized.MarshalCanonicalJSON(false)
	if err != nil {
		t.Fatalf("MarshalCanonicalJSON() error = %v", err)
	}
	parsed, err := ParseCanonicalJSON(data)
	if err != nil {
		t.Fatalf("ParseCanonicalJSON() error = %v", err)
	}
	roundTrip, err := parsed.MarshalCanonicalJSON(false)
	if err != nil {
		t.Fatalf("round-trip MarshalCanonicalJSON() error = %v", err)
	}
	if !bytes.Equal(roundTrip, data) {
		t.Fatalf("round-trip canonical JSON differs:\n got: %s\nwant: %s", roundTrip, data)
	}

	// Mutating a cloned copy must not affect the original entrypoint command slice.
	cloned := normalized.clone(false)
	cloned.Agents[0].Entrypoint.Command[0] = "mutated"
	if normalized.Agents[0].Entrypoint.Command[0] != "node" {
		t.Fatalf("clone mutated original command: %v", normalized.Agents[0].Entrypoint.Command)
	}
}

func TestNormalizeEntrypointValidationErrors(t *testing.T) {
	tests := []struct {
		name     string
		yaml     string
		wantPath string
	}{
		{
			name: "missing command",
			yaml: `
name: bad
agents:
  router:
    entrypoint:
      cwd: /workspace
`,
			wantPath: "agents.router.entrypoint.command",
		},
		{
			name: "empty executable",
			yaml: `
name: bad
agents:
  router:
    entrypoint:
      command: ["   ", "/opt/run.mjs"]
`,
			wantPath: "agents.router.entrypoint.command[0]",
		},
		{
			name: "nul byte in command",
			yaml: `
name: bad
agents:
  router:
    entrypoint:
      command: ["node", "bad\x00arg"]
`,
			wantPath: "agents.router.entrypoint.command[1]",
		},
		{
			name: "relative cwd",
			yaml: `
name: bad
agents:
  router:
    entrypoint:
      command: ["node", "/opt/run.mjs"]
      cwd: scripts
`,
			wantPath: "agents.router.entrypoint.cwd",
		},
		{
			name: "unclean cwd with parent traversal",
			yaml: `
name: bad
agents:
  router:
    entrypoint:
      command: ["node", "/opt/run.mjs"]
      cwd: /workspace/../etc
`,
			wantPath: "agents.router.entrypoint.cwd",
		},
		{
			name: "unclean cwd with trailing slash",
			yaml: `
name: bad
agents:
  router:
    entrypoint:
      command: ["node", "/opt/run.mjs"]
      cwd: /workspace/
`,
			wantPath: "agents.router.entrypoint.cwd",
		},
		{
			name: "scalar entrypoint rejected",
			yaml: `
name: bad
agents:
  router:
    entrypoint: "node /opt/run.mjs"
`,
			wantPath: "agents.router.entrypoint",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := Parse([]byte(tc.yaml))
			if err == nil {
				_, err = Normalize(spec, NormalizeOptions{})
			}
			var parseErr *ParseError
			var validationErr *ValidationError
			var path string
			switch {
			case errors.As(err, &parseErr):
				path = parseErr.Path
			case errors.As(err, &validationErr):
				path = validationErr.Path
			default:
				t.Fatalf("expected field error, got %v", err)
			}
			if path != tc.wantPath {
				t.Fatalf("error at %q, want %q: %v", path, tc.wantPath, err)
			}
		})
	}
}

func TestEntrypointOmittedKeepsCanonicalJSONClean(t *testing.T) {
	normalized := mustNormalizeCompose(t, `
name: plain
agents:
  worker:
    provider: codex
`, nil)
	data, err := normalized.MarshalCanonicalJSON(false)
	if err != nil {
		t.Fatalf("MarshalCanonicalJSON() error = %v", err)
	}
	if strings.Contains(string(data), "entrypoint") {
		t.Fatalf("canonical JSON unexpectedly mentions entrypoint: %s", data)
	}

	historical, err := ParseCanonicalJSON([]byte(`{"name":"legacy","agents":[{"name":"worker","provider":"codex"}]}`))
	if err != nil {
		t.Fatalf("ParseCanonicalJSON(legacy) error = %v", err)
	}
	if historical.Agents[0].Entrypoint != nil {
		t.Fatalf("historical agent entrypoint = %+v, want nil", historical.Agents[0].Entrypoint)
	}
}
