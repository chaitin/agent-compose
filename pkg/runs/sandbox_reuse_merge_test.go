package runs

import (
	"context"
	"testing"

	"github.com/chaitin/agent-compose/pkg/capabilities"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/workspaces"
)

func TestEnsureProjectRunSandboxReusePersistsMergedEnvAndTagsBeforeEnsureReload(t *testing.T) {
	for _, tc := range []struct {
		name          string
		initialStatus string
	}{
		{name: "running_refresh", initialStatus: domain.VMStatusRunning},
		{name: "stopped_resume", initialStatus: domain.VMStatusStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newControllerRunFixture(t)
			fixture.controller.cap = fakeCapabilityProvider{target: "cap-proxy.internal:9000"}
			// Use a real Provisioner so Ensure reloads the sandbox from the store
			// and replaces *sandbox with the persisted record (the exact path that
			// previously wiped in-memory EnvItems/Summary.Tags merges).
			fixture.lifecycle.WorkspaceEnsurer = workspaces.NewProvisioner(fixture.config, fixture.configDB, fixture.store)
			run := persistControllerFixtureRun(t, fixture, domain.ProjectRunRecord{
				RunID:       "run-reuse-merge-" + tc.name,
				ProjectID:   "project-1",
				ProjectName: "Project",
				AgentID:     "agent-1",
				AgentName:   "worker",
				Driver:      driverpkg.RuntimeDriverDocker,
				ImageRef:    "guest:latest",
			})
			sandbox, err := fixture.store.CreateSandbox(
				fixture.ctx,
				"reuse merge "+tc.name,
				"",
				driverpkg.RuntimeDriverDocker,
				"guest:latest",
				"",
				domain.SandboxTypeManual,
				nil,
				[]domain.SandboxEnvVar{{Name: "EXISTING_ENV", Value: "1"}},
				[]domain.SandboxTag{{Name: "existing_tag", Value: "keep"}},
			)
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			sandbox.Summary.VMStatus = tc.initialStatus
			if err := fixture.store.UpdateSandbox(fixture.ctx, sandbox); err != nil {
				t.Fatalf("UpdateSandbox: %v", err)
			}

			result, err := fixture.controller.ensureProjectRunSandbox(
				context.Background(),
				run,
				Preparation{CapsetIDs: []string{"capset-merged"}},
				RunAgentRequest{SandboxID: sandbox.Summary.ID},
			)
			if err != nil {
				t.Fatalf("ensureProjectRunSandbox: %v", err)
			}

			assertHasTag := func(tags []domain.SandboxTag, name, want string) {
				t.Helper()
				for _, tag := range tags {
					if tag.Name == name && tag.Value == want {
						return
					}
				}
				t.Fatalf("tags = %#v, missing %s=%s", tags, name, want)
			}
			assertMergedEnv := func(label string, envItems []domain.SandboxEnvVar) {
				t.Helper()
				env := domain.SandboxEnvMap(envItems)
				if got := env["EXISTING_ENV"]; got != "1" {
					t.Fatalf("%s EXISTING_ENV = %q, want 1", label, got)
				}
				if got := env[capabilities.ProxyTargetEnvName]; got != "cap-proxy.internal:9000" {
					t.Fatalf("%s %s = %q, want cap-proxy.internal:9000", label, capabilities.ProxyTargetEnvName, got)
				}
				if got := env[capabilities.SandboxTokenEnvName]; got == "" {
					t.Fatalf("%s %s is empty, want generated capability token", label, capabilities.SandboxTokenEnvName)
				}
			}

			if result.Sandbox.Summary.VMStatus != domain.VMStatusRunning {
				t.Fatalf("result VMStatus = %q, want RUNNING", result.Sandbox.Summary.VMStatus)
			}
			assertHasTag(result.Sandbox.Summary.Tags, "existing_tag", "keep")
			assertHasTag(result.Sandbox.Summary.Tags, capabilities.CapsetTagName, "capset-merged")
			assertHasTag(result.Sandbox.Summary.Tags, "project", "project-1")
			assertMergedEnv("result", result.Sandbox.EnvItems)

			persisted, err := fixture.store.GetSandbox(fixture.ctx, sandbox.Summary.ID)
			if err != nil {
				t.Fatalf("GetSandbox: %v", err)
			}
			if persisted.Summary.VMStatus != domain.VMStatusRunning {
				t.Fatalf("persisted VMStatus = %q, want RUNNING", persisted.Summary.VMStatus)
			}
			assertHasTag(persisted.Summary.Tags, "existing_tag", "keep")
			assertHasTag(persisted.Summary.Tags, capabilities.CapsetTagName, "capset-merged")
			assertHasTag(persisted.Summary.Tags, "project", "project-1")
			assertMergedEnv("persisted", persisted.EnvItems)
		})
	}
}
