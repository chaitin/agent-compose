package projects

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/compose"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/deployment"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func k8sControllerConfig() *appconfig.Config {
	return &appconfig.Config{
		DeploymentMode: deployment.ModeK8s,
		RuntimeDriver:  driverpkg.RuntimeDriverK8s,
	}
}

func findValidationIssue(issues []ValidationIssue, path, messagePart string) (ValidationIssue, bool) {
	for _, issue := range issues {
		if issue.Path == path && strings.Contains(issue.Message, messagePart) {
			return issue, true
		}
	}
	return ValidationIssue{}, false
}

func countValidationIssues(issues []ValidationIssue, path, messagePart string) int {
	count := 0
	for _, issue := range issues {
		if issue.Path == path && strings.Contains(issue.Message, messagePart) {
			count++
		}
	}
	return count
}

func TestControllerValidateProjectAppliesKubernetesDeploymentPolicy(t *testing.T) {
	tests := []struct {
		name        string
		raw         string
		wantPath    string
		wantMessage string
	}{
		{
			name: "explicit agent driver",
			raw: `
name: k8s-policy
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
			name: "bind mount",
			raw: `
name: k8s-policy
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
			name: "file workspace",
			raw: `
name: k8s-policy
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
			name: "local git workspace",
			raw: `
name: k8s-policy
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
			name: "local build context",
			raw: `
name: k8s-policy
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
			name: "retained runtime",
			raw: `
name: k8s-policy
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
			name: "local volume driver",
			raw: `
name: k8s-policy
volumes:
  data:
    driver: local
agents:
  worker:
    provider: codex
`,
			wantPath:    "volumes.data.driver",
			wantMessage: "not available in k8s deployment mode",
		},
		{
			name: "file skill",
			raw: `
name: k8s-policy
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
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			normalized := normalizedProjectFixture(t, tc.raw)
			controller := NewController(ControllerDependencies{
				Config:  k8sControllerConfig(),
				Store:   &controllerCoverageStore{},
				Volumes: &projectVolumeManagerStub{},
			})
			result, err := controller.ValidateProject(context.Background(), normalized, nil)
			if err != nil {
				t.Fatalf("ValidateProject returned error: %v", err)
			}
			if result.Valid {
				t.Fatalf("ValidateProject valid = true, issues = %#v", result.Issues)
			}
			issue, ok := findValidationIssue(result.Issues, tc.wantPath, tc.wantMessage)
			if !ok {
				t.Fatalf("issues = %#v, want path %q containing %q", result.Issues, tc.wantPath, tc.wantMessage)
			}
			if issue.Severity == ValidationSeverityWarning || issue.Reason != apierror.ReasonProjectSpecInvalid {
				t.Fatalf("issue = %#v, want error with project_spec_invalid reason", issue)
			}
			if tc.wantPath == "agents.worker.driver" {
				if count := countValidationIssues(result.Issues, tc.wantPath, "not supported in k8s deployment mode"); count != 1 {
					t.Fatalf("explicit driver reported %d times, want policy report once: %#v", count, result.Issues)
				}
			}
		})
	}
}

func TestControllerValidateProjectAllowsKubernetesProjectWithoutPolicyViolations(t *testing.T) {
	normalized := normalizedProjectFixture(t, `
name: k8s-allowed
workspaces:
  repo:
    provider: git
    url: https://git.example/repo.git
volumes:
  data:
    driver: k8s
agents:
  worker:
    provider: codex
    image: registry.example/guest:latest
    workspace:
      name: repo
    volumes:
      - type: volume
        source: data
        target: /data
    skills:
      - name: remote-skill
        provider: git
        url: git@github.com:owner/skill.git
`)
	controller := NewController(ControllerDependencies{
		Config:  k8sControllerConfig(),
		Store:   &controllerCoverageStore{},
		Volumes: &projectVolumeManagerStub{},
	})
	result, err := controller.ValidateProject(context.Background(), normalized, nil)
	if err != nil {
		t.Fatalf("ValidateProject returned error: %v", err)
	}
	for _, issue := range result.Issues {
		if issue.Path != "agents.worker.driver" || !strings.Contains(issue.Message, "not compiled") {
			t.Fatalf("unexpected issue: %#v", issue)
		}
	}
	if driverpkg.IsRuntimeDriverCompiled(driverpkg.RuntimeDriverK8s) {
		if !result.Valid || len(result.Issues) != 0 {
			t.Fatalf("validate = %#v, want valid without issues", result)
		}
	}
}

func TestControllerKubernetesApplyRejectsLocalPathsBeforeWrites(t *testing.T) {
	normalized := normalizedProjectFixture(t, `
name: k8s-apply-reject
agents:
  worker:
    provider: codex
    build:
      context: .
    volumes:
      - type: bind
        source: ./data
        target: /data
`)
	store := &compiledDriverBoundaryStore{}
	volumes := &projectVolumeManagerStub{}
	controller := NewController(ControllerDependencies{
		Config:  k8sControllerConfig(),
		Store:   store,
		Images:  pr551NoopImagesBackend{},
		Volumes: volumes,
	})
	result, err := controller.ApplyProject(context.Background(), ApplyRequest{Normalized: normalized})
	if err != nil {
		t.Fatalf("ApplyProject returned error: %v", err)
	}
	if result.Applied || result.Effect != apierror.EffectNotApplied {
		t.Fatalf("ApplyProject result = %#v, want not applied", result)
	}
	for _, path := range []string{"agents.worker.build", "agents.worker.volumes[0].source"} {
		if _, ok := findValidationIssue(result.Issues, path, "k8s deployment mode"); !ok {
			t.Fatalf("issues = %#v, want policy issue at %q", result.Issues, path)
		}
	}
	store.assertNoWrites(t)
	if len(volumes.ensureCalls) != 0 {
		t.Fatalf("apply created volumes: %#v", volumes.ensureCalls)
	}
}

func patchPolicyStore(t *testing.T) (*pr551Store, string, *compose.NormalizedProjectSpec) {
	t.Helper()
	parsed, err := compose.Parse([]byte(`
name: patch-policy
agents:
  worker:
    provider: codex
    image: guest:latest
`))
	if err != nil {
		t.Fatalf("parse current project: %v", err)
	}
	current, err := compose.Normalize(parsed, compose.NormalizeOptions{ComposePath: "/projects/patch/agent-compose.yaml"})
	if err != nil {
		t.Fatalf("normalize current project: %v", err)
	}
	hash, err := current.Hash()
	if err != nil {
		t.Fatalf("hash current project: %v", err)
	}
	specJSON, err := current.MarshalCanonicalJSON(false)
	if err != nil {
		t.Fatalf("marshal current project: %v", err)
	}
	store := &pr551Store{
		project: domain.ProjectRecord{
			ID:              "patch-project-1",
			Name:            "patch-policy",
			SourcePath:      "/projects/patch/agent-compose.yaml",
			CurrentRevision: 1,
		},
		revision: domain.ProjectRevisionRecord{
			ProjectID: "patch-project-1",
			Revision:  1,
			SpecHash:  hash,
			SpecJSON:  string(specJSON),
			CreatedAt: time.Now().UTC(),
		},
	}
	return store, hash, current
}

func TestControllerPatchProjectRunsDeploymentPolicyBeforeWrites(t *testing.T) {
	tests := []struct {
		name        string
		raw         string
		wantPath    string
		wantMessage string
	}{
		{
			name: "file workspace and build",
			raw: `
name: patch-policy
agents:
  worker:
    provider: codex
    image: guest:latest
    build:
      context: .
    workspace:
      provider: file
      path: ./data
      mode: copy
`,
			wantPath:    "agents.worker.workspace.provider",
			wantMessage: "file workspaces",
		},
		{
			name: "local volume driver",
			raw: `
name: patch-policy
volumes:
  data:
    driver: local
agents:
  worker:
    provider: codex
    image: guest:latest
`,
			wantPath:    "volumes.data.driver",
			wantMessage: "not available in k8s deployment mode",
		},
		{
			name: "explicit agent driver",
			raw: `
name: patch-policy
agents:
  worker:
    provider: codex
    image: guest:latest
    driver:
      docker: {}
`,
			wantPath:    "agents.worker.driver",
			wantMessage: "not supported in k8s deployment mode",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, hash, _ := patchPolicyStore(t)
			submitted, err := compose.Parse([]byte(tc.raw))
			if err != nil {
				t.Fatalf("parse patch candidate: %v", err)
			}
			controller := NewController(ControllerDependencies{
				Config:  k8sControllerConfig(),
				Store:   store,
				Images:  pr551NoopImagesBackend{},
				Volumes: &projectVolumeManagerStub{},
			})
			result, err := controller.PatchProject(context.Background(), PatchRequest{
				Project:                 ProjectRefByName("patch-policy"),
				ExpectedCurrentSpecHash: hash,
				Spec:                    submitted,
			})
			if err != nil {
				t.Fatalf("PatchProject returned error: %v", err)
			}
			if result.Applied || result.Effect != apierror.EffectNotApplied {
				t.Fatalf("PatchProject result = %#v, want not applied", result)
			}
			if _, ok := findValidationIssue(result.Issues, tc.wantPath, tc.wantMessage); !ok {
				t.Fatalf("issues = %#v, want path %q containing %q", result.Issues, tc.wantPath, tc.wantMessage)
			}
			if store.project.CurrentRevision != 1 || store.project.SpecHash != "" || store.revision.SpecHash != hash {
				t.Fatalf("store state changed after rejected patch: project=%#v revision=%#v", store.project, store.revision)
			}
		})
	}
}

func TestControllerDockerDeploymentInheritsDaemonDriverForValidation(t *testing.T) {
	normalized := normalizedProjectFixture(t, `
name: docker-inherit-driver
agents:
  worker:
    provider: codex
    image: guest:latest
    workspace:
      provider: file
      path: ./data
      mode: mount
`)

	t.Run("nil config defaults to docker and allows mount", func(t *testing.T) {
		controller := NewController(ControllerDependencies{Store: &controllerCoverageStore{}})
		result, err := controller.ValidateProject(context.Background(), normalized, nil)
		if err != nil {
			t.Fatalf("ValidateProject returned error: %v", err)
		}
		if !result.Valid {
			t.Fatalf("ValidateProject valid = false, issues = %#v", result.Issues)
		}
	})

	t.Run("boxlite daemon default rejects workspace mount", func(t *testing.T) {
		controller := NewController(ControllerDependencies{
			Config: &appconfig.Config{RuntimeDriver: driverpkg.RuntimeDriverBoxlite},
			Store:  &controllerCoverageStore{},
		})
		result, err := controller.ValidateProject(context.Background(), normalized, nil)
		if err != nil {
			t.Fatalf("ValidateProject returned error: %v", err)
		}
		if result.Valid {
			t.Fatalf("ValidateProject valid = true, issues = %#v", result.Issues)
		}
		issue, ok := findValidationIssue(result.Issues, "agents.worker.workspace.mode", "only supported by the docker driver")
		if !ok || issue.Reason != apierror.ReasonProjectSpecInvalid {
			t.Fatalf("issues = %#v, want workspace.mode rejection", result.Issues)
		}
	})
}

func TestControllerKubernetesDeploymentReportsPolicyWarnings(t *testing.T) {
	normalized := normalizedProjectFixture(t, `
name: k8s-warning
workspaces:
  local:
    provider: file
    path: ./data
agents:
  worker:
    provider: codex
    image: guest:latest
`)
	controller := NewController(ControllerDependencies{
		Config:  k8sControllerConfig(),
		Store:   &controllerCoverageStore{},
		Volumes: &projectVolumeManagerStub{},
	})
	result, err := controller.ValidateProject(context.Background(), normalized, nil)
	if err != nil {
		t.Fatalf("ValidateProject returned error: %v", err)
	}
	warning, ok := findValidationIssue(result.Issues, "workspaces.local", "not used by any agent")
	if !ok {
		t.Fatalf("issues = %#v, want unused workspace warning", result.Issues)
	}
	if warning.Severity != ValidationSeverityWarning || warning.Reason != apierror.ReasonUnspecified {
		t.Fatalf("warning = %#v", warning)
	}
	if HasValidationErrors(result.Issues) && driverpkg.IsRuntimeDriverCompiled(driverpkg.RuntimeDriverK8s) {
		t.Fatalf("policy warning made project invalid: %#v", result.Issues)
	}
}
