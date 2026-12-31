package volumes

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/chaitin/agent-compose/pkg/deployment"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func seededVolumeStore(records ...domain.VolumeRecord) *fakeStore {
	store := &fakeStore{items: map[string]domain.VolumeRecord{}}
	for _, record := range records {
		store.items[record.ID] = record
		store.items[record.Name] = record
	}
	return store
}

func TestNewManagerDefaultsToDockerDeployment(t *testing.T) {
	ctx := context.Background()
	store := &fakeStore{}
	manager := NewManager(store, LocalDriver{DataRoot: t.TempDir()})
	created, err := manager.Create(ctx, domain.VolumeRecord{Name: "cache"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.Driver != domain.VolumeDriverLocal {
		t.Fatalf("created driver = %q, want local", created.Driver)
	}
	if _, err := manager.Create(ctx, domain.VolumeRecord{Name: "cluster", Driver: domain.VolumeDriverK8s}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("Create with k8s driver in docker mode error = %v, want invalid argument", err)
	}
}

func TestManagerForModeUsesDefaultAndGatesDrivers(t *testing.T) {
	tests := []struct {
		name        string
		mode        deployment.Mode
		declared    string
		wantDriver  string
		wantErrPart string
	}{
		{name: "docker inherits local", mode: deployment.ModeDocker, wantDriver: domain.VolumeDriverLocal},
		{name: "docker explicit local", mode: deployment.ModeDocker, declared: "local", wantDriver: domain.VolumeDriverLocal},
		{name: "docker rejects k8s", mode: deployment.ModeDocker, declared: "k8s", wantErrPart: "docker deployment mode"},
		{name: "k8s inherits k8s", mode: deployment.ModeK8s, wantDriver: domain.VolumeDriverK8s},
		{name: "k8s explicit k8s", mode: deployment.ModeK8s, declared: "k8s", wantDriver: domain.VolumeDriverK8s},
		{name: "k8s rejects local", mode: deployment.ModeK8s, declared: "local", wantErrPart: "k8s deployment mode"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := &fakeStore{}
			manager := NewManagerForMode(tc.mode, store,
				fakeDriver{name: domain.VolumeDriverLocal},
				fakeDriver{name: domain.VolumeDriverK8s},
			)
			created, err := manager.Create(ctx, domain.VolumeRecord{Name: "data", Driver: tc.declared})
			if tc.wantErrPart != "" {
				if !errors.Is(err, domain.ErrInvalidArgument) || !strings.Contains(err.Error(), tc.wantErrPart) {
					t.Fatalf("Create error = %v, want invalid argument mentioning %q", err, tc.wantErrPart)
				}
				if len(store.items) != 0 {
					t.Fatalf("rejected Create persisted volume: %#v", store.items)
				}
				return
			}
			if err != nil {
				t.Fatalf("Create returned error: %v", err)
			}
			if created.Driver != tc.wantDriver {
				t.Fatalf("created driver = %q, want %q", created.Driver, tc.wantDriver)
			}
		})
	}
}

func TestManagerListFiltersByDeploymentMode(t *testing.T) {
	ctx := context.Background()
	local := domain.VolumeRecord{ID: "vol-local", Name: "local-vol", Driver: domain.VolumeDriverLocal}
	k8s := domain.VolumeRecord{ID: "vol-k8s", Name: "k8s-vol", Driver: domain.VolumeDriverK8s}
	store := seededVolumeStore(local, k8s)

	docker := NewManagerForMode(deployment.ModeDocker, store,
		fakeDriver{name: domain.VolumeDriverLocal},
		fakeDriver{name: domain.VolumeDriverK8s},
	)
	items, err := docker.List(ctx, domain.VolumeListOptions{})
	if err != nil {
		t.Fatalf("docker List: %v", err)
	}
	if len(items) != 1 || items[0].ID != local.ID {
		t.Fatalf("docker List = %#v, want only local volume", items)
	}
	if _, err := docker.List(ctx, domain.VolumeListOptions{Driver: domain.VolumeDriverK8s}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("docker List(k8s) error = %v, want invalid argument", err)
	}
	if items, err := docker.List(ctx, domain.VolumeListOptions{Driver: domain.VolumeDriverLocal}); err != nil || len(items) != 1 || items[0].ID != local.ID {
		t.Fatalf("docker List(local) = %#v, %v", items, err)
	}

	k8sManager := NewManagerForMode(deployment.ModeK8s, store,
		fakeDriver{name: domain.VolumeDriverLocal},
		fakeDriver{name: domain.VolumeDriverK8s},
	)
	items, err = k8sManager.List(ctx, domain.VolumeListOptions{})
	if err != nil {
		t.Fatalf("k8s List: %v", err)
	}
	if len(items) != 1 || items[0].ID != k8s.ID {
		t.Fatalf("k8s List = %#v, want only k8s volume", items)
	}
	if _, err := k8sManager.List(ctx, domain.VolumeListOptions{Driver: domain.VolumeDriverLocal}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("k8s List(local) error = %v, want invalid argument", err)
	}
	if items, err := k8sManager.List(ctx, domain.VolumeListOptions{Driver: domain.VolumeDriverK8s}); err != nil || len(items) != 1 || items[0].ID != k8s.ID {
		t.Fatalf("k8s List(k8s) = %#v, %v", items, err)
	}
	if _, err := docker.List(ctx, domain.VolumeListOptions{Driver: "nfs"}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("docker List(unknown) error = %v, want invalid argument", err)
	}
}

func TestManagerLookupReadsMetadataWithoutDriver(t *testing.T) {
	ctx := context.Background()
	record := domain.VolumeRecord{ID: "vol-1", Name: "cache", Driver: domain.VolumeDriverLocal, Path: "/missing/path"}
	store := seededVolumeStore(record)
	// No drivers are configured: Lookup must still return the stored record
	// without probing a backend.
	manager := NewManager(store)
	found, ok, err := manager.Lookup(ctx, "cache")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if !ok || found.ID != record.ID {
		t.Fatalf("Lookup = %#v, %t; want stored record", found, ok)
	}
	if _, ok, err := manager.Lookup(ctx, "missing"); err != nil || ok {
		t.Fatalf("Lookup missing = %t, %v; want false, nil", ok, err)
	}
	if existing, created, err := manager.Ensure(ctx, domain.VolumeRecord{Name: "cache"}); err != nil || created || existing.ID != record.ID {
		t.Fatalf("Ensure existing without driver backend = %#v, %t, %v", existing, created, err)
	}
}

func TestManagerEnsureRejectsExistingDriverUnavailableInMode(t *testing.T) {
	ctx := context.Background()
	record := domain.VolumeRecord{ID: "vol-1", Name: "cache", Driver: domain.VolumeDriverLocal}
	store := seededVolumeStore(record)
	docker := NewManagerForMode(deployment.ModeDocker, store, fakeDriver{name: domain.VolumeDriverLocal})
	if existing, created, err := docker.Ensure(ctx, domain.VolumeRecord{Name: "cache"}); err != nil || created || existing.ID != record.ID {
		t.Fatalf("Ensure matching existing = %#v, %t, %v", existing, created, err)
	}

	// A Docker manager cannot manage an existing k8s volume, even when the
	// request omits a driver.
	k8sRecord := domain.VolumeRecord{ID: "vol-2", Name: "cluster", Driver: domain.VolumeDriverK8s}
	store = seededVolumeStore(k8sRecord)
	docker = NewManagerForMode(deployment.ModeDocker, store, fakeDriver{name: domain.VolumeDriverLocal})
	if _, _, err := docker.Ensure(ctx, domain.VolumeRecord{Name: "cluster"}); !errors.Is(err, domain.ErrInvalidArgument) || !strings.Contains(err.Error(), "docker deployment mode") {
		t.Fatalf("Ensure existing k8s volume in docker mode error = %v, want invalid argument", err)
	}

	// A Kubernetes manager cannot manage an existing local volume.
	store = seededVolumeStore(record)
	k8sManager := NewManagerForMode(deployment.ModeK8s, store, fakeDriver{name: domain.VolumeDriverK8s})
	if _, _, err := k8sManager.Ensure(ctx, domain.VolumeRecord{Name: "cache"}); !errors.Is(err, domain.ErrInvalidArgument) || !strings.Contains(err.Error(), "k8s deployment mode") {
		t.Fatalf("Ensure existing local volume in k8s mode error = %v, want invalid argument", err)
	}
}

func TestManagerOperationsGateStoredDriverByDeploymentMode(t *testing.T) {
	ctx := context.Background()
	local := domain.VolumeRecord{ID: "vol-local", Name: "local-vol", Driver: domain.VolumeDriverLocal, Path: "/data/local"}
	k8s := domain.VolumeRecord{ID: "vol-k8s", Name: "k8s-vol", Driver: domain.VolumeDriverK8s, Path: "ns/claim"}
	store := seededVolumeStore(local, k8s)

	docker := NewManagerForMode(deployment.ModeDocker, store,
		fakeDriver{name: domain.VolumeDriverLocal},
		fakeDriver{name: domain.VolumeDriverK8s},
	)
	k8sManager := NewManagerForMode(deployment.ModeK8s, store,
		fakeDriver{name: domain.VolumeDriverLocal},
		fakeDriver{name: domain.VolumeDriverK8s},
	)

	if _, err := docker.Inspect(ctx, k8s.Name); !errors.Is(err, domain.ErrInvalidArgument) || !strings.Contains(err.Error(), "docker deployment mode") {
		t.Fatalf("docker Inspect(k8s) error = %v, want invalid argument", err)
	}
	if err := docker.Remove(ctx, k8s.Name, false); !errors.Is(err, domain.ErrInvalidArgument) || !strings.Contains(err.Error(), "docker deployment mode") {
		t.Fatalf("docker Remove(k8s) error = %v, want invalid argument", err)
	}
	if _, _, err := docker.ResolveMounts(ctx, []domain.VolumeMountSpec{{Source: k8s.Name, Target: "/data"}}, ResolveOptions{}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("docker ResolveMounts(k8s) error = %v, want invalid argument", err)
	}
	if _, err := k8sManager.Inspect(ctx, local.Name); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("k8s Inspect(local) error = %v, want invalid argument", err)
	}
	if err := k8sManager.Remove(ctx, local.Name, false); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("k8s Remove(local) error = %v, want invalid argument", err)
	}
	if _, _, err := k8sManager.ResolveMounts(ctx, []domain.VolumeMountSpec{{Source: local.Name, Target: "/data"}}, ResolveOptions{}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("k8s ResolveMounts(local) error = %v, want invalid argument", err)
	}

	// Allowed drivers keep working.
	if inspected, err := docker.Inspect(ctx, local.Name); err != nil || inspected.ID != local.ID {
		t.Fatalf("docker Inspect(local) = %#v, %v", inspected, err)
	}
	mounts, _, err := k8sManager.ResolveMounts(ctx, []domain.VolumeMountSpec{{Source: k8s.Name, Target: "/data"}}, ResolveOptions{})
	if err != nil || len(mounts) != 1 || mounts[0].Driver != domain.VolumeDriverK8s {
		t.Fatalf("k8s ResolveMounts(k8s) = %#v, %v", mounts, err)
	}
}
