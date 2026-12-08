package projects

import (
	"context"
	"fmt"
	"testing"

	"github.com/chaitin/agent-compose/pkg/compose"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

type projectVolumeManagerStub struct {
	ensured     map[string]domain.VolumeRecord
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

func (m *projectVolumeManagerStub) Ensure(_ context.Context, item domain.VolumeRecord) (domain.VolumeRecord, bool, error) {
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
	links, err := controller.prepareProjectVolumes(ctx, project, spec)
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
	links, err := controller.prepareProjectVolumes(ctx, project, &compose.NormalizedProjectSpec{Name: "demo"})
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

	links, err := controller.prepareProjectVolumes(ctx, project, spec)
	if err != nil {
		t.Fatalf("prepareProjectVolumes after rename: %v", err)
	}
	if link := links["cache"]; link.VolumeID != "vol-cache" {
		t.Fatalf("cache link = %#v, want preserved volume vol-cache", link)
	}
}
