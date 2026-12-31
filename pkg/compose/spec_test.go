package compose

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseMinimalSpec(t *testing.T) {
	spec, err := Parse([]byte(`
name: minimal
agents:
  reviewer:
    provider: codex
`))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if spec.Name != "minimal" {
		t.Fatalf("Name = %q, want minimal", spec.Name)
	}
	agent, ok := spec.Agents["reviewer"]
	if !ok {
		t.Fatalf("missing reviewer agent: %#v", spec.Agents)
	}
	if agent.Provider != "codex" {
		t.Fatalf("agent provider = %q, want codex", agent.Provider)
	}
}

func TestParseEnvFileScalarAndList(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want []string
	}{
		{name: "scalar", yaml: "env_file: .env.local\nagents: {}\n", want: []string{".env.local"}},
		{name: "list", yaml: "env_file:\n  - .env\n  - .env.local\nagents: {}\n", want: []string{".env", ".env.local"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := Parse([]byte(tt.yaml))
			if err != nil {
				t.Fatalf("Parse returned error: %v", err)
			}
			if len(spec.EnvFiles) != len(tt.want) {
				t.Fatalf("EnvFiles = %#v, want %#v", spec.EnvFiles, tt.want)
			}
			for index := range tt.want {
				if spec.EnvFiles[index] != tt.want[index] {
					t.Fatalf("EnvFiles = %#v, want %#v", spec.EnvFiles, tt.want)
				}
			}
		})
	}
}

func TestParseRejectsInvalidEnvFile(t *testing.T) {
	_, err := Parse([]byte("env_file:\n  path: .env\nagents: {}\n"))
	if err == nil || !strings.Contains(err.Error(), "env_file") {
		t.Fatalf("Parse error = %v, want env_file validation error", err)
	}
}

func TestParseAgentEnabled(t *testing.T) {
	spec, err := Parse([]byte("name: enablement\nagents:\n  worker:\n    enabled: false\n    provider: codex\n"))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if normalized.Agents[0].Enabled {
		t.Fatal("enabled = true, want false")
	}
	defaultSpec, err := Parse([]byte("name: defaults\nagents:\n  worker:\n    provider: codex\n"))
	if err != nil {
		t.Fatalf("Parse default returned error: %v", err)
	}
	defaultNormalized, err := Normalize(defaultSpec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize default returned error: %v", err)
	}
	if !defaultNormalized.Agents[0].Enabled {
		t.Fatal("omitted enabled = false, want true")
	}
	if _, err := Parse([]byte("agents:\n  worker:\n    status: disabled\n")); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("legacy status error = %v", err)
	}
}

func TestParseFullSpec(t *testing.T) {
	spec, err := Parse([]byte(`
name: review-project
variables:
  OPENAI_API_KEY:
    value: ${OPENAI_API_KEY}
    secret: true
workspaces:
  repo:
    provider: git
    url: https://github.com/org/repo.git
    ref: main
agents:
  reviewer:
    provider: codex
    model: gpt-5
    system_prompt: Review carefully.
    image: ghcr.io/org/agent-runtime:latest
    driver:
      boxlite:
        kernel: s3://bucket/kernel
    env:
      REVIEW_MODE: strict
    workspace:
      provider: file
      path: ./repo
    jupyter:
      enabled: true
      guest_port: 8888
    scheduler:
      enabled: true
      concurrency_policy: parallel
      triggers:
        - cron: "0 * * * *"
          prompt: "Review the latest workspace state."
        - event:
            topic: git.push
          prompt: "Review changes from the incoming event."
`))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if got := spec.Variables["OPENAI_API_KEY"]; got.Value != "${OPENAI_API_KEY}" || !got.Secret {
		t.Fatalf("OPENAI_API_KEY = %#v", got)
	}
	if spec.Workspaces["repo"].Provider != "git" || spec.Workspaces["repo"].Ref != "main" {
		t.Fatalf("workspaces = %#v", spec.Workspaces)
	}
	agent := spec.Agents["reviewer"]
	if agent.Driver == nil || agent.Driver.Boxlite == nil || agent.Driver.Boxlite.Kernel != "s3://bucket/kernel" {
		t.Fatalf("driver = %#v", agent.Driver)
	}
	if got := agent.Env["REVIEW_MODE"].Value; got != "strict" {
		t.Fatalf("REVIEW_MODE = %q, want strict", got)
	}
	if agent.Jupyter == nil || !agent.Jupyter.Enabled || agent.Jupyter.GuestPort != 8888 {
		t.Fatalf("jupyter = %#v, want enabled guest port 8888", agent.Jupyter)
	}
	if agent.Scheduler == nil || agent.Scheduler.Enabled == nil || !*agent.Scheduler.Enabled {
		t.Fatalf("scheduler enabled = %#v", agent.Scheduler)
	}
	if agent.Scheduler.ConcurrencyPolicy == nil || *agent.Scheduler.ConcurrencyPolicy != "parallel" {
		t.Fatalf("scheduler concurrency policy = %#v", agent.Scheduler.ConcurrencyPolicy)
	}
	if got := len(agent.Scheduler.Triggers); got != 2 {
		t.Fatalf("trigger count = %d, want 2", got)
	}
	if agent.Scheduler.Triggers[1].Event == nil || agent.Scheduler.Triggers[1].Event.Topic != "git.push" {
		t.Fatalf("event trigger = %#v", agent.Scheduler.Triggers[1])
	}
}

// The k8s driver key stays in the stable YAML contract as a parse-only
// tombstone: parsing preserves it so normalization can report the deployment
// mode migration error instead of an unknown-field error.
func TestParseK8sDriverTombstone(t *testing.T) {
	spec, err := Parse([]byte(`
name: k8s-tombstone
agents:
  worker:
    provider: codex
    driver:
      k8s:
        context: production
        namespace: agents
`))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	driver := spec.Agents["worker"].Driver
	if driver == nil || driver.K8s == nil || driver.K8s.Context != "production" || driver.K8s.Namespace != "agents" {
		t.Fatalf("driver = %#v, want the k8s tombstone fields preserved", driver)
	}
	if _, err := Normalize(spec, NormalizeOptions{}); err == nil || !strings.Contains(err.Error(), "k8s is a deployment mode, not an agent driver") {
		t.Fatalf("Normalize error = %v, want the k8s deployment mode migration error", err)
	}
}

func TestParseSchedulerScript(t *testing.T) {
	spec, err := Parse([]byte(`
name: qjs-project
agents:
  reviewer:
    provider: codex
    scheduler:
      enabled: true
      script: |
        scheduler.interval("hourly-review", function hourlyReview() {
          return scheduler.agent("Review the latest workspace state.");
        }, 3600000);
`))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	agent := spec.Agents["reviewer"]
	if agent.Scheduler == nil {
		t.Fatalf("scheduler is nil")
	}
	if !strings.Contains(agent.Scheduler.Script.Inline, `scheduler.interval("hourly-review"`) {
		t.Fatalf("scheduler script = %q, want inline qjs", agent.Scheduler.Script)
	}
	if got := len(agent.Scheduler.Triggers); got != 0 {
		t.Fatalf("trigger count = %d, want 0", got)
	}
}

func TestParseSchedulerScriptProvider(t *testing.T) {
	spec, err := Parse([]byte(`
name: url-project
agents:
  reviewer:
    scheduler:
      script:
        provider: file
        path: ./scripts/scheduler.js
`))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	source := spec.Agents["reviewer"].Scheduler.Script
	if source.Inline != "" || source.Source.Provider != "file" || source.Source.Path != "./scripts/scheduler.js" {
		t.Fatalf("scheduler script source = %#v", source)
	}
}

func TestParseRejectsLegacyResourceSourceSyntax(t *testing.T) {
	for _, test := range []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "skill source discriminator",
			yaml: "agents:\n  reviewer:\n    skills:\n      - source: git\n        url: https://example.test/skills.git\n",
			want: "agents.reviewer.skills[0].source",
		},
		{
			name: "skill scalar shorthand",
			yaml: "agents:\n  reviewer:\n    skills:\n      - ./skills/review\n",
			want: "agents.reviewer.skills[0]",
		},
		{
			name: "workspace branch",
			yaml: "workspaces:\n  repo:\n    provider: git\n    url: https://example.test/repo.git\n    branch: main\n",
			want: "workspaces.repo.branch",
		},
		{
			name: "workspace commit",
			yaml: "workspaces:\n  repo:\n    provider: git\n    url: https://example.test/repo.git\n    commit: abc123\n",
			want: "workspaces.repo.commit",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Parse([]byte(test.yaml))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Parse error = %v, want path %q", err, test.want)
			}
		})
	}
}

func TestParseRejectsInvalidSchedulerScriptProviderObject(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{name: "unknown field", body: "provider: file\n        path: ./scheduler.js\n        extra: true", want: "scheduler.script.extra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte("agents:\n  reviewer:\n    scheduler:\n      script:\n        " + tc.body + "\n"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse error = %v, want path %q", err, tc.want)
			}
		})
	}
}

func TestParseUnknownFieldIncludesPath(t *testing.T) {
	_, err := Parse([]byte(`
name: unknown-field
agents:
  reviewer:
    provider: codex
    scheduler:
      triggers:
        - event:
            topic: git.push
            extra: bad
`))
	if err == nil {
		t.Fatalf("expected Parse to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.scheduler.triggers[0].event.extra") {
		t.Fatalf("error = %q, want field path", got)
	}
}

func TestParseRejectsRemovedNetworkField(t *testing.T) {
	_, err := Parse([]byte(`
name: removed-network
network:
  mode: default
agents:
  reviewer:
    provider: codex
`))
	if err == nil {
		t.Fatal("expected Parse to reject removed network field")
	}
	if got := err.Error(); !strings.Contains(got, "network") || !strings.Contains(got, "unknown field") {
		t.Fatalf("error = %q, want removed network field path", got)
	}
}

func TestParseInvalidYAML(t *testing.T) {
	_, err := Parse([]byte("name: [broken\n"))
	if err == nil {
		t.Fatalf("expected Parse to fail")
	}
	if got := err.Error(); !strings.Contains(got, "parse compose") || !strings.Contains(got, "line") {
		t.Fatalf("error = %q, want parse context", got)
	}
}

func TestParseTypeErrorIncludesPath(t *testing.T) {
	_, err := Parse([]byte(`
agents:
  reviewer:
    scheduler:
      enabled:
        nested: true
`))
	if err == nil {
		t.Fatalf("expected Parse to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.scheduler.enabled") {
		t.Fatalf("error = %q, want field path", got)
	}
}

func TestParseSchedulerScriptTypeErrorIncludesPath(t *testing.T) {
	_, err := Parse([]byte(`
agents:
  reviewer:
    scheduler:
      script:
        nested: true
`))
	if err == nil {
		t.Fatalf("expected Parse to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.scheduler.script") {
		t.Fatalf("error = %q, want field path", got)
	}
}

func TestParseRejectsUnsupportedJupyterExposeFields(t *testing.T) {
	_, err := Parse([]byte(`
name: invalid-jupyter
agents:
  reviewer:
    jupyter:
      enabled: true
      host_port: 18088
`))
	if err == nil {
		t.Fatalf("expected Parse to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.jupyter.host_port") || !strings.Contains(got, "unknown field") {
		t.Fatalf("error = %q, want unsupported jupyter field path", got)
	}
}

func TestParseRejectsInvalidJupyterGuestPortType(t *testing.T) {
	_, err := Parse([]byte(`
name: invalid-jupyter
agents:
  reviewer:
    jupyter:
      guest_port: soon
`))
	if err == nil {
		t.Fatalf("expected Parse to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.jupyter.guest_port") || !strings.Contains(got, "expected int") {
		t.Fatalf("error = %q, want jupyter guest_port type path", got)
	}
}

func TestParseFileIncludesPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent-compose.yml")
	if err := os.WriteFile(path, []byte("unknown: true\n"), 0o600); err != nil {
		t.Fatalf("write compose file: %v", err)
	}
	_, err := ParseFile(path)
	if err == nil {
		t.Fatalf("expected ParseFile to fail")
	}
	if got := err.Error(); !strings.Contains(got, path) || !strings.Contains(got, "unknown") {
		t.Fatalf("error = %q, want file path and field path", got)
	}
}
