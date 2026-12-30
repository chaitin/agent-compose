package runs

import (
	"context"
	"testing"

	"github.com/chaitin/agent-compose/pkg/capabilities"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/workspaces"
)

type recordingReuseNotifier struct {
	updated   []*domain.SandboxSummary
	events    []domain.SandboxEvent
	dashboard []string
}

func (n *recordingReuseNotifier) PublishSandboxUpdated(summary *domain.SandboxSummary) {
	if summary != nil {
		cp := *summary
		n.updated = append(n.updated, &cp)
	}
}

func (n *recordingReuseNotifier) PublishEventAdded(_ string, event domain.SandboxEvent) {
	n.events = append(n.events, event)
}

func (n *recordingReuseNotifier) NotifyDashboard(reason string) {
	n.dashboard = append(n.dashboard, reason)
}

type recordingReuseTopicBus struct {
	events []domain.SchedulerTopicEvent
}

func (b *recordingReuseTopicBus) Publish(event domain.SchedulerTopicEvent) bool {
	b.events = append(b.events, event)
	return true
}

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
			notifier := &recordingReuseNotifier{}
			bus := &recordingReuseTopicBus{}
			fixture.lifecycle.Notifier = notifier
			fixture.controller.bus = bus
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

			storedRun, err := fixture.configDB.GetProjectRun(fixture.ctx, run.RunID)
			if err != nil || storedRun.Driver != sandbox.Summary.Driver {
				t.Fatalf("stored run driver = %q, %v; want sandbox driver %q", storedRun.Driver, err, sandbox.Summary.Driver)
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

			if len(notifier.updated) != 1 || notifier.updated[0].ID != sandbox.Summary.ID {
				t.Fatalf("PublishSandboxUpdated = %#v, want 1 update for %s", notifier.updated, sandbox.Summary.ID)
			}
			if len(notifier.dashboard) != 1 || notifier.dashboard[0] != "sandbox_updated" {
				t.Fatalf("NotifyDashboard = %#v, want [sandbox_updated]", notifier.dashboard)
			}
			if len(notifier.events) != 1 || notifier.events[0].Type != "sandbox.resumed" || notifier.events[0].Message != "sandbox resumed for project run" {
				t.Fatalf("PublishEventAdded = %#v, want 1 sandbox.resumed event", notifier.events)
			}
			storedEvents, err := fixture.store.ListEvents(fixture.ctx, sandbox.Summary.ID)
			if err != nil {
				t.Fatalf("ListEvents: %v", err)
			}
			foundStoredResumed := false
			for _, ev := range storedEvents {
				if ev.Type == "sandbox.resumed" && ev.Message == "sandbox resumed for project run" {
					foundStoredResumed = true
					break
				}
			}
			if !foundStoredResumed {
				t.Fatalf("stored events = %#v, want persisted sandbox.resumed event", storedEvents)
			}
			if len(bus.events) != 1 || bus.events[0].Topic != "agent-compose.sandbox.resumed" || bus.events[0].PublisherProjectID != run.ProjectID {
				t.Fatalf("bus events = %#v, want 1 agent-compose.sandbox.resumed topic for project %s", bus.events, run.ProjectID)
			}
			var _ sandboxes.LifecycleNotifier = notifier
		})
	}
}
