package deployment

import (
	"strings"
	"testing"

	"github.com/chaitin/agent-compose/pkg/compose"
)

func normalizeProjectSpec(t *testing.T, raw string) *compose.NormalizedProjectSpec {
	t.Helper()
	parsed, err := compose.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse compose: %v", err)
	}
	normalized, err := compose.Normalize(parsed, compose.NormalizeOptions{ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatalf("normalize compose: %v", err)
	}
	return normalized
}

func findProblem(problems []Problem, path string) (Problem, bool) {
	for _, problem := range problems {
		if problem.Path == path {
			return problem, true
		}
	}
	return Problem{}, false
}

func assertProblem(t *testing.T, problems []Problem, path, messageContains string, warning bool) {
	t.Helper()
	problem, ok := findProblem(problems, path)
	if !ok {
		t.Fatalf("problems = %#v, want problem at %q", problems, path)
	}
	if problem.Warning != warning {
		t.Fatalf("problem at %q warning = %t, want %t (%#v)", path, problem.Warning, warning, problem)
	}
	if !strings.Contains(problem.Message, messageContains) {
		t.Fatalf("problem at %q message = %q, want it to contain %q", path, problem.Message, messageContains)
	}
}

func TestVolumeDriverPolicy(t *testing.T) {
	if got := DefaultVolumeDriver(""); got != "local" {
		t.Fatalf("DefaultVolumeDriver(\"\") = %q, want local", got)
	}
	if got := DefaultVolumeDriver(ModeDocker); got != "local" {
		t.Fatalf("DefaultVolumeDriver(docker) = %q, want local", got)
	}
	if got := DefaultVolumeDriver(ModeK8s); got != "k8s" {
		t.Fatalf("DefaultVolumeDriver(k8s) = %q, want k8s", got)
	}

	dockerAllowed := AllowedVolumeDrivers(ModeDocker)
	if len(dockerAllowed) != 1 || dockerAllowed[0] != "local" {
		t.Fatalf("AllowedVolumeDrivers(docker) = %#v, want [local]", dockerAllowed)
	}
	dockerAllowed[0] = "mutated"
	if again := AllowedVolumeDrivers(ModeDocker); len(again) != 1 || again[0] != "local" {
		t.Fatalf("AllowedVolumeDrivers returns shared backing array: %#v", again)
	}
	k8sAllowed := AllowedVolumeDrivers(ModeK8s)
	if len(k8sAllowed) != 1 || k8sAllowed[0] != "k8s" {
		t.Fatalf("AllowedVolumeDrivers(k8s) = %#v, want [k8s]", k8sAllowed)
	}

	allowedCases := []struct {
		mode   Mode
		driver string
		want   bool
	}{
		{ModeDocker, "local", true},
		{ModeDocker, "k8s", false},
		{ModeK8s, "k8s", true},
		{ModeK8s, "local", false},
		{"", "local", true},
		{ModeDocker, "", false},
		{ModeDocker, "unknown", false},
	}
	for _, tc := range allowedCases {
		if got := VolumeDriverAllowed(tc.mode, tc.driver); got != tc.want {
			t.Errorf("VolumeDriverAllowed(%q, %q) = %t, want %t", tc.mode, tc.driver, got, tc.want)
		}
	}

	resolveCases := []struct {
		name     string
		mode     Mode
		declared string
		want     string
		wantErr  bool
	}{
		{name: "docker inherits local", mode: ModeDocker, declared: "", want: "local"},
		{name: "docker explicit local", mode: ModeDocker, declared: "local", want: "local"},
		{name: "docker trims and lowercases", mode: ModeDocker, declared: " LOCAL ", want: "local"},
		{name: "docker rejects k8s", mode: ModeDocker, declared: "k8s", wantErr: true},
		{name: "docker rejects unknown", mode: ModeDocker, declared: "gpu", wantErr: true},
		{name: "k8s inherits k8s", mode: ModeK8s, declared: "", want: "k8s"},
		{name: "k8s explicit k8s", mode: ModeK8s, declared: "k8s", want: "k8s"},
		{name: "k8s rejects local", mode: ModeK8s, declared: "local", wantErr: true},
		{name: "k8s rejects unknown", mode: ModeK8s, declared: "gpu", wantErr: true},
	}
	for _, tc := range resolveCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveVolumeDriver(tc.mode, tc.declared)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ResolveVolumeDriver(%q, %q) = %q, want error", tc.mode, tc.declared, got)
				}
				if tc.mode.Effective() == ModeK8s && !strings.Contains(err.Error(), "k8s deployment mode") {
					t.Fatalf("error = %q, want deployment mode context", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveVolumeDriver(%q, %q) returned error: %v", tc.mode, tc.declared, err)
			}
			if got != tc.want {
				t.Fatalf("ResolveVolumeDriver(%q, %q) = %q, want %q", tc.mode, tc.declared, got, tc.want)
			}
		})
	}
}

func TestValidateProjectNilSpec(t *testing.T) {
	if problems := ValidateProject(ModeK8s, nil); len(problems) != 0 {
		t.Fatalf("ValidateProject(nil) = %#v, want none", problems)
	}
}

func TestValidateProjectDockerAllowsLocalConfiguration(t *testing.T) {
	spec := normalizeProjectSpec(t, `
name: docker-local
workspaces:
  local:
    provider: file
    path: ./data
volumes:
  data:
    driver: local
  inherited: {}
agents:
  worker:
    provider: codex
    image: guest:latest
    build:
      context: .
    driver:
      docker: {}
    policy:
      stopped_runtime_policy: retain
    workspace:
      name: local
    volumes:
      - type: bind
        source: ./cache
        target: /cache
    skills:
      - name: local-skill
        provider: file
        path: ./skills/local
      - name: git-skill
        provider: git
        url: /tmp/skills-repo
`)
	if problems := ValidateProject(ModeDocker, spec); len(problems) != 0 {
		t.Fatalf("ValidateProject(docker) = %#v, want none", problems)
	}
	if problems := ValidateProject("", spec); len(problems) != 0 {
		t.Fatalf("ValidateProject(zero mode) = %#v, want none", problems)
	}
}

func TestValidateProjectDockerRejectsUnsupportedVolumeDrivers(t *testing.T) {
	spec := normalizeProjectSpec(t, `
name: docker-volumes
volumes:
  cluster:
    driver: k8s
  unknown:
    driver: nfs
  local:
    driver: local
`)
	problems := ValidateProject(ModeDocker, spec)
	assertProblem(t, problems, "volumes.cluster.driver", "not available in docker deployment mode", false)
	assertProblem(t, problems, "volumes.unknown.driver", "not available in docker deployment mode", false)
	if _, ok := findProblem(problems, "volumes.local.driver"); ok {
		t.Fatalf("volumes.local.driver unexpectedly rejected: %#v", problems)
	}
}

func TestValidateProjectKubernetesRejectsAgentLocalConfiguration(t *testing.T) {
	tests := []struct {
		name        string
		raw         string
		wantPath    string
		wantMessage string
	}{
		{
			name: "explicit docker driver",
			raw: `
name: k8s-driver
agents:
  worker:
    provider: codex
    driver:
      docker: {}
`,
			wantPath:    "agents.worker.driver",
			wantMessage: "not supported in k8s deployment mode",
		},
		{
			name: "explicit boxlite driver",
			raw: `
name: k8s-boxlite
agents:
  worker:
    provider: codex
    driver:
      boxlite: {}
`,
			wantPath:    "agents.worker.driver",
			wantMessage: "not supported in k8s deployment mode",
		},
		{
			name: "explicit microsandbox driver",
			raw: `
name: k8s-microsandbox
agents:
  worker:
    provider: codex
    driver:
      microsandbox: {}
`,
			wantPath:    "agents.worker.driver",
			wantMessage: "not supported in k8s deployment mode",
		},
		{
			name: "local build context",
			raw: `
name: k8s-build
agents:
  worker:
    provider: codex
    build:
      context: .
`,
			wantPath:    "agents.worker.build",
			wantMessage: "local image builds",
		},
		{
			name: "stopped runtime retain",
			raw: `
name: k8s-retain
agents:
  worker:
    provider: codex
    policy:
      stopped_runtime_policy: retain
`,
			wantPath:    "agents.worker.policy.stopped_runtime_policy",
			wantMessage: "retain is not supported",
		},
		{
			name: "bind mount",
			raw: `
name: k8s-bind
agents:
  worker:
    provider: codex
    volumes:
      - type: bind
        source: ./data
        target: /data
`,
			wantPath:    "agents.worker.volumes[0].source",
			wantMessage: "bind mounts",
		},
		{
			name: "file workspace copy",
			raw: `
name: k8s-file-workspace
agents:
  worker:
    provider: codex
    workspace:
      provider: file
      path: ./data
      mode: copy
`,
			wantPath:    "agents.worker.workspace.provider",
			wantMessage: "file workspaces",
		},
		{
			name: "file workspace mount",
			raw: `
name: k8s-file-mount-workspace
agents:
  worker:
    provider: codex
    workspace:
      provider: file
      path: ./data
      mode: mount
`,
			wantPath:    "agents.worker.workspace.provider",
			wantMessage: "file workspaces",
		},
		{
			name: "absolute local git workspace URL",
			raw: `
name: k8s-local-git-workspace
agents:
  worker:
    provider: codex
    workspace:
      provider: git
      url: /srv/repo.git
`,
			wantPath:    "agents.worker.workspace.url",
			wantMessage: "local content",
		},
		{
			name: "relative local git workspace URL",
			raw: `
name: k8s-relative-git-workspace
agents:
  worker:
    provider: codex
    workspace:
      provider: git
      url: ./repo.git
`,
			wantPath:    "agents.worker.workspace.url",
			wantMessage: "local content",
		},
		{
			name: "file scheme workspace URL",
			raw: `
name: k8s-file-url-workspace
agents:
  worker:
    provider: codex
    workspace:
      provider: git
      url: file:///srv/repo.git
`,
			wantPath:    "agents.worker.workspace.url",
			wantMessage: "local content",
		},
		{
			name: "file skill",
			raw: `
name: k8s-file-skill
agents:
  worker:
    provider: codex
    skills:
      - name: local-skill
        provider: file
        path: ./skills/local
`,
			wantPath:    "agents.worker.skills[0].provider",
			wantMessage: "file skills",
		},
		{
			name: "local git skill URL",
			raw: `
name: k8s-local-git-skill
agents:
  worker:
    provider: codex
    skills:
      - name: local-skill
        provider: git
        url: /tmp/skills
`,
			wantPath:    "agents.worker.skills[0].url",
			wantMessage: "local content",
		},
		{
			name: "file scheme http skill",
			raw: `
name: k8s-file-url-skill
agents:
  worker:
    provider: codex
    skills:
      - name: local-skill
        provider: http
        url: file:///tmp/skills.zip
        format: zip
`,
			wantPath:    "agents.worker.skills[0].url",
			wantMessage: "local content",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := normalizeProjectSpec(t, tc.raw)
			problems := ValidateProject(ModeK8s, spec)
			assertProblem(t, problems, tc.wantPath, tc.wantMessage, false)
		})
	}
}

func TestValidateProjectKubernetesRejectsLocalVolumeDriver(t *testing.T) {
	spec := normalizeProjectSpec(t, `
name: k8s-volumes
volumes:
  data:
    driver: local
  cluster:
    driver: k8s
  unknown:
    driver: nfs
  inherited: {}
`)
	problems := ValidateProject(ModeK8s, spec)
	assertProblem(t, problems, "volumes.data.driver", "not available in k8s deployment mode", false)
	assertProblem(t, problems, "volumes.unknown.driver", "not available in k8s deployment mode", false)
	if _, ok := findProblem(problems, "volumes.cluster.driver"); ok {
		t.Fatalf("volumes.cluster.driver unexpectedly rejected: %#v", problems)
	}
	if _, ok := findProblem(problems, "volumes.inherited.driver"); ok {
		t.Fatalf("inherited volume driver unexpectedly rejected: %#v", problems)
	}
}

func TestValidateProjectKubernetesAllowsRemoteConfiguration(t *testing.T) {
	spec := normalizeProjectSpec(t, `
name: k8s-remote
env_file:
  - .env
workspaces:
  repo:
    provider: git
    url: git@github.com:owner/repo.git
    target: src
volumes:
  data:
    driver: k8s
  inherited: {}
agents:
  worker:
    provider: codex
    image: registry.example/guest:latest
    system_prompt: "Work from the remote repository."
    policy:
      stopped_runtime_policy: remove
    workspace:
      name: repo
    volumes:
      - type: volume
        source: data
        target: /data
    skills:
      - name: scp-skill
        provider: git
        url: git@github.com:owner/skill.git
      - name: https-skill
        provider: git
        url: https://git.example/skill.git
      - name: ssh-skill
        provider: git
        url: ssh://git@git.example/skill.git
      - name: http-skill
        provider: http
        url: https://example.com/skill.zip
        format: zip
    scheduler:
      script:
        provider: file
        path: ./scripts/run.js
    mcp_servers:
      - name: local-tools
        type: local
        command: ./tool-server
`)
	if problems := ValidateProject(ModeK8s, spec); len(problems) != 0 {
		t.Fatalf("ValidateProject(k8s) = %#v, want none", problems)
	}
}

func TestValidateProjectTopLevelLocalWorkspacesWarnWhenUnused(t *testing.T) {
	spec := normalizeProjectSpec(t, `
name: k8s-unused-workspaces
workspaces:
  file-local:
    provider: file
    path: ./data
    mode: mount
  git-local:
    provider: git
    url: ./repo.git
  remote:
    provider: git
    url: https://git.example/repo.git
agents:
  worker:
    provider: codex
`)
	problems := ValidateProject(ModeK8s, spec)
	if len(problems) != 2 {
		t.Fatalf("problems = %#v, want two warnings", problems)
	}
	assertProblem(t, problems, "workspaces.file-local", "not used by any agent", true)
	assertProblem(t, problems, "workspaces.git-local", "not used by any agent", true)
	if _, ok := findProblem(problems, "workspaces.remote"); ok {
		t.Fatalf("remote workspace unexpectedly reported: %#v", problems)
	}
}

func TestValidateProjectTopLevelLocalWorkspacesErrorWhenReferenced(t *testing.T) {
	spec := normalizeProjectSpec(t, `
name: k8s-used-workspaces
workspaces:
  file-local:
    provider: file
    path: ./data
    mode: mount
  git-local:
    provider: git
    url: ./repo.git
  unused-local:
    provider: file
    path: ./unused
agents:
  file-worker:
    provider: codex
    workspace:
      name: file-local
  git-worker:
    provider: codex
    workspace:
      name: git-local
`)
	problems := ValidateProject(ModeK8s, spec)
	assertProblem(t, problems, "workspaces.file-local.provider", "file workspaces", false)
	assertProblem(t, problems, "workspaces.git-local.url", "local content", false)
	assertProblem(t, problems, "workspaces.unused-local", "not used by any agent", true)

	var agentWorkspaceProblems int
	for _, problem := range problems {
		if strings.HasPrefix(problem.Path, "agents.") && strings.Contains(problem.Path, ".workspace") {
			agentWorkspaceProblems++
		}
	}
	if agentWorkspaceProblems != 0 {
		t.Fatalf("used top-level workspaces also reported on agents: %#v", problems)
	}
}

func TestValidateProjectKubernetesReportsAllAgentProblems(t *testing.T) {
	spec := normalizeProjectSpec(t, `
name: k8s-multiple
agents:
  worker:
    provider: codex
    driver:
      docker: {}
    build:
      context: .
    policy:
      stopped_runtime_policy: retain
    volumes:
      - type: bind
        source: ./data
        target: /data
    workspace:
      provider: file
      path: ./data
    skills:
      - name: local-skill
        provider: file
        path: ./skills/local
`)
	problems := ValidateProject(ModeK8s, spec)
	for _, path := range []string{
		"agents.worker.driver",
		"agents.worker.build",
		"agents.worker.policy.stopped_runtime_policy",
		"agents.worker.volumes[0].source",
		"agents.worker.workspace.provider",
		"agents.worker.skills[0].provider",
	} {
		if _, ok := findProblem(problems, path); !ok {
			t.Errorf("missing problem at %q in %#v", path, problems)
		}
	}
}
