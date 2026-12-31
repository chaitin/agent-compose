package compose

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chaitin/agent-compose/pkg/sources"
)

func TestAgentEffort(t *testing.T) {
	for _, tc := range []struct {
		provider, effort string
		invalid          bool
	}{
		{"codex", "", false}, {"codex", "xhigh", false}, {"codex", "max", false}, {"", "max", false},
		{"claude-code", "max", false}, {"deepseek", "high", false}, {"claude", "typo", true},
		{"pi", "low", false}, {"pi-agent", "max", false}, {"opencode", "high", false},
		{"open_code", "xhigh", false}, {"codex", "off", false}, {"pi", "none", true},
		{"dsh", "minimal", false}, {"codex", "ultra", true}, {"opencode", "persistent", true},
	} {
		t.Run(tc.provider+"/"+tc.effort, func(t *testing.T) {
			source := "name: test\nagents:\n  a:\n    provider: " + tc.provider + "\n"
			if tc.effort != "" {
				source += "    effort: " + tc.effort + "\n"
			}
			spec, err := Parse([]byte(source))
			if err != nil {
				t.Fatal(err)
			}
			normalized, err := Normalize(spec, NormalizeOptions{ProjectDir: t.TempDir()})
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "agents.a.effort") {
					t.Fatalf("expected effort error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := normalized.MarshalCanonicalJSON(false)
			if err != nil {
				t.Fatal(err)
			}
			if tc.effort == "" && strings.Contains(string(data), "effort") {
				t.Fatal("default effort must be omitted")
			}
			restored, err := ParseCanonicalJSON(data)
			if err != nil {
				t.Fatal(err)
			}
			if got := restored.Agents[0].Effort; got != tc.effort {
				t.Fatalf("got %q, want %q", got, tc.effort)
			}
		})
	}
}

func TestNormalizeDefaultsProjectNameFromComposeDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "review-project")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("create project dir: %v", err)
	}
	path := filepath.Join(dir, "agent-compose.yml")
	if err := os.WriteFile(path, []byte(`
workspaces:
  default:
    provider: file
    path: .
agents:
  reviewer:
    provider: codex
`), 0o600); err != nil {
		t.Fatalf("write compose file: %v", err)
	}

	normalized, err := NormalizeFile(path)
	if err != nil {
		t.Fatalf("NormalizeFile returned error: %v", err)
	}
	if normalized.Name != "review-project" {
		t.Fatalf("Name = %q, want review-project", normalized.Name)
	}
}

func TestNormalizeDefaultsProjectNameFromRelativeComposePath(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "relative-project")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("create project dir: %v", err)
	}
	path := filepath.Join(dir, "custom.yml")
	if err := os.WriteFile(path, []byte(`
workspaces:
  default:
    provider: file
    path: .
agents:
  reviewer:
    provider: codex
`), 0o600); err != nil {
		t.Fatalf("write compose file: %v", err)
	}

	previous, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(previous); err != nil {
			t.Fatalf("restore working directory: %v", err)
		}
	})

	normalized, err := NormalizeFile(filepath.Join("relative-project", "custom.yml"))
	if err != nil {
		t.Fatalf("NormalizeFile returned error: %v", err)
	}
	if normalized.Name != "relative-project" {
		t.Fatalf("Name = %q, want relative-project", normalized.Name)
	}
}

func TestNormalizeExplicitProjectNameWinsOverDirectory(t *testing.T) {
	spec := mustParseCompose(t, `
name: explicit-project
agents:
  reviewer:
    provider: codex
`)

	normalized, err := Normalize(spec, NormalizeOptions{ProjectDir: "/tmp/other-project"})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if normalized.Name != "explicit-project" {
		t.Fatalf("Name = %q, want explicit-project", normalized.Name)
	}
}

func TestNormalizeProjectNameMatchesDockerComposeRules(t *testing.T) {
	spec := mustParseCompose(t, "name: 1project\nagents: {}\n")
	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize digit-prefixed project name: %v", err)
	}
	if normalized.Name != "1project" {
		t.Fatalf("Name = %q, want 1project", normalized.Name)
	}

	defaulted, err := Normalize(mustParseCompose(t, "agents: {}\n"), NormalizeOptions{ProjectDir: "/tmp/Agent.Compose_Name"})
	if err != nil {
		t.Fatalf("Normalize default project name: %v", err)
	}
	if defaulted.Name != "agentcompose_name" {
		t.Fatalf("default Name = %q, want agentcompose_name", defaulted.Name)
	}
}

func TestNormalizeDefaultProjectNameMatchesDockerComposeDirectoryRules(t *testing.T) {
	tests := []struct {
		name       string
		projectDir string
		want       string
		wantErr    string
	}{
		{name: "remove punctuation and lowercase", projectDir: "/tmp/Agent.Compose_Name", want: "agentcompose_name"},
		{name: "trim leading hyphens", projectDir: "/tmp/---Foo.Bar", want: "foobar"},
		{name: "trim leading underscores and allow digit", projectDir: "/tmp/___123.Project", want: "123project"},
		{name: "preserve supported separators", projectDir: "/tmp/foo--BAR__", want: "foo--bar__"},
		{name: "reject empty normalized name", projectDir: "/tmp/---...", wantErr: "project name is required"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			normalized, err := Normalize(mustParseCompose(t, "agents: {}\n"), NormalizeOptions{ProjectDir: test.projectDir})
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("Normalize error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Normalize returned error: %v", err)
			}
			if normalized.Name != test.want {
				t.Fatalf("Name = %q, want %q", normalized.Name, test.want)
			}
		})
	}
}

func TestNormalizeRequiresProjectNameWithoutDefaultPath(t *testing.T) {
	spec := mustParseCompose(t, `
agents:
  reviewer:
    provider: codex
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil {
		t.Fatalf("expected Normalize to fail")
	}
	if got := err.Error(); !strings.Contains(got, "field name") {
		t.Fatalf("error = %q, want project name field path", got)
	}
}

func TestNormalizeSchedulerPolicies(t *testing.T) {
	spec := mustParseCompose(t, `
name: policy-project
agents:
  reviewer:
    provider: codex
    scheduler:
      sandbox_policy: sticky
      concurrency_policy: parallel
      triggers:
        - name: inherited
          interval: 1m
          prompt: review changes
        - name: fresh
          interval: 2m
          sandbox_policy: new
          prompt: review changes
`)
	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	scheduler := normalized.Agents[0].Scheduler
	if scheduler.SandboxPolicy != "sticky" || scheduler.ConcurrencyPolicy != "parallel" || scheduler.Triggers[0].SandboxPolicy != "" || scheduler.Triggers[1].SandboxPolicy != "new" {
		t.Fatalf("scheduler policies = %#v", scheduler)
	}

	defaultSpec := mustParseCompose(t, `
name: default-policy
agents:
  reviewer:
    scheduler:
      triggers:
        - interval: 1m
          prompt: review changes
`)
	defaultNormalized, err := Normalize(defaultSpec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize default returned error: %v", err)
	}
	if got := defaultNormalized.Agents[0].Scheduler.SandboxPolicy; got != "new" {
		t.Fatalf("default sandbox policy = %q, want new", got)
	}
	if got := defaultNormalized.Agents[0].Scheduler.ConcurrencyPolicy; got != "skip" {
		t.Fatalf("default concurrency policy = %q, want skip", got)
	}

	for _, input := range []string{
		"sandbox_policy: reuse\n      triggers:\n        - interval: 1m",
		"sandbox_policy: new\n      triggers:\n        - interval: 1m\n          sandbox_policy: ''",
	} {
		invalid := mustParseCompose(t, "name: invalid-policy\nagents:\n  reviewer:\n    scheduler:\n      "+input+"\n")
		if _, err := Normalize(invalid, NormalizeOptions{}); err == nil || !strings.Contains(err.Error(), "sandbox_policy") {
			t.Fatalf("Normalize invalid policy error = %v", err)
		}
	}

	for _, policy := range []string{"", "allow", "serial"} {
		invalid := mustParseCompose(t, "name: invalid-concurrency-policy\nagents:\n  reviewer:\n    scheduler:\n      concurrency_policy: '"+policy+"'\n      triggers:\n        - interval: 1m\n")
		if _, err := Normalize(invalid, NormalizeOptions{}); err == nil || !strings.Contains(err.Error(), "concurrency_policy") {
			t.Fatalf("Normalize invalid concurrency policy %q error = %v", policy, err)
		}
	}
}

func TestNormalizeSortsAgentsForStableOutput(t *testing.T) {
	spec := &ProjectSpec{
		Name:       "stable",
		Workspaces: map[string]WorkspaceSpec{"default": {Provider: "file", Path: "."}},
		Agents: map[string]AgentSpec{
			"worker":   {Provider: "codex"},
			"reviewer": {Provider: "codex"},
		},
	}

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if got := []string{normalized.Agents[0].Name, normalized.Agents[1].Name}; got[0] != "reviewer" || got[1] != "worker" {
		t.Fatalf("agent order = %#v, want reviewer, worker", got)
	}
}

func TestNormalizeBuildSpec(t *testing.T) {
	spec := mustParseCompose(t, `
name: build-project
agents:
  reviewer:
    provider: codex
    image: reviewer:dev
    build:
      context: agent
      dockerfile: Dockerfile.agent
      target: runtime
      args:
        NODE_ENV: development
      platforms:
        - linux/amd64
      tags:
        - reviewer:latest
      no_cache: true
      pull: true
  worker:
    provider: codex
    build: .
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	reviewer := normalized.Agents[0]
	if reviewer.Build == nil || reviewer.Build.Context != "agent" || reviewer.Build.Dockerfile != "Dockerfile.agent" || reviewer.Build.Target != "runtime" {
		t.Fatalf("reviewer build = %#v", reviewer.Build)
	}
	if reviewer.Build.Args["NODE_ENV"] != "development" || reviewer.Build.Platforms[0] != "linux/amd64" || reviewer.Build.Tags[0] != "reviewer:latest" || !reviewer.Build.NoCache || !reviewer.Build.Pull {
		t.Fatalf("reviewer build fields = %#v", reviewer.Build)
	}
	worker := normalized.Agents[1]
	if worker.Build == nil || worker.Build.Context != "." || worker.Build.Dockerfile != "Dockerfile" {
		t.Fatalf("worker build = %#v", worker.Build)
	}
}

func TestNormalizeBuildRejectsMultiplePlatforms(t *testing.T) {
	spec := mustParseCompose(t, `
name: build-project
agents:
  reviewer:
    provider: codex
    image: reviewer:dev
    build:
      context: .
      platforms:
        - linux/amd64
        - linux/arm64
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil {
		t.Fatalf("expected Normalize to fail")
	}
	if got := err.Error(); !strings.Contains(got, "multiple build platforms") {
		t.Fatalf("error = %q, want multiple build platforms", got)
	}
}

func TestNormalizeAgentCapsetIDs(t *testing.T) {
	spec := mustParseCompose(t, `
name: capsets
agents:
  reviewer:
    provider: codex
    capset_ids:
      - xray-dev
      - xray-dev
      - " data "
      - ""
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	got := normalized.Agents[0].CapsetIDs
	want := []string{"xray-dev", "data"}
	if len(got) != len(want) {
		t.Fatalf("capset ids = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("capset ids = %#v, want %#v", got, want)
		}
	}
}

func TestNormalizeAgentSkills(t *testing.T) {
	dir := t.TempDir()
	composePath := filepath.Join(dir, "agent-compose.yml")
	spec := mustParseCompose(t, `
name: skills-project
agents:
  reviewer:
    provider: codex
    skills:
      - name: local-review
        provider: file
        path: ./skills/local-review
      - name: pdf
        provider: git
        url: https://github.com/anthropics/skills.git
        path: skills/pdf
        username: ${GIT_USER}
        password: ${GIT_PASSWORD}
        token: ${GIT_TOKEN}
      - name: report
        provider: http
        url: https://example.com/report.zip
        format: zip
        path: report
      - name: local-report
        provider: file
        path: ./archives/report.zip
        format: zip
`)

	normalized, err := Normalize(spec, NormalizeOptions{
		ComposePath: composePath,
		Env: map[string]string{
			"GIT_USER":     "git-user",
			"GIT_PASSWORD": "git-password",
			"GIT_TOKEN":    "git-token",
		},
	})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	skills := normalized.Agents[0].Skills
	if len(skills) != 4 {
		t.Fatalf("skills = %#v, want 4", skills)
	}
	if skills[0].Name != "local-review" || skills[0].Provider != "file" || skills[0].Path != filepath.Join(dir, "skills", "local-review") {
		t.Fatalf("local skill = %#v", skills[0])
	}
	if skills[1].Name != "pdf" || skills[1].Provider != "git" || skills[1].Username != "git-user" || skills[1].Password != "git-password" || skills[1].Token != "git-token" {
		t.Fatalf("git skill = %#v", skills[1])
	}
	if skills[2].Provider != "http" || skills[2].Format != "zip" || skills[2].URL != "https://example.com/report.zip" || skills[2].Path != "report" {
		t.Fatalf("zip skill = %#v", skills[2])
	}
	if skills[3].Provider != "file" || skills[3].Format != "zip" || skills[3].Path != filepath.Join(dir, "archives", "report.zip") {
		t.Fatalf("local zip skill = %#v", skills[3])
	}
}

func TestNormalizeAgentSkillsInterpolatesProviderBeforeLowercase(t *testing.T) {
	spec := mustParseCompose(t, `
name: skills-project
agents:
  reviewer:
    provider: codex
    skills:
      - name: pdf
        provider: ${SKILL_PROVIDER}
        url: https://github.com/anthropics/skills.git
        path: skills/pdf
`)

	normalized, err := Normalize(spec, NormalizeOptions{Env: map[string]string{"SKILL_PROVIDER": "GIT"}})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if got := normalized.Agents[0].Skills[0].Provider; got != "git" {
		t.Fatalf("provider = %q, want git", got)
	}
}

func TestNormalizeAgentSkillsRejectsZipProvider(t *testing.T) {
	spec := mustParseCompose(t, `
name: skills-project
agents:
  reviewer:
    provider: codex
    skills:
      - name: report
        provider: zip
        url: https://example.com/report.zip
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil || !strings.Contains(err.Error(), `skill provider "zip" is not supported`) {
		t.Fatalf("Normalize error = %v", err)
	}
}

func TestNormalizeAgentSkillsRejectsPlaintextSecret(t *testing.T) {
	spec := mustParseCompose(t, `
name: skills-project
agents:
  reviewer:
    provider: codex
    skills:
      - name: private
        provider: git
        url: https://git.example/skills.git
        token: plaintext
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil {
		t.Fatalf("expected Normalize to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.skills[0].token") || !strings.Contains(got, "environment reference") {
		t.Fatalf("error = %q, want token environment reference validation", got)
	}
}

func TestNormalizeAgentSkillsAcceptsResolvedCredentials(t *testing.T) {
	spec := mustParseCompose(t, `
name: skills-project
agents:
  reviewer:
    skills:
      - name: private
        provider: git
        url: https://git.example/skills.git
        username: git-user
        password: git-password
        token: git-token
`)

	normalized, err := Normalize(spec, NormalizeOptions{SourceCredentials: SourceCredentialsResolved})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	skill := normalized.Agents[0].Skills[0]
	if skill.Username != "git-user" || skill.Password != "git-password" || skill.Token != "git-token" {
		t.Fatalf("skill credentials = %#v", skill)
	}
}

func TestNormalizeResolvedAcceptsAgentSkillEnvironmentReferences(t *testing.T) {
	spec := mustParseCompose(t, `
name: skills-project
agents:
  reviewer:
    skills:
      - name: private
        provider: git
        url: https://git.example/skills.git
        token: ${GIT_TOKEN}
`)

	// Resolved mode must accept legacy persisted environment references for
	// skills just like workspaces so unrelated patches keep working.
	normalized, err := Normalize(spec, NormalizeOptions{SourceCredentials: SourceCredentialsResolved})
	if err != nil {
		t.Fatalf("Normalize returned error for legacy skill reference: %v", err)
	}
	if got := normalized.Agents[0].Skills[0].Token; got != "${GIT_TOKEN}" {
		t.Fatalf("skill token = %q, want legacy reference preserved", got)
	}
}

func TestNormalizeAgentSkillsRejectsDuplicateNames(t *testing.T) {
	spec := mustParseCompose(t, `
name: skills-project
agents:
  reviewer:
    provider: codex
    skills:
      - name: pdf
        provider: git
        url: https://github.com/anthropics/skills.git
        path: skills/pdf
      - name: pdf
        provider: file
        path: ./skills/pdf
`)

	_, err := Normalize(spec, NormalizeOptions{ComposePath: filepath.Join(t.TempDir(), "agent-compose.yml")})
	if err == nil {
		t.Fatalf("expected Normalize to fail")
	}
	if got := err.Error(); !strings.Contains(got, `duplicate skill name "pdf"`) {
		t.Fatalf("error = %q, want duplicate skill name", got)
	}
}

func TestNormalizeProjectVolumesAndAgentMounts(t *testing.T) {
	raw := []byte(`
name: volume-demo
volumes:
  cache:
    driver: local
    labels:
      purpose: cache
agents:
  reviewer:
    provider: codex
    image: reviewer:latest
    volumes:
      - cache:/cache
      - ./fixtures:/fixtures:ro
      - type: bind
        source: /tmp/data
        target: /host-data
`)
	spec := mustParseCompose(t, string(raw))
	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if normalized.Volumes["cache"].Driver != "local" || normalized.Volumes["cache"].Labels["purpose"] != "cache" {
		t.Fatalf("volume = %#v", normalized.Volumes["cache"])
	}
	if len(normalized.Agents) != 1 || len(normalized.Agents[0].Volumes) != 3 {
		t.Fatalf("agent volumes = %#v", normalized.Agents)
	}
	if normalized.Agents[0].Volumes[0].Type != "volume" || normalized.Agents[0].Volumes[1].Type != "bind" || !normalized.Agents[0].Volumes[1].ReadOnly {
		t.Fatalf("normalized mounts = %#v", normalized.Agents[0].Volumes)
	}
	data, err := normalized.MarshalCanonicalJSON(false)
	if err != nil {
		t.Fatalf("MarshalCanonicalJSON returned error: %v", err)
	}
	if !strings.Contains(string(data), `"volumes"`) || !strings.Contains(string(data), `"cache"`) {
		t.Fatalf("canonical JSON missing volumes: %s", data)
	}
	if !strings.Contains(string(data), `"driver":"local"`) {
		t.Fatalf("declared volume driver missing from canonical JSON: %s", data)
	}
}

func TestNormalizeVolumeDriverInheritsDeploymentDefault(t *testing.T) {
	normalized := mustNormalizeCompose(t, `
name: volume-driver-default
volumes:
  cache:
    labels:
      purpose: cache
agents:
  worker:
    provider: codex
`, nil)
	if got := normalized.Volumes["cache"].Driver; got != "" {
		t.Fatalf("volume driver = %q, want empty to inherit the deployment default", got)
	}
	data, err := normalized.MarshalCanonicalJSON(false)
	if err != nil {
		t.Fatalf("MarshalCanonicalJSON returned error: %v", err)
	}
	if strings.Contains(string(data), `"driver"`) {
		t.Fatalf("omitted volume driver leaked into canonical JSON: %s", data)
	}
	parsed, err := ParseCanonicalJSON(data)
	if err != nil {
		t.Fatalf("ParseCanonicalJSON returned error: %v", err)
	}
	if got := parsed.Volumes["cache"].Driver; got != "" {
		t.Fatalf("parsed volume driver = %q, want empty inherited driver", got)
	}
	roundTrip, err := parsed.MarshalCanonicalJSON(false)
	if err != nil {
		t.Fatalf("round-trip MarshalCanonicalJSON returned error: %v", err)
	}
	if string(roundTrip) != string(data) {
		t.Fatalf("round-trip canonical JSON differs:\n got: %s\nwant: %s", roundTrip, data)
	}
	// An omitted driver is not the same declaration as an explicit local
	// driver: the deployment decides which driver the empty declaration means.
	explicitLocal := mustNormalizeCompose(t, `
name: volume-driver-default
volumes:
  cache:
    driver: local
    labels:
      purpose: cache
agents:
  worker:
    provider: codex
`, nil)
	if mustHash(t, normalized) == mustHash(t, explicitLocal) {
		t.Fatal("omitted volume driver must keep a different hash from explicit local")
	}
}

func TestNormalizeVolumeDriverSyntax(t *testing.T) {
	tests := []struct {
		name    string
		driver  string
		want    string
		wantErr bool
	}{
		{name: "trimmed and lowercased", driver: " LOCAL ", want: "local"},
		{name: "k8s accepted", driver: "k8s", want: "k8s"},
		{name: "deployment defined driver accepted", driver: "ebs.csi.aws.com", want: "ebs.csi.aws.com"},
		{name: "driver value is not restricted to built-ins", driver: "custom_storage", want: "custom_storage"},
		{name: "whitespace rejected", driver: "bad driver", wantErr: true},
		{name: "leading digit rejected", driver: "1nfs", wantErr: true},
		{name: "path separator rejected", driver: "nfs/foo", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := mustParseCompose(t, "name: volume-driver-syntax\nvolumes:\n  cache:\n    driver: \""+tt.driver+"\"\nagents: {}\n")
			normalized, err := Normalize(spec, NormalizeOptions{})
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "volumes.cache.driver") {
					t.Fatalf("Normalize error = %v, want a volume driver syntax error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Normalize returned error: %v", err)
			}
			if got := normalized.Volumes["cache"].Driver; got != tt.want {
				t.Fatalf("volume driver = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNormalizePreservesValidAgentNames(t *testing.T) {
	spec := &ProjectSpec{
		Name:       "valid-agents",
		Workspaces: map[string]WorkspaceSpec{"default": {Provider: "file", Path: "."}},
		Agents: map[string]AgentSpec{
			"a1":          {Provider: "codex"},
			"agent_1":     {Provider: "codex"},
			"code-review": {Provider: "codex"},
		},
	}

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	got := []string{normalized.Agents[0].Name, normalized.Agents[1].Name, normalized.Agents[2].Name}
	want := []string{"a1", "agent_1", "code-review"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("agent names = %#v, want %#v", got, want)
		}
	}
}

func TestNormalizeRejectsInvalidAgentName(t *testing.T) {
	tests := []string{
		"Review",
		"review.agent",
		"review agent",
		"review/agent",
		"-reviewer",
		"_reviewer",
		"1reviewer",
		"审查",
	}

	for _, name := range tests {
		t.Run(name, func(t *testing.T) {
			spec := &ProjectSpec{
				Name:       "invalid-agent",
				Workspaces: map[string]WorkspaceSpec{"default": {Provider: "file", Path: "."}},
				Agents: map[string]AgentSpec{
					name: {Provider: "codex"},
				},
			}

			_, err := Normalize(spec, NormalizeOptions{})
			if err == nil {
				t.Fatalf("expected Normalize to fail")
			}
			if got := err.Error(); !strings.Contains(got, "agents."+name) {
				t.Fatalf("error = %q, want agent field path", got)
			}
		})
	}
}

func TestNormalizeOmitsDriverByDefault(t *testing.T) {
	spec := mustParseCompose(t, `
name: defaults
agents:
  reviewer:
    provider: codex
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if got := normalized.Agents[0].Driver; got != nil {
		t.Fatalf("driver = %#v, want nil for an omitted driver", got)
	}
	data, err := normalized.MarshalCanonicalJSON(false)
	if err != nil {
		t.Fatalf("MarshalCanonicalJSON returned error: %v", err)
	}
	if strings.Contains(string(data), `"driver"`) {
		t.Fatalf("omitted driver leaked into canonical JSON: %s", data)
	}
}

func TestNormalizeInterpolatesAgentModelFromEnvironment(t *testing.T) {
	spec := mustParseCompose(t, `
name: model-env
agents:
  reviewer:
    provider: claude
    model: ${ANTHROPIC_MODEL}
`)

	normalized, err := Normalize(spec, NormalizeOptions{Env: map[string]string{"ANTHROPIC_MODEL": "kimi-k2.6"}})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if got := normalized.Agents[0].Model; got != "kimi-k2.6" {
		t.Fatalf("agent model = %q, want kimi-k2.6", got)
	}
}

func TestNormalizeSchedulerModel(t *testing.T) {
	spec := mustParseCompose(t, `
name: scheduler-model
agents:
  reviewer:
    model: openai/agent-model
    scheduler:
      model: baizhi/scheduler-model
      script: scheduler.timeout("once", 1, async () => {});
`)
	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := normalized.Agents[0].Scheduler.Model; got != "baizhi/scheduler-model" {
		t.Fatalf("scheduler model = %q", got)
	}
}

func TestNormalizeRequiresAgentModelEnvironmentReference(t *testing.T) {
	spec := mustParseCompose(t, `
name: model-env
agents:
  reviewer:
    provider: claude
    model: ${ANTHROPIC_MODEL}
`)

	_, err := Normalize(spec, NormalizeOptions{Env: map[string]string{}})
	if err == nil {
		t.Fatalf("expected Normalize to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.model") || !strings.Contains(got, "ANTHROPIC_MODEL") {
		t.Fatalf("error = %q, want model env reference path", got)
	}
}

func TestNormalizeRejectsEmptyDriver(t *testing.T) {
	spec := mustParseCompose(t, `
name: invalid-driver
agents:
  reviewer:
    driver: {}
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil {
		t.Fatalf("expected Normalize to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.driver") || !strings.Contains(got, "exactly one runtime") {
		t.Fatalf("error = %q, want driver one-of error", got)
	}
}

func TestNormalizeRejectsMultipleDrivers(t *testing.T) {
	spec := mustParseCompose(t, `
name: multi-driver
agents:
  reviewer:
    driver:
      boxlite: {}
      docker: {}
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil {
		t.Fatalf("expected Normalize to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.driver") || !strings.Contains(got, "boxlite, docker") {
		t.Fatalf("error = %q, want multiple driver error", got)
	}
}

func TestNormalizeRejectsFirecrackerDriver(t *testing.T) {
	spec := mustParseCompose(t, `
name: firecracker-driver
agents:
  reviewer:
    driver:
      firecracker:
        kernel: vmlinux
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil {
		t.Fatalf("expected Normalize to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.driver.firecracker") || !strings.Contains(got, "unsupported") {
		t.Fatalf("error = %q, want firecracker unsupported error", got)
	}
}

func TestNormalizeAcceptsSupportedDriver(t *testing.T) {
	spec := mustParseCompose(t, `
name: supported-driver
agents:
  reviewer:
    driver:
      microsandbox:
        profile: secure
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if got := normalized.Agents[0].Driver; got == nil || got.Name != DriverMicrosandbox || got.Microsandbox.Profile != "secure" {
		t.Fatalf("driver = %#v", got)
	}
}

func TestNormalizeRejectsK8sAgentDriver(t *testing.T) {
	spec := mustParseCompose(t, `
name: k8s-driver
agents:
  worker:
    provider: codex
    driver:
      k8s:
        context: production
        namespace: agents
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil {
		t.Fatalf("expected Normalize to fail for a k8s agent driver")
	}
	for _, want := range []string{
		"agents.worker.driver.k8s",
		"k8s is a deployment mode, not an agent driver",
		"remove agents.worker.driver",
		"DEPLOYMENT_MODE=k8s",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("Normalize error = %q, want %q", err, want)
		}
	}
}

func TestNormalizePreservesJupyterConfig(t *testing.T) {
	spec := mustParseCompose(t, `
name: jupyter
agents:
  reviewer:
    provider: codex
    jupyter:
      enabled: true
      guest_port: 8888
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	jupyter := normalized.Agents[0].Jupyter
	if jupyter == nil || !jupyter.Enabled || jupyter.GuestPort != 8888 {
		t.Fatalf("jupyter = %#v, want enabled guest port 8888", jupyter)
	}
}

func TestNormalizeDropsDefaultJupyterConfig(t *testing.T) {
	spec := mustParseCompose(t, `
name: jupyter-default
agents:
  reviewer:
    provider: codex
    jupyter: {}
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if normalized.Agents[0].Jupyter != nil {
		t.Fatalf("jupyter = %#v, want nil for default disabled config", normalized.Agents[0].Jupyter)
	}
}

func TestNormalizeRejectsInvalidJupyterGuestPort(t *testing.T) {
	tests := []struct {
		name string
		port int
	}{
		{name: "negative", port: -1},
		{name: "too high", port: 65536},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := &ProjectSpec{
				Name:       "invalid-jupyter",
				Workspaces: map[string]WorkspaceSpec{"default": {Provider: "file", Path: "."}},
				Agents: map[string]AgentSpec{
					"reviewer": {
						Provider: "codex",
						Jupyter:  &JupyterSpec{Enabled: true, GuestPort: tt.port},
					},
				},
			}

			_, err := Normalize(spec, NormalizeOptions{})
			if err == nil {
				t.Fatalf("expected Normalize to fail")
			}
			if got := err.Error(); !strings.Contains(got, "agents.reviewer.jupyter.guest_port") {
				t.Fatalf("error = %q, want jupyter guest_port path", got)
			}
		})
	}
}

func TestNormalizeRejectsInvalidTrigger(t *testing.T) {
	spec := mustParseCompose(t, `
name: invalid-trigger
agents:
  reviewer:
    scheduler:
      triggers:
        - cron: "0 * * * *"
          interval: 1m
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil {
		t.Fatalf("expected Normalize to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.scheduler.triggers[0]") || !strings.Contains(got, "exactly one kind") {
		t.Fatalf("error = %q, want trigger one-of error", got)
	}
}

func TestNormalizeCronTimezone(t *testing.T) {
	spec := mustParseCompose(t, `
name: cron-timezone
agents:
  reviewer:
    scheduler:
      triggers:
        - cron: "0 9 * * *"
          timezone: asia/shanghai
          prompt: review changes
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil || !strings.Contains(err.Error(), "triggers[0].timezone") {
		t.Fatalf("Normalize invalid timezone error = %v", err)
	}

	spec = mustParseCompose(t, `
name: cron-timezone
agents:
  reviewer:
    scheduler:
      triggers:
        - cron: "0 9 * * *"
          timezone: local
          prompt: review changes
        - cron: "0 1 * * *"
          prompt: review changes
          timezone: Asia/Shanghai
`)
	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	triggers := normalized.Agents[0].Scheduler.Triggers
	if triggers[0].Timezone != "Local" || triggers[1].Timezone != "Asia/Shanghai" {
		t.Fatalf("normalized cron timezones = %q, %q", triggers[0].Timezone, triggers[1].Timezone)
	}
}

func TestNormalizeRejectsTimezoneOnNonCronTrigger(t *testing.T) {
	spec := mustParseCompose(t, `
name: interval-timezone
agents:
  reviewer:
    scheduler:
      triggers:
        - interval: 1m
          timezone: UTC
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil || !strings.Contains(err.Error(), "triggers[0].timezone") || !strings.Contains(err.Error(), "only supported for cron") {
		t.Fatalf("Normalize non-cron timezone error = %v", err)
	}
}

func TestNormalizeEventTriggerIncludeEvent(t *testing.T) {
	spec := mustParseCompose(t, `
name: include-event
agents:
  reviewer:
    scheduler:
      triggers:
        - event:
            topic: webhook.github.push
          prompt: handle the event
        - event:
            topic: webhook.github.push
          include_event: true
          prompt: handle the event
        - event:
            topic: webhook.github.push
          include_event: false
          prompt: handle the event
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	triggers := normalized.Agents[0].Scheduler.Triggers
	for i, want := range []bool{true, true, false} {
		if got := triggers[i].IncludesEvent(); got != want {
			t.Fatalf("triggers[%d].IncludesEvent() = %v, want %v", i, got, want)
		}
	}
	// The default is stored as unset, so an explicit true does not change the
	// normalized spec.
	if triggers[1].IncludeEvent != nil {
		t.Fatalf("triggers[1].IncludeEvent = %v, want nil", *triggers[1].IncludeEvent)
	}
}

func TestNormalizeRejectsIncludeEventOnNonEventTrigger(t *testing.T) {
	spec := mustParseCompose(t, `
name: interval-include-event
agents:
  reviewer:
    scheduler:
      triggers:
        - interval: 1m
          include_event: false
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil || !strings.Contains(err.Error(), "triggers[0].include_event") || !strings.Contains(err.Error(), "only supported for event") {
		t.Fatalf("Normalize non-event include_event error = %v", err)
	}
}

func TestNormalizePreservesSchedulerScript(t *testing.T) {
	spec := mustParseCompose(t, `
name: inline-script
agents:
  reviewer:
    scheduler:
      script: |
        scheduler.interval("hourly-review", "1h", { prompt: "review changes" });
        export async function main(payload) {
          return payload;
        }
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	scheduler := normalized.Agents[0].Scheduler
	if scheduler == nil {
		t.Fatalf("scheduler is nil")
		return
	}
	if !strings.Contains(scheduler.Script, `scheduler.interval("hourly-review"`) {
		t.Fatalf("scheduler script = %q, want inline qjs", scheduler.Script)
	}
	if strings.HasPrefix(scheduler.Script, "\n") || strings.HasSuffix(scheduler.Script, "\n") {
		t.Fatalf("scheduler script = %q, want trimmed script", scheduler.Script)
	}
	if got := len(scheduler.Triggers); got != 0 {
		t.Fatalf("scheduler triggers = %d, want 0", got)
	}
}

func TestNormalizeResolvesSchedulerScriptURLSnapshot(t *testing.T) {
	composePath := filepath.Join(t.TempDir(), "project", "agent-compose.yml")
	spec := mustParseCompose(t, `
name: url-script
agents:
  reviewer:
    scheduler:
      script:
        provider: file
        path: ./scripts/scheduler.js
`)
	var gotLocation string
	normalized, err := Normalize(spec, NormalizeOptions{
		ComposePath:       composePath,
		ResolveScriptURLs: true,
		ScriptSourceResolver: ScriptSourceResolverFunc(func(_ context.Context, source sources.Source) ([]byte, error) {
			gotLocation = source.Path
			return []byte("\xef\xbb\xbf  scheduler.timeout('once', 1000, main);  \n"), nil
		}),
	})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	wantLocation := filepath.Join(filepath.Dir(composePath), "scripts", "scheduler.js")
	if gotLocation != wantLocation {
		t.Fatalf("resolver location = %q, want %q", gotLocation, wantLocation)
	}
	scheduler := normalized.Agents[0].Scheduler
	if scheduler.Script != "scheduler.timeout('once', 1000, main);" || !scheduler.HasScript() {
		t.Fatalf("normalized scheduler = %#v", scheduler)
	}
}

func TestNormalizeSchedulerScriptURLValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		url  string
		want string
	}{
		{name: "unsupported scheme", url: "s3://bucket/scheduler.js", want: "scheme"},
		{name: "HTTP host required", url: "https:///scheduler.js", want: "host"},
		{name: "userinfo rejected", url: "https://user:secret@example.test/scheduler.js", want: "userinfo"},
		{name: "remote file authority", url: "file://server/scheduler.js", want: "authority"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := mustParseCompose(t, "name: invalid-url\nagents:\n  reviewer:\n    scheduler:\n      script:\n        provider: http\n        url: "+tc.url+"\n")
			_, err := Normalize(spec, NormalizeOptions{})
			if err == nil || !strings.Contains(err.Error(), "agents.reviewer.scheduler.script.url") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Normalize error = %v, want URL path and %q", err, tc.want)
			}
		})
	}
}

func TestNormalizeSchedulerScriptProviderMatchesLocation(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
		want string
	}{
		{name: "http provider with file URL", body: "provider: http\n        url: file:///tmp/scheduler.js", want: "must use http or https"},
		{name: "file provider with HTTP URL", body: "provider: file\n        path: https://example.test/scheduler.js", want: "must use a local path or file URL"},
		{name: "file provider with auth", body: "provider: file\n        path: ./scheduler.js\n        token: ${TOKEN}", want: "only supports path"},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := mustParseCompose(t, "name: invalid-provider-location\nagents:\n  reviewer:\n    scheduler:\n      script:\n        "+test.body+"\n")
			_, err := Normalize(spec, NormalizeOptions{})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Normalize error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestNormalizeRejectsSchedulerScriptURLWithTriggers(t *testing.T) {
	spec := mustParseCompose(t, `
name: mixed-url-scheduler
agents:
  reviewer:
    scheduler:
      script:
        provider: file
        path: ./scheduler.js
      triggers:
        - interval: 1h
`)
	_, err := Normalize(spec, NormalizeOptions{ComposePath: "/project/agent-compose.yml"})
	if err == nil || !strings.Contains(err.Error(), "script and triggers are mutually exclusive") {
		t.Fatalf("Normalize error = %v", err)
	}
}

func TestNormalizeRejectsInvalidResolvedSchedulerScriptContent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content []byte
		want    string
	}{
		{name: "invalid UTF-8", content: []byte{0xff}, want: "valid UTF-8"},
		{name: "empty", content: []byte(" \n\t"), want: "content is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := mustParseCompose(t, "name: invalid-content\nagents:\n  reviewer:\n    scheduler:\n      script:\n        provider: file\n        path: ./scheduler.js\n")
			_, err := Normalize(spec, NormalizeOptions{
				ComposePath:       "/project/agent-compose.yml",
				ResolveScriptURLs: true,
				ScriptSourceResolver: ScriptSourceResolverFunc(func(context.Context, sources.Source) ([]byte, error) {
					return tc.content, nil
				}),
			})
			if err == nil || !strings.Contains(err.Error(), "scheduler.script") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Normalize error = %v", err)
			}
		})
	}
}

func TestNormalizeTreatsBlankSchedulerScriptAsUnset(t *testing.T) {
	spec := mustParseCompose(t, `
name: blank-script
agents:
  reviewer:
    scheduler:
      script: "   "
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	scheduler := normalized.Agents[0].Scheduler
	if scheduler == nil {
		t.Fatalf("scheduler is nil")
		return
	}
	if scheduler.Script != "" {
		t.Fatalf("scheduler script = %q, want empty", scheduler.Script)
	}
	if got := len(scheduler.Triggers); got != 0 {
		t.Fatalf("scheduler triggers = %d, want 0", got)
	}
}

func TestNormalizeRejectsSchedulerScriptWithTriggers(t *testing.T) {
	spec := mustParseCompose(t, `
name: mixed-scheduler
agents:
  reviewer:
    scheduler:
      script: |
        scheduler.interval("hourly-review", "1h");
      triggers:
        - interval: 1h
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil {
		t.Fatalf("expected Normalize to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.scheduler") || !strings.Contains(got, "script") || !strings.Contains(got, "triggers") {
		t.Fatalf("error = %q, want scheduler script/triggers mutual exclusion error", got)
	}
}

func TestNormalizePreservesSchedulerTriggersWithoutScript(t *testing.T) {
	spec := mustParseCompose(t, `
name: trigger-scheduler
agents:
  reviewer:
    scheduler:
      triggers:
        - name: hourly-review
          interval: 1h
          prompt: review changes
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	scheduler := normalized.Agents[0].Scheduler
	if scheduler == nil {
		t.Fatalf("scheduler is nil")
		return
	}
	if scheduler.Script != "" {
		t.Fatalf("scheduler script = %q, want empty", scheduler.Script)
	}
	if got := len(scheduler.Triggers); got != 1 {
		t.Fatalf("scheduler triggers = %d, want 1", got)
	}
	if trigger := scheduler.Triggers[0]; trigger.Name != "hourly-review" || trigger.Kind != "interval" || trigger.Interval != "1h" || trigger.Prompt != "review changes" {
		t.Fatalf("scheduler trigger = %#v, want normalized interval trigger", trigger)
	}
}

func TestNormalizeSchedulerTriggerNameUniqueness(t *testing.T) {
	for _, tt := range []struct {
		name       string
		secondName string
	}{
		{name: "exact duplicate", secondName: "duplicate"},
		{name: "duplicate after trimming", secondName: `" duplicate "`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec := mustParseCompose(t, `
name: duplicate-trigger
agents:
  runner:
    scheduler:
      triggers:
        - name: duplicate
          interval: 1m
          prompt: review changes
        - name: `+tt.secondName+`
          interval: 2m
          prompt: review changes
`)

			_, err := Normalize(spec, NormalizeOptions{})
			if err == nil {
				t.Fatalf("expected Normalize to fail")
			}
			var validationErr *ValidationError
			if !errors.As(err, &validationErr) {
				t.Fatalf("Normalize error = %T %v, want ValidationError", err, err)
			}
			if got, want := validationErr.Path, "agents.runner.scheduler.triggers[1].name"; got != want {
				t.Fatalf("validation path = %q, want %q", got, want)
			}
			if got, want := validationErr.Message, `duplicate scheduler trigger name "duplicate"`; got != want {
				t.Fatalf("validation message = %q, want %q", got, want)
			}
		})
	}

	t.Run("unnamed triggers remain valid", func(t *testing.T) {
		spec := mustParseCompose(t, `
name: unnamed-triggers
agents:
  runner:
    scheduler:
      triggers:
        - interval: 1m
          prompt: review changes
        - interval: 2m
          prompt: review changes
`)

		normalized, err := Normalize(spec, NormalizeOptions{})
		if err != nil {
			t.Fatalf("Normalize returned error: %v", err)
		}
		if got := len(normalized.Agents[0].Scheduler.Triggers); got != 2 {
			t.Fatalf("scheduler trigger count = %d, want 2", got)
		}
	})
}

func TestNormalizeRejectsInvalidTriggerPayloads(t *testing.T) {
	tests := []struct {
		name      string
		trigger   string
		wantField string
	}{
		{name: "empty cron", trigger: `cron: ""`, wantField: "triggers[0].cron"},
		{name: "invalid cron", trigger: `cron: "not cron"`, wantField: "triggers[0].cron"},
		{name: "empty interval", trigger: `interval: ""`, wantField: "triggers[0].interval"},
		{name: "invalid interval", trigger: `interval: soon`, wantField: "triggers[0].interval"},
		{name: "zero interval", trigger: `interval: 0s`, wantField: "triggers[0].interval"},
		{name: "negative interval", trigger: `interval: -1s`, wantField: "triggers[0].interval"},
		{name: "empty timeout", trigger: `timeout: ""`, wantField: "triggers[0].timeout"},
		{name: "invalid timeout", trigger: `timeout: soon`, wantField: "triggers[0].timeout"},
		{name: "zero timeout", trigger: `timeout: 0s`, wantField: "triggers[0].timeout"},
		{name: "negative timeout", trigger: `timeout: -1s`, wantField: "triggers[0].timeout"},
		{name: "empty event topic", trigger: "event: {}", wantField: "triggers[0].event.topic"},
		{name: "blank event topic", trigger: `event: { topic: "" }`, wantField: "triggers[0].event.topic"},
		{name: "missing prompt", trigger: `interval: 1m`, wantField: "triggers[0].prompt"},
		{name: "blank prompt", trigger: "interval: 1m\n          prompt: \"   \"", wantField: "triggers[0].prompt"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := mustParseCompose(t, `
name: invalid-trigger-payload
agents:
  reviewer:
    scheduler:
      triggers:
        - `+tt.trigger+`
`)

			_, err := Normalize(spec, NormalizeOptions{})
			if err == nil {
				t.Fatalf("expected Normalize to fail")
			}
			if got := err.Error(); !strings.Contains(got, tt.wantField) {
				t.Fatalf("error = %q, want field %s", got, tt.wantField)
			}
		})
	}
}

func TestNormalizeRejectsTriggerWithoutKind(t *testing.T) {
	tests := []string{
		"{}",
		"{ name: hourly }",
		"{ prompt: run }",
		"{ name: hourly, prompt: run }",
	}

	for _, trigger := range tests {
		t.Run(trigger, func(t *testing.T) {
			spec := mustParseCompose(t, `
name: missing-trigger-kind
agents:
  reviewer:
    scheduler:
      triggers:
        - `+trigger+`
`)

			_, err := Normalize(spec, NormalizeOptions{})
			if err == nil {
				t.Fatalf("expected Normalize to fail")
			}
			if got := err.Error(); !strings.Contains(got, "agents.reviewer.scheduler.triggers[0]") {
				t.Fatalf("error = %q, want trigger path", got)
			}
		})
	}
}

func TestParseRejectsDuplicateAgentKeys(t *testing.T) {
	_, err := Parse([]byte(`
name: duplicate-agent
agents:
  reviewer:
    provider: codex
  reviewer:
    provider: codex
`))
	if err == nil {
		t.Fatalf("expected Parse to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer") || !strings.Contains(got, "duplicate") {
		t.Fatalf("error = %q, want duplicate agent path", got)
	}
}

func TestNormalizeResolvesAgentWorkspaceReference(t *testing.T) {
	spec := mustParseCompose(t, `
name: reference-workspace
workspaces:
  repo-root:
    provider: file
    path: .
agents:
  reviewer:
    provider: codex
    workspace:
      name: repo-root
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if normalized.Agents[0].Workspace == nil || normalized.Agents[0].Workspace.Provider != "file" || normalized.Agents[0].Workspace.Path != "." || normalized.Agents[0].Workspace.Name != "" {
		t.Fatalf("workspace = %#v", normalized.Agents[0].Workspace)
	}
}

func TestNormalizeDoesNotUseOnlyGlobalWorkspaceByDefault(t *testing.T) {
	spec := mustParseCompose(t, `
name: default-workspace
workspaces:
  repo-root:
    provider: file
    path: .
agents:
  reviewer:
    provider: codex
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if normalized.Agents[0].Workspace != nil {
		t.Fatalf("workspace = %#v, want nil", normalized.Agents[0].Workspace)
	}
}

func TestNormalizeAllowsOmittedAgentWorkspaceWithoutGlobals(t *testing.T) {
	spec, err := Parse([]byte(`
name: no-workspace
agents:
  reviewer:
    provider: codex
`))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if normalized.Agents[0].Workspace != nil {
		t.Fatalf("workspace = %#v, want nil", normalized.Agents[0].Workspace)
	}
}

func TestNormalizeRejectsEmptyAgentWorkspaceObject(t *testing.T) {
	spec := mustParseCompose(t, `
name: empty-workspace
workspaces:
  repo-root:
    provider: file
    path: .
agents:
  reviewer:
    provider: codex
    workspace: {}
`)

	_, err := Normalize(spec, NormalizeOptions{})
	if err == nil {
		t.Fatalf("expected Normalize to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.workspace") || !strings.Contains(got, "required") {
		t.Fatalf("error = %q, want empty workspace validation error", got)
	}
}

func TestNormalizeRejectsEmptyAgentWorkspaceObjectWithoutGlobals(t *testing.T) {
	spec, err := Parse([]byte(`
name: empty-workspace-no-globals
agents:
  reviewer:
    provider: codex
    workspace: {}
`))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}

	_, err = Normalize(spec, NormalizeOptions{})
	if err == nil {
		t.Fatalf("expected Normalize to fail")
	}
	if got := err.Error(); !strings.Contains(got, "agents.reviewer.workspace") || !strings.Contains(got, "required") {
		t.Fatalf("error = %q, want empty workspace validation error", got)
	}
}

func TestNormalizeAllowsNamedInlineAgentWorkspaceDefinition(t *testing.T) {
	spec := mustParseCompose(t, `
name: mixed-workspace
workspaces:
  repo-root:
    provider: file
    path: .
agents:
  reviewer:
    provider: codex
    workspace:
      name: repo-root
      provider: file
      path: .
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if normalized.Agents[0].Workspace == nil || normalized.Agents[0].Workspace.Name != "repo-root" || normalized.Agents[0].Workspace.Provider != "file" || normalized.Agents[0].Workspace.Path != "." {
		t.Fatalf("workspace = %#v", normalized.Agents[0].Workspace)
	}
}

func TestNormalizeAllowsOmittedAgentWorkspaceWithMultipleGlobals(t *testing.T) {
	spec := mustParseCompose(t, `
name: ambiguous-workspace
workspaces:
  repo-root:
    provider: file
    path: .
  docs-repo:
    provider: git
    url: https://example.test/docs.git
agents:
  reviewer:
    provider: codex
`)

	normalized, err := Normalize(spec, NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	if normalized.Agents[0].Workspace != nil {
		t.Fatalf("workspace = %#v, want nil", normalized.Agents[0].Workspace)
	}
}

func mustParseCompose(t *testing.T, raw string) *ProjectSpec {
	t.Helper()
	spec, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if len(spec.Workspaces) == 0 {
		spec.Workspaces = map[string]WorkspaceSpec{"default": {Provider: "file", Path: "."}}
	}
	return spec
}

// TestNormalizeRejectsRedactedValuePlaceholder pins the placeholder as reserved
// for every environment value, not only OctoBus tokens. A view the daemon
// returned hides a credential behind the placeholder; applying that view instead
// of patching it must fail loudly rather than persist eight asterisks as the
// credential.
func TestNormalizeRejectsRedactedValuePlaceholder(t *testing.T) {
	cases := []struct {
		name string
		spec string
		path string
	}{
		{
			name: "project variable",
			spec: "name: demo\nvariables:\n  OPENAI_API_KEY: '********'\n",
			path: "variables.OPENAI_API_KEY.value",
		},
		{
			name: "agent env",
			spec: "name: demo\nagents:\n  reviewer:\n    provider: codex\n    env:\n      DEEPSEEK_API_KEY: '********'\n",
			path: "agents.reviewer.env.DEEPSEEK_API_KEY.value",
		},
		{
			name: "mcp header",
			spec: "name: demo\nmcp_servers:\n  tools:\n    type: remote\n    transport: http\n    url: https://example.test/mcp\n    headers:\n      Authorization: '********'\n",
			path: "mcp_servers.tools.headers.Authorization.value",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := Parse([]byte(tc.spec))
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			_, err = Normalize(spec, NormalizeOptions{})
			var validationErr *ValidationError
			if !errors.As(err, &validationErr) {
				t.Fatalf("Normalize() error = %v, want a ValidationError", err)
			}
			if validationErr.Path != tc.path {
				t.Fatalf("Normalize() path = %q, want %q", validationErr.Path, tc.path)
			}
		})
	}
}

func TestNormalizeLocalWorkspacePathPreservesValidationContext(t *testing.T) {
	spec := &ProjectSpec{
		Name: "demo",
		Agents: map[string]AgentSpec{
			"worker": {Provider: "codex", Workspace: &WorkspaceSpec{Provider: "file", Path: " ../outside "}},
		},
	}
	_, err := Normalize(spec, NormalizeOptions{})
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) || validationErr.Path != "agents.worker.workspace.path" ||
		validationErr.Message != `local workspace path "../outside" escapes project root` {
		t.Fatalf("Normalize workspace error = %#v; want path validation with project root context", err)
	}
}
