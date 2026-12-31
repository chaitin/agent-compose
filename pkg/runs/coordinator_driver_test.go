package runs

import (
	"context"
	"errors"
	"strings"
	"testing"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/deployment"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

const agentWithoutDriverSpec = `{"name":"project","agents":[{"name":"worker","provider":"codex","enabled":true}]}`

func withAgentDriverSpec(driver string) string {
	return `{"name":"project","agents":[{"name":"worker","provider":"codex","driver":{"name":"` + driver + `"},"enabled":true}]}`
}

func newCoordinatorDriverStore(specJSON, projectAgentDriver string) *fakeRunStore {
	return &fakeRunStore{
		project: domain.ProjectRecord{ID: "project-1", Name: "Project", CurrentRevision: 1},
		revision: domain.ProjectRevisionRecord{
			ProjectID: "project-1", Revision: 1, SpecJSON: specJSON,
		},
		projectAgent: domain.ProjectAgentRecord{
			ProjectID: "project-1", AgentName: "worker", ID: "agent-1",
			Driver: projectAgentDriver, Image: "guest:latest",
		},
		agent: domain.AgentDefinition{ID: "agent-1", Enabled: true, Provider: "codex"},
		runs:  map[string]domain.ProjectRunRecord{},
	}
}

func newDriverTestCoordinator(store *fakeRunStore, config *appconfig.Config) *Coordinator {
	return NewCoordinator(store, func(projectID, agentName, source, idempotencyKey string) (string, error) {
		return strings.Join([]string{projectID, agentName, source, idempotencyKey}, ":"), nil
	}).WithConfig(config)
}

func TestCoordinatorBeginRunResolvesAndPersistsEffectiveDriver(t *testing.T) {
	tests := []struct {
		name               string
		spec               string
		projectAgentDriver string
		config             *appconfig.Config
		requestDriver      string
		want               string
	}{
		{
			name:               "request driver wins over agent and project agent",
			spec:               withAgentDriverSpec("boxlite"),
			projectAgentDriver: "docker",
			config:             &appconfig.Config{RuntimeDriver: "docker"},
			requestDriver:      "msb",
			want:               "microsandbox",
		},
		{
			name:               "agent driver wins over project agent",
			spec:               withAgentDriverSpec("boxlite"),
			projectAgentDriver: "microsandbox",
			config:             &appconfig.Config{RuntimeDriver: "docker"},
			want:               "boxlite",
		},
		{
			name:               "project agent driver wins over daemon default",
			spec:               agentWithoutDriverSpec,
			projectAgentDriver: "microsandbox",
			config:             &appconfig.Config{RuntimeDriver: "docker"},
			want:               "microsandbox",
		},
		{
			name:   "omitted driver inherits the daemon default",
			spec:   agentWithoutDriverSpec,
			config: &appconfig.Config{RuntimeDriver: "boxlite"},
			want:   "boxlite",
		},
		{
			name: "nil config uses the docker default",
			spec: agentWithoutDriverSpec,
			want: "docker",
		},
		{
			name:          "driver alias is normalized before persistence",
			spec:          agentWithoutDriverSpec,
			config:        &appconfig.Config{RuntimeDriver: "docker"},
			requestDriver: "docker-engine",
			want:          "docker",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := newCoordinatorDriverStore(test.spec, test.projectAgentDriver)
			coordinator := newDriverTestCoordinator(store, test.config)
			run, err := coordinator.BeginRun(context.Background(), StartRequest{
				ProjectID:       store.project.ID,
				AgentName:       store.projectAgent.AgentName,
				Source:          domain.ProjectRunSourceAPI,
				ClientRequestID: "driver-request",
				Driver:          test.requestDriver,
			})
			if err != nil {
				t.Fatalf("BeginRun returned error: %v", err)
			}
			if run.Driver != test.want {
				t.Fatalf("run driver = %q, want %q", run.Driver, test.want)
			}
			persisted, ok := store.runs[run.RunID]
			if !ok || persisted.Driver != test.want {
				t.Fatalf("persisted run = %#v, want driver %q", persisted, test.want)
			}
		})
	}
}

func TestCoordinatorBeginRunRejectsDriverForDeploymentMode(t *testing.T) {
	tests := []struct {
		name          string
		spec          string
		projectAgent  string
		config        *appconfig.Config
		requestDriver string
		wantErr       string
	}{
		{
			name:          "docker mode rejects explicit k8s request driver",
			spec:          agentWithoutDriverSpec,
			config:        &appconfig.Config{RuntimeDriver: "docker"},
			requestDriver: "k8s",
			wantErr:       "deployment mode",
		},
		{
			name:    "docker mode rejects explicit k8s agent driver",
			spec:    withAgentDriverSpec("k8s"),
			config:  &appconfig.Config{RuntimeDriver: "docker"},
			wantErr: "deployment mode",
		},
		{
			name:          "k8s mode rejects explicit request driver",
			spec:          agentWithoutDriverSpec,
			config:        &appconfig.Config{DeploymentMode: deployment.ModeK8s, RuntimeDriver: "k8s"},
			requestDriver: "boxlite",
			wantErr:       "k8s deployment mode",
		},
		{
			name:    "k8s mode rejects explicit agent driver",
			spec:    withAgentDriverSpec("docker"),
			config:  &appconfig.Config{DeploymentMode: deployment.ModeK8s, RuntimeDriver: "k8s"},
			wantErr: "k8s deployment mode",
		},
		{
			name:         "k8s mode rejects explicit project agent driver",
			spec:         agentWithoutDriverSpec,
			projectAgent: "docker",
			config:       &appconfig.Config{DeploymentMode: deployment.ModeK8s, RuntimeDriver: "k8s"},
			wantErr:      "k8s deployment mode",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := newCoordinatorDriverStore(test.spec, test.projectAgent)
			coordinator := newDriverTestCoordinator(store, test.config)
			if _, err := coordinator.BeginRun(context.Background(), StartRequest{
				ProjectID:       store.project.ID,
				AgentName:       store.projectAgent.AgentName,
				Source:          domain.ProjectRunSourceAPI,
				ClientRequestID: "rejected-driver",
				Driver:          test.requestDriver,
			}); err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("BeginRun error = %v, want containing %q", err, test.wantErr)
			}
			if len(store.runs) != 0 {
				t.Fatalf("rejected driver created runs: %#v", store.runs)
			}
		})
	}
}

func TestCoordinatorBeginRunKubernetesDeploymentInheritsKubernetesDriver(t *testing.T) {
	store := newCoordinatorDriverStore(agentWithoutDriverSpec, "")
	coordinator := newDriverTestCoordinator(store, &appconfig.Config{
		DeploymentMode: deployment.ModeK8s,
		RuntimeDriver:  appconfig.RuntimeDriverK8s,
	})
	run, err := coordinator.BeginRun(context.Background(), StartRequest{
		ProjectID:       store.project.ID,
		AgentName:       store.projectAgent.AgentName,
		Source:          domain.ProjectRunSourceAPI,
		ClientRequestID: "k8s-default",
	})
	if err != nil {
		t.Fatalf("BeginRun returned error: %v", err)
	}
	if run.Driver != appconfig.RuntimeDriverK8s {
		t.Fatalf("run driver = %q, want %q", run.Driver, appconfig.RuntimeDriverK8s)
	}
}

func TestCoordinatorBeginRunReplayPreservesPersistedDriver(t *testing.T) {
	ctx := context.Background()
	store := newCoordinatorDriverStore(agentWithoutDriverSpec, "")
	request := StartRequest{
		ProjectID:       store.project.ID,
		AgentName:       store.projectAgent.AgentName,
		Source:          domain.ProjectRunSourceAPI,
		ClientRequestID: "replay-driver",
	}
	first, err := newDriverTestCoordinator(store, &appconfig.Config{RuntimeDriver: "docker"}).BeginRun(ctx, request)
	if err != nil {
		t.Fatalf("first BeginRun returned error: %v", err)
	}
	if first.Driver != "docker" {
		t.Fatalf("first run driver = %q, want docker", first.Driver)
	}

	// A replay after the daemon switched to Kubernetes deployment must return
	// the accepted run instead of re-resolving (and rejecting) its driver.
	replayCoordinator := newDriverTestCoordinator(store, &appconfig.Config{
		DeploymentMode: deployment.ModeK8s,
		RuntimeDriver:  appconfig.RuntimeDriverK8s,
	})
	replayRequest := request
	replayRequest.Driver = "docker"
	replayed, err := replayCoordinator.BeginRun(ctx, replayRequest)
	if err != nil {
		t.Fatalf("replayed BeginRun returned error: %v", err)
	}
	if replayed.RunID != first.RunID || replayed.Driver != first.Driver {
		t.Fatalf("replayed run = %#v, want run %q with driver %q", replayed, first.RunID, first.Driver)
	}
	if len(store.runs) != 1 {
		t.Fatalf("replay created %d runs, want 1", len(store.runs))
	}

	existing, found, err := replayCoordinator.ExistingRun(ctx, replayRequest)
	if err != nil || !found || existing.RunID != first.RunID || existing.Driver != first.Driver {
		t.Fatalf("ExistingRun found=%t run=%#v err=%v", found, existing, err)
	}
	conflicting := replayRequest
	conflicting.TriggerID = "another-trigger"
	if _, _, err := replayCoordinator.ExistingRun(ctx, conflicting); !errors.Is(err, domain.ErrAlreadyExists) {
		t.Fatalf("ExistingRun with switched trigger error = %v, want ErrAlreadyExists", err)
	}
}

func TestControllerRunTelemetryDriverAttributionUsesEffectiveDefault(t *testing.T) {
	tests := []struct {
		name   string
		config *appconfig.Config
		record domain.ProjectRunRecord
		want   string
	}{
		{
			name:   "persisted driver is used",
			config: &appconfig.Config{RuntimeDriver: "docker"},
			record: domain.ProjectRunRecord{Driver: "microsandbox"},
			want:   "microsandbox",
		},
		{
			name:   "empty driver falls back to runtime driver default",
			config: &appconfig.Config{RuntimeDriver: "boxlite"},
			record: domain.ProjectRunRecord{},
			want:   "boxlite",
		},
		{
			name:   "empty driver falls back to k8s deployment default",
			config: &appconfig.Config{DeploymentMode: deployment.ModeK8s, RuntimeDriver: "k8s"},
			record: domain.ProjectRunRecord{},
			want:   "k8s",
		},
		{
			name:   "nil config falls back to docker default",
			config: nil,
			record: domain.ProjectRunRecord{},
			want:   "docker",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			controller := &Controller{config: test.config}
			if got := controller.runDriver(test.record); got != test.want {
				t.Fatalf("runDriver = %q, want %q", got, test.want)
			}
		})
	}
}

func TestControllerEffectiveRunRuntimeDriverAppliesDeploymentMode(t *testing.T) {
	dockerDeployment := &Controller{config: &appconfig.Config{RuntimeDriver: "docker"}}
	if _, err := dockerDeployment.effectiveRunRuntimeDriver("k8s"); err == nil || !strings.Contains(err.Error(), "docker deployment mode") {
		t.Fatalf("docker deployment resolved k8s driver: err = %v", err)
	}

	k8sDeployment := &Controller{config: &appconfig.Config{DeploymentMode: deployment.ModeK8s, RuntimeDriver: appconfig.RuntimeDriverK8s}}
	driver, err := k8sDeployment.effectiveRunRuntimeDriver("")
	if err != nil || driver != appconfig.RuntimeDriverK8s {
		t.Fatalf("k8s deployment omitted driver = %q err = %v, want k8s", driver, err)
	}
	if _, err := k8sDeployment.effectiveRunRuntimeDriver("docker"); err == nil || !strings.Contains(err.Error(), "k8s deployment mode") {
		t.Fatalf("k8s deployment resolved persisted docker driver: err = %v", err)
	}
}

func TestControllerResolveVolumeMountsRejectsBindInKubernetesDeployment(t *testing.T) {
	controller := &Controller{config: &appconfig.Config{DeploymentMode: deployment.ModeK8s, RuntimeDriver: appconfig.RuntimeDriverK8s}}
	_, _, err := controller.resolveProjectRunVolumeMounts(context.Background(), appconfig.RuntimeDriverK8s, Preparation{
		Volumes: []domain.VolumeMountSpec{{Type: domain.VolumeMountTypeBind, Source: ".", Target: "/workspace/data"}},
	}, RunAgentRequest{})
	if err == nil || !strings.Contains(err.Error(), "bind mounts") {
		t.Fatalf("k8s volume mount validation error = %v, want a bind mount rejection", err)
	}
}
