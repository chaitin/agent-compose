package projects

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/compose"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/deployment"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

type projectVolumeManagerStub struct {
	ensured     map[string]domain.VolumeRecord
	inspected   map[string]domain.VolumeRecord
	listed      map[string]domain.VolumeRecord
	lookedUp    map[string]domain.VolumeRecord
	lookupErr   error
	ensureCalls []domain.VolumeRecord
	inspectKeys []string
	removeCalls []string
}

func (m *projectVolumeManagerStub) ListProjectVolumes(_ context.Context, _ string) (map[string]domain.VolumeRecord, error) {
	result := make(map[string]domain.VolumeRecord, len(m.listed))
	for key, record := range m.listed {
		result[key] = record
	}
	return result, nil
}

func (m *projectVolumeManagerStub) Lookup(_ context.Context, nameOrID string) (domain.VolumeRecord, bool, error) {
	if m.lookupErr != nil {
		return domain.VolumeRecord{}, false, m.lookupErr
	}
	if record, ok := m.lookedUp[nameOrID]; ok {
		return record, true, nil
	}
	return domain.VolumeRecord{}, false, nil
}

func (m *projectVolumeManagerStub) Ensure(_ context.Context, item domain.VolumeRecord) (domain.VolumeRecord, bool, error) {
	m.ensureCalls = append(m.ensureCalls, item)
	if record, ok := m.ensured[item.Name]; ok {
		return record, false, nil
	}
	return domain.VolumeRecord{}, false, errors.New("unexpected Ensure " + item.Name)
}

func (m *projectVolumeManagerStub) Inspect(_ context.Context, nameOrID string) (domain.VolumeRecord, error) {
	m.inspectKeys = append(m.inspectKeys, nameOrID)
	if record, ok := m.inspected[nameOrID]; ok {
		return record, nil
	}
	return domain.VolumeRecord{}, domain.ResourceError(domain.ErrNotFound, "volume", nameOrID, "not found", nil)
}

func (m *projectVolumeManagerStub) RemoveProjectVolumes(_ context.Context, projectID string) error {
	m.removeCalls = append(m.removeCalls, projectID)
	return nil
}

func normalizedProjectFixture(t *testing.T, raw string) NormalizedProject {
	t.Helper()
	parsed, err := compose.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse compose: %v", err)
	}
	normalized, err := compose.Normalize(parsed, compose.NormalizeOptions{ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatalf("normalize compose: %v", err)
	}
	hash, err := normalized.Hash()
	if err != nil {
		t.Fatalf("hash compose: %v", err)
	}
	return NormalizedProject{Spec: normalized, SpecHash: hash, SourcePath: "/projects/volumes/agent-compose.yaml"}
}

func TestPlanProjectVolumesUsesDeploymentDefaultDriver(t *testing.T) {
	tests := []struct {
		name     string
		config   *appconfig.Config
		declared string
		want     string
	}{
		{name: "nil config defaults to docker", config: nil, want: domain.VolumeDriverLocal},
		{name: "docker zero mode defaults to local", config: &appconfig.Config{}, want: domain.VolumeDriverLocal},
		{name: "docker explicit local", config: &appconfig.Config{DeploymentMode: deployment.ModeDocker}, declared: "local", want: domain.VolumeDriverLocal},
		{name: "k8s inherits k8s", config: &appconfig.Config{DeploymentMode: deployment.ModeK8s}, want: domain.VolumeDriverK8s},
		{name: "k8s explicit k8s", config: &appconfig.Config{DeploymentMode: deployment.ModeK8s}, declared: "k8s", want: domain.VolumeDriverK8s},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manager := &projectVolumeManagerStub{}
			controller := &Controller{config: tc.config, volumes: manager}
			spec := &compose.NormalizedProjectSpec{
				Name: "demo",
				Volumes: map[string]compose.NormalizedVolumeSpec{
					"data": {Driver: tc.declared},
				},
			}
			plans, err := controller.planProjectVolumes(context.Background(), domain.ProjectRecord{ID: "project-1", Name: "demo"}, spec)
			if err != nil {
				t.Fatalf("planProjectVolumes: %v", err)
			}
			if len(plans) != 1 {
				t.Fatalf("plans = %#v, want one", plans)
			}
			if plans[0].name != "demo_data" || plans[0].spec.Driver != tc.want {
				t.Fatalf("plan = %#v, want name demo_data driver %q", plans[0], tc.want)
			}
			if got := spec.Volumes["data"].Driver; got != tc.declared {
				t.Fatalf("plan mutated declaration driver = %q, want %q", got, tc.declared)
			}
		})
	}
}

func TestPlanProjectVolumesRejectsDriverNotAllowedByMode(t *testing.T) {
	tests := []struct {
		name     string
		config   *appconfig.Config
		declared string
	}{
		{name: "docker rejects k8s", config: &appconfig.Config{DeploymentMode: deployment.ModeDocker}, declared: "k8s"},
		{name: "docker rejects unknown", config: &appconfig.Config{DeploymentMode: deployment.ModeDocker}, declared: "nfs"},
		{name: "k8s rejects local", config: &appconfig.Config{DeploymentMode: deployment.ModeK8s}, declared: "local"},
		{name: "k8s rejects unknown", config: &appconfig.Config{DeploymentMode: deployment.ModeK8s}, declared: "nfs"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manager := &projectVolumeManagerStub{}
			controller := &Controller{config: tc.config, volumes: manager}
			spec := &compose.NormalizedProjectSpec{
				Name: "demo",
				Volumes: map[string]compose.NormalizedVolumeSpec{
					"data": {Driver: tc.declared},
				},
			}
			if _, err := controller.planProjectVolumes(context.Background(), domain.ProjectRecord{ID: "project-1", Name: "demo"}, spec); err == nil {
				t.Fatal("planProjectVolumes returned nil error for disallowed driver")
			} else {
				issue, ok := projectVolumeValidationIssue(err)
				if !ok || issue.Path != "volumes.data.driver" || issue.Reason != apierror.ReasonProjectSpecInvalid {
					t.Fatalf("plan error = %v, issue=%#v ok=%t", err, issue, ok)
				}
				if !strings.Contains(issue.Message, "deployment mode") {
					t.Fatalf("issue message = %q, want deployment mode context", issue.Message)
				}
			}
		})
	}
}

func TestPlanProjectVolumesRejectsExistingDriverMismatch(t *testing.T) {
	tests := []struct {
		name         string
		mode         deployment.Mode
		declared     string
		existing     string
		wantMismatch bool
	}{
		{name: "docker default local vs existing k8s", mode: deployment.ModeDocker, existing: domain.VolumeDriverK8s, wantMismatch: true},
		{name: "docker explicit local vs existing k8s", mode: deployment.ModeDocker, declared: "local", existing: domain.VolumeDriverK8s, wantMismatch: true},
		{name: "k8s default k8s vs existing local", mode: deployment.ModeK8s, existing: domain.VolumeDriverLocal, wantMismatch: true},
		{name: "k8s explicit k8s vs existing local", mode: deployment.ModeK8s, declared: "k8s", existing: domain.VolumeDriverLocal, wantMismatch: true},
		{name: "docker local matches existing local", mode: deployment.ModeDocker, existing: domain.VolumeDriverLocal},
		{name: "k8s k8s matches existing k8s", mode: deployment.ModeK8s, existing: domain.VolumeDriverK8s},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manager := &projectVolumeManagerStub{lookedUp: map[string]domain.VolumeRecord{
				"demo_data": {ID: "vol-1", Name: "demo_data", Driver: tc.existing},
			}}
			controller := &Controller{config: &appconfig.Config{DeploymentMode: tc.mode}, volumes: manager}
			spec := &compose.NormalizedProjectSpec{
				Name: "demo",
				Volumes: map[string]compose.NormalizedVolumeSpec{
					"data": {Driver: tc.declared},
				},
			}
			plans, err := controller.planProjectVolumes(context.Background(), domain.ProjectRecord{ID: "project-1", Name: "demo"}, spec)
			if !tc.wantMismatch {
				if err != nil || len(plans) != 1 {
					t.Fatalf("planProjectVolumes = %#v, %v; want one plan", plans, err)
				}
				return
			}
			if err == nil {
				t.Fatal("planProjectVolumes returned nil error for existing driver mismatch")
			}
			issue, ok := projectVolumeValidationIssue(err)
			if !ok || issue.Path != "volumes.data.driver" || !strings.Contains(issue.Message, "existing volume") {
				t.Fatalf("plan error = %v, issue=%#v ok=%t", err, issue, ok)
			}
			if len(manager.ensureCalls) != 0 {
				t.Fatalf("planning created volumes: %#v", manager.ensureCalls)
			}
		})
	}
}

func TestPrepareProjectVolumesReturnsCurrentLinks(t *testing.T) {
	ctx := context.Background()
	manager := &projectVolumeManagerStub{ensured: map[string]domain.VolumeRecord{
		"demo_cache":  {ID: "vol-cache", Name: "demo_cache", Driver: domain.VolumeDriverLocal},
		"custom-logs": {ID: "vol-logs", Name: "custom-logs", Driver: domain.VolumeDriverLocal},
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
		t.Fatalf("planProjectVolumes: %v", err)
	}
	links, err := controller.prepareProjectVolumes(ctx, project.ID, plans)
	if err != nil {
		t.Fatalf("prepareProjectVolumes: %v", err)
	}
	if len(links) != 2 || links["cache"].VolumeID != "vol-cache" || links["logs"].VolumeID != "vol-logs" {
		t.Fatalf("links = %#v", links)
	}
	if len(manager.ensureCalls) != 2 || manager.ensureCalls[0].Driver != domain.VolumeDriverLocal {
		t.Fatalf("ensure calls = %#v, want resolved local drivers", manager.ensureCalls)
	}
}

func TestPrepareProjectVolumesReturnsNilWhenSpecEmpty(t *testing.T) {
	ctx := context.Background()
	manager := &projectVolumeManagerStub{}
	controller := &Controller{volumes: manager}
	project := domain.ProjectRecord{ID: "project-1", Name: "demo"}
	plans, err := controller.planProjectVolumes(ctx, project, &compose.NormalizedProjectSpec{Name: "demo"})
	if err != nil || plans != nil {
		t.Fatalf("planProjectVolumes empty spec = %#v, %v", plans, err)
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
	existing := domain.VolumeRecord{ID: "vol-cache", Name: "demo_cache", Driver: domain.VolumeDriverLocal}
	manager := &projectVolumeManagerStub{
		listed: map[string]domain.VolumeRecord{
			"cache": {ID: "vol-cache", Name: "demo_cache", Driver: domain.VolumeDriverLocal},
		},
		lookedUp: map[string]domain.VolumeRecord{
			"demo_cache": existing,
		},
		ensured: map[string]domain.VolumeRecord{
			"demo_cache": existing,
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
		t.Fatalf("planProjectVolumes after rename: %v", err)
	}
	links, err := controller.prepareProjectVolumes(ctx, project.ID, plans)
	if err != nil {
		t.Fatalf("prepareProjectVolumes after rename: %v", err)
	}
	if link := links["cache"]; link.VolumeID != "vol-cache" {
		t.Fatalf("cache link = %#v, want preserved volume vol-cache", link)
	}
}

func TestPrepareProjectVolumesChecksExternalVolumeDriverAfterInspect(t *testing.T) {
	ctx := context.Background()
	manager := &projectVolumeManagerStub{
		inspected: map[string]domain.VolumeRecord{
			"external-data": {ID: "vol-ext", Name: "external-data", Driver: domain.VolumeDriverK8s},
		},
	}
	controller := &Controller{volumes: manager}
	project := domain.ProjectRecord{ID: "project-1", Name: "demo"}
	spec := &compose.NormalizedProjectSpec{
		Name: "demo",
		Volumes: map[string]compose.NormalizedVolumeSpec{
			"data": {Name: "external-data", External: true},
		},
	}
	plans, err := controller.planProjectVolumes(ctx, project, spec)
	if err != nil {
		t.Fatalf("planProjectVolumes: %v", err)
	}
	if _, err := controller.prepareProjectVolumes(ctx, project.ID, plans); err == nil {
		t.Fatal("prepareProjectVolumes accepted an external volume with a mismatched driver")
	} else if issue, ok := projectVolumeValidationIssue(err); !ok || issue.Path != "volumes.data.driver" || !strings.Contains(issue.Message, "existing volume") {
		t.Fatalf("prepare error = %v, issue=%#v ok=%t", err, issue, ok)
	}
	if len(manager.ensureCalls) != 0 {
		t.Fatalf("external volume was ensured: %#v", manager.ensureCalls)
	}
}

func TestControllerValidateProjectReportsExistingVolumeDriverMismatch(t *testing.T) {
	normalized := normalizedProjectFixture(t, `
name: volume-mismatch
volumes:
  data: {}
agents:
  worker:
    provider: codex
    image: guest:latest
`)
	manager := &projectVolumeManagerStub{lookedUp: map[string]domain.VolumeRecord{
		"volume-mismatch_data": {ID: "vol-1", Name: "volume-mismatch_data", Driver: domain.VolumeDriverK8s},
	}}
	controller := NewController(ControllerDependencies{
		Config:  &appconfig.Config{DeploymentMode: deployment.ModeDocker, RuntimeDriver: driverpkg.RuntimeDriverDocker},
		Store:   &controllerCoverageStore{},
		Volumes: manager,
	})
	result, err := controller.ValidateProject(context.Background(), normalized, nil)
	if err != nil {
		t.Fatalf("ValidateProject returned error: %v", err)
	}
	if result.Valid {
		t.Fatal("ValidateProject valid = true, want false")
	}
	if len(result.Issues) != 1 {
		t.Fatalf("issues = %#v, want one", result.Issues)
	}
	issue := result.Issues[0]
	if issue.Path != "volumes.data.driver" || issue.Reason != apierror.ReasonProjectSpecInvalid || !strings.Contains(issue.Message, "existing volume") {
		t.Fatalf("issue = %#v", issue)
	}
}

func TestControllerApplyProjectRejectsExistingVolumeDriverMismatchBeforeWrites(t *testing.T) {
	normalized := normalizedProjectFixture(t, `
name: volume-apply-mismatch
volumes:
  data: {}
agents:
  worker:
    provider: codex
    image: guest:latest
`)
	store := &compiledDriverBoundaryStore{}
	manager := &projectVolumeManagerStub{lookedUp: map[string]domain.VolumeRecord{
		"volume-apply-mismatch_data": {ID: "vol-1", Name: "volume-apply-mismatch_data", Driver: domain.VolumeDriverK8s},
	}}
	controller := NewController(ControllerDependencies{
		Config:  &appconfig.Config{DeploymentMode: deployment.ModeDocker, RuntimeDriver: driverpkg.RuntimeDriverDocker},
		Store:   store,
		Images:  pr551NoopImagesBackend{},
		Volumes: manager,
	})
	result, err := controller.ApplyProject(context.Background(), ApplyRequest{Normalized: normalized})
	if err != nil {
		t.Fatalf("ApplyProject returned error: %v", err)
	}
	if result.Applied || result.Effect != apierror.EffectNotApplied {
		t.Fatalf("ApplyProject result = %#v, want validation-only not-applied", result)
	}
	if len(result.Issues) != 1 || result.Issues[0].Path != "volumes.data.driver" || result.Issues[0].Reason != apierror.ReasonProjectSpecInvalid {
		t.Fatalf("issues = %#v", result.Issues)
	}
	if len(manager.ensureCalls) != 0 {
		t.Fatalf("apply created volumes despite validation error: %#v", manager.ensureCalls)
	}
	store.assertNoWrites(t)
}

func TestControllerApplyProjectPlansVolumeDefaultDriver(t *testing.T) {
	normalized := normalizedProjectFixture(t, `
name: volume-default-driver
volumes:
  data: {}
agents:
  worker:
    provider: codex
    image: guest:latest
`)
	store := &pr551Store{}
	manager := &projectVolumeManagerStub{ensured: map[string]domain.VolumeRecord{
		"volume-default-driver_data": {ID: "vol-1", Name: "volume-default-driver_data", Driver: domain.VolumeDriverLocal},
	}}
	controller := NewController(ControllerDependencies{
		Config:  &appconfig.Config{RuntimeDriver: driverpkg.RuntimeDriverDocker},
		Store:   store,
		Images:  pr551NoopImagesBackend{},
		Volumes: manager,
	})
	result, err := controller.ApplyProject(context.Background(), ApplyRequest{Normalized: normalized})
	if err != nil {
		t.Fatalf("ApplyProject returned error: %v", err)
	}
	if !result.Applied {
		t.Fatalf("ApplyProject applied = false, issues = %#v", result.Issues)
	}
	if len(manager.ensureCalls) != 1 {
		t.Fatalf("ensure calls = %#v, want one", manager.ensureCalls)
	}
	call := manager.ensureCalls[0]
	if call.Name != "volume-default-driver_data" || call.Driver != domain.VolumeDriverLocal || call.ProjectID != result.Project.ID {
		t.Fatalf("ensure call = %#v", call)
	}
	if result.RevisionSpec == nil || result.RevisionSpec.Volumes["data"].Driver != "" {
		t.Fatalf("revision spec pinned inherited volume driver: %#v", result.RevisionSpec)
	}
}
