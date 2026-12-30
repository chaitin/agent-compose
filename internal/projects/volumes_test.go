package projects

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/chaitin/agent-compose/pkg/compose"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

type projectVolumeManagerStub struct {
	ensured     map[string]domain.VolumeRecord
	ensureCalls []domain.VolumeRecord
	existing    map[string]domain.VolumeRecord
	inspected   map[string]domain.VolumeRecord
	listed      map[string]domain.VolumeRecord
	removeCalls []string
}

func (m *projectVolumeManagerStub) ListProjectVolumes(_ context.Context, _ string) (map[string]domain.VolumeRecord, error) {
	result := make(map[string]domain.VolumeRecord, len(m.listed))
	for key, record := range m.listed {
		result[key] = record
	}
	return result, nil
}

func (m *projectVolumeManagerStub) Lookup(_ context.Context, name string) (domain.VolumeRecord, bool, error) {
	record, found := m.existing[name]
	return record, found, nil
}

func (m *projectVolumeManagerStub) Ensure(_ context.Context, item domain.VolumeRecord) (domain.VolumeRecord, bool, error) {
	m.ensureCalls = append(m.ensureCalls, item)
	if record, ok := m.ensured[item.Name]; ok {
		return record, false, nil
	}
	return domain.VolumeRecord{}, false, fmt.Errorf("unexpected Ensure %s", item.Name)
}

func (m *projectVolumeManagerStub) Inspect(_ context.Context, nameOrID string) (domain.VolumeRecord, error) {
	if record, ok := m.inspected[nameOrID]; ok {
		return record, nil
	}
	return domain.VolumeRecord{}, fmt.Errorf("unexpected Inspect %s", nameOrID)
}

func (m *projectVolumeManagerStub) RemoveProjectVolumes(_ context.Context, projectID string) error {
	m.removeCalls = append(m.removeCalls, projectID)
	return nil
}

func TestPrepareProjectVolumesReturnsCurrentLinks(t *testing.T) {
	ctx := context.Background()
	manager := &projectVolumeManagerStub{ensured: map[string]domain.VolumeRecord{
		"demo_cache":  {ID: "vol-cache", Name: "demo_cache"},
		"custom-logs": {ID: "vol-logs", Name: "custom-logs"},
	}}
	controller := &Controller{volumes: manager}
	project := domain.ProjectRecord{ID: "project-1", Name: "demo"}
	spec := &compose.NormalizedProjectSpec{
		Name: "demo",
		Volumes: map[string]compose.NormalizedVolumeSpec{
			"cache": {Driver: domain.VolumeDriverLocal},
			"logs":  {Name: "custom-logs", Driver: domain.VolumeDriverLocal},
		},
	}
	plans, err := controller.planProjectVolumes(ctx, project, spec)
	if err != nil {
		t.Fatal(err)
	}
	links, err := controller.prepareProjectVolumes(ctx, project.ID, plans)
	if err != nil {
		t.Fatalf("prepareProjectVolumes: %v", err)
	}
	if len(links) != 2 || links["cache"].VolumeID != "vol-cache" || links["logs"].VolumeID != "vol-logs" {
		t.Fatalf("links = %#v", links)
	}
}

func TestPrepareProjectVolumesReturnsNilWhenSpecEmpty(t *testing.T) {
	ctx := context.Background()
	manager := &projectVolumeManagerStub{}
	controller := &Controller{volumes: manager}
	project := domain.ProjectRecord{ID: "project-1", Name: "demo"}
	plans, err := controller.planProjectVolumes(ctx, project, &compose.NormalizedProjectSpec{Name: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	links, err := controller.prepareProjectVolumes(ctx, project.ID, plans)
	if err != nil {
		t.Fatalf("prepareProjectVolumes empty spec: %v", err)
	}
	if links != nil {
		t.Fatalf("links = %#v, want nil so the commit clears every link", links)
	}
}

func TestPrepareProjectVolumesReusesImplicitVolumeAfterProjectRename(t *testing.T) {
	ctx := context.Background()
	manager := &projectVolumeManagerStub{
		listed: map[string]domain.VolumeRecord{
			"cache": {ID: "vol-cache", Name: "demo_cache"},
		},
		ensured: map[string]domain.VolumeRecord{
			"demo_cache": {ID: "vol-cache", Name: "demo_cache"},
		},
	}
	controller := &Controller{volumes: manager}
	project := domain.ProjectRecord{ID: "project-1", Name: "demo-2"}
	spec := &compose.NormalizedProjectSpec{
		Name: "demo-2",
		Volumes: map[string]compose.NormalizedVolumeSpec{
			"cache": {Driver: domain.VolumeDriverLocal},
		},
	}

	plans, err := controller.planProjectVolumes(ctx, project, spec)
	if err != nil {
		t.Fatal(err)
	}
	links, err := controller.prepareProjectVolumes(ctx, project.ID, plans)
	if err != nil {
		t.Fatalf("prepareProjectVolumes after rename: %v", err)
	}
	if link := links["cache"]; link.VolumeID != "vol-cache" {
		t.Fatalf("cache link = %#v, want preserved volume vol-cache", link)
	}
}

func TestProjectVolumeDefaultsFollowMountingAgents(t *testing.T) {
	for _, tc := range []struct {
		name, daemon, agents, volumes, wantDriver, wantError string
	}{
		{name: "docker default", agents: "  worker: {volumes: [cache:/cache]}", wantDriver: "local"},
		{name: "kubernetes default", daemon: "k8s", agents: "  worker: {volumes: [cache:/cache]}", wantDriver: "k8s"},
		{name: "named volume on explicit Kubernetes agent", daemon: "docker", agents: "  worker: {driver: {k8s: {}}, volumes: [shared-data:/cache]}", volumes: "{name: shared-data}", wantDriver: "k8s"},
		{name: "derived name on explicit Kubernetes agent", daemon: "docker", agents: "  worker: {driver: {k8s: {}}, volumes: [demo_cache:/cache]}", wantDriver: "k8s"},
		{name: "mixed sharing by key and name", daemon: "k8s", agents: "  a: {volumes: [cache:/a]}\n  b: {driver: {docker: {}}, volumes: [shared-data:/b]}", volumes: "{name: shared-data}", wantError: "cannot share"},
		{name: "named local volume on Kubernetes", daemon: "k8s", agents: "  worker: {volumes: [shared-data:/cache]}", volumes: "{name: shared-data, driver: local}", wantError: "require volume driver"},
		{name: "explicit Kubernetes agent", daemon: "docker", agents: "  worker: {driver: {k8s: {}}, volumes: [cache:/cache]}", wantDriver: "k8s"},
		{name: "explicit Docker agent", daemon: "k8s", agents: "  worker: {driver: {docker: {}}, volumes: [cache:/cache]}", wantDriver: "local"},
		{name: "explicit microVM agent", daemon: "k8s", agents: "  worker: {driver: {boxlite: {}}, volumes: [cache:/cache]}", wantDriver: "local"},
		{name: "shared local", daemon: "docker", agents: "  a: {driver: {boxlite: {}}, volumes: [cache:/a]}\n  b: {volumes: [cache:/b]}", wantDriver: "local"},
		{name: "unused", daemon: "k8s", agents: "  worker: {}", wantDriver: "k8s"},
		{name: "explicit unused volume", daemon: "k8s", agents: "  worker: {}", volumes: "{driver: local}", wantDriver: "local"},
		{name: "mixed sharing", daemon: "k8s", agents: "  a: {volumes: [cache:/a]}\n  b: {driver: {docker: {}}, volumes: [cache:/b]}", wantError: "cannot share"},
		{name: "local on Kubernetes", daemon: "k8s", agents: "  worker: {volumes: [cache:/cache]}", volumes: "{driver: local}", wantError: "require volume driver"},
		{name: "Kubernetes on Docker", daemon: "docker", agents: "  worker: {volumes: [cache:/cache]}", volumes: "{driver: k8s}", wantError: "require volume driver"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			volume := tc.volumes
			if volume == "" {
				volume = "{}"
			}
			spec := normalizeVolumeProject(t, volume, tc.agents)
			name := spec.Volumes["cache"].Name
			if name == "" {
				name = "demo_cache"
			}
			manager := &projectVolumeManagerStub{ensured: map[string]domain.VolumeRecord{name: {ID: "vol-cache", Driver: tc.wantDriver}}}
			controller := NewController(ControllerDependencies{Config: &appconfig.Config{RuntimeDriver: tc.daemon}, Volumes: manager})
			plans, err := controller.planProjectVolumes(t.Context(), domain.ProjectRecord{ID: "project-1"}, spec)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("planning error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			links, err := controller.prepareProjectVolumes(t.Context(), "project-1", plans)
			if err != nil || links["cache"].VolumeID != "vol-cache" {
				t.Fatalf("prepare volumes = %#v, %v", links, err)
			}
			if len(manager.ensureCalls) != 1 || manager.ensureCalls[0].Driver != tc.wantDriver {
				t.Fatalf("ensure calls = %#v, want driver %q", manager.ensureCalls, tc.wantDriver)
			}
			if tc.volumes == "" && spec.Volumes["cache"].Driver != "" {
				t.Fatal("planning changed the project volume declaration")
			}
		})
	}
}

func TestProjectRejectsExistingIncompatibleVolumeBeforeApply(t *testing.T) {
	if !driverpkg.IsRuntimeDriverCompiled(driverpkg.RuntimeDriverK8s) {
		t.Skip("requires a build with k8scompose")
	}
	spec := normalizeVolumeProject(t, "{}", "  worker: {provider: codex, volumes: [old_cache:/cache]}")
	candidate := NormalizedProject{Spec: spec}
	store := &compiledDriverBoundaryStore{controllerCoverageStore: controllerCoverageStore{
		projects: []domain.ProjectRecord{{ID: "project-1", Name: "demo"}},
	}}
	// The previous revision used local storage. Do not replace it with an empty PVC.
	local := domain.VolumeRecord{ID: "old-volume", Name: "old_cache", Driver: "local"}
	manager := &projectVolumeManagerStub{
		listed:   map[string]domain.VolumeRecord{"cache": local},
		existing: map[string]domain.VolumeRecord{"old_cache": local},
	}
	controller := NewController(ControllerDependencies{Config: &appconfig.Config{RuntimeDriver: "k8s"}, Store: store, Volumes: manager})
	validated, err := controller.ValidateProject(t.Context(), candidate, nil)
	if err != nil || validated.Valid || len(validated.Issues) != 1 || validated.Issues[0].Path != "volumes.cache.driver" {
		t.Fatalf("ValidateProject = %#v, %v", validated, err)
	}
	applied, err := controller.ApplyProject(t.Context(), ApplyRequest{Normalized: candidate})
	if err != nil || applied.Applied || len(applied.Issues) != 1 || applied.Issues[0].Path != "volumes.cache.driver" {
		t.Fatalf("ApplyProject = %#v, %v", applied, err)
	}
	store.assertNoWrites(t)
	if len(manager.ensureCalls) != 0 {
		t.Fatalf("rejected apply provisioned volumes: %#v", manager.ensureCalls)
	}
}

func normalizeVolumeProject(t *testing.T, volume, agents string) *compose.NormalizedProjectSpec {
	t.Helper()
	raw, err := compose.Parse([]byte("name: demo\nvolumes:\n  cache: " + volume + "\nagents:\n" + agents + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := compose.Normalize(raw, compose.NormalizeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return spec
}
