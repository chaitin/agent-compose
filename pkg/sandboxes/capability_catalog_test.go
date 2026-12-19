package sandboxes

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/chaitin/agent-compose/pkg/capabilities"
	"github.com/chaitin/agent-compose/pkg/capability"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

type scopedGuideProvider struct {
	scope capabilities.GuideScope
}

func (scopedGuideProvider) Status(context.Context) capability.Status { return capability.Status{} }
func (scopedGuideProvider) ListCapsets(context.Context) ([]capability.Capset, error) {
	return nil, nil
}
func (scopedGuideProvider) Catalog(context.Context, string) (capability.Catalog, error) {
	return capability.Catalog{}, nil
}
func (scopedGuideProvider) ProxyTarget() string { return "proxy:1" }
func (scopedGuideProvider) CapabilityGuide(_ context.Context, id string) ([]byte, error) {
	return []byte("global " + id), nil
}
func (p *scopedGuideProvider) CapabilityGuideForScope(_ context.Context, scope capabilities.GuideScope, declaration string) ([]byte, error) {
	p.scope = scope
	if declaration == "public/fail" {
		return nil, errors.New("unavailable")
	}
	return []byte("scoped " + declaration), nil
}

func TestRuntimeCatalogClearsOldToolsWhenNoCapsetsRemain(t *testing.T) {
	sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sandbox", WorkspacePath: filepath.Join(t.TempDir(), "workspace")}}
	filePath := capabilities.SandboxCatalogPath(sandbox)
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, []byte(`{"tools":[{"id":"stale"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var pushedPath string
	var pushed []byte
	WriteCapabilityGuide(context.Background(), CapabilityGuideDeps{
		Config: &appconfig.Config{GuestRuntimeRoot: "/custom/runtime"},
		WriteGuestFile: func(_ context.Context, path string, content []byte) error {
			pushedPath, pushed = path, content
			return nil
		},
	}, sandbox, nil)
	var catalog capabilities.RuntimeCatalog
	if err := json.Unmarshal(pushed, &catalog); err != nil {
		t.Fatal(err)
	}
	if len(catalog.Tools) != 0 || catalog.SandboxID != "sandbox" || pushedPath != "/custom/runtime/mpi/capabilities.json" {
		t.Fatalf("catalog = %#v, path = %s", catalog, pushedPath)
	}
	local, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(local) != string(pushed) {
		t.Fatal("host and guest catalogs differ")
	}
}

func TestRuntimeCatalogDoesNotFollowGuestSymlinks(t *testing.T) {
	for _, entry := range []string{"capabilities.json", "catalog.md", "mpi"} {
		t.Run(entry, func(t *testing.T) {
			sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "sandbox", WorkspacePath: filepath.Join(t.TempDir(), "workspace")}}
			filePath := capabilities.SandboxCatalogPath(sandbox)
			if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
				t.Fatal(err)
			}
			outside := t.TempDir()
			name := entry
			if entry == "mpi" {
				name = "catalog.md"
			}
			target := filepath.Join(outside, name)
			if err := os.WriteFile(target, []byte("outside-must-not-change"), 0o644); err != nil {
				t.Fatal(err)
			}
			link, destination := filepath.Join(filepath.Dir(filePath), entry), target
			if entry == "mpi" {
				link, destination = filepath.Dir(filePath), outside
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(destination, link); err != nil {
				t.Fatal(err)
			}
			WriteCapabilityGuide(context.Background(), CapabilityGuideDeps{Provider: &scopedGuideProvider{}}, sandbox, []string{"dev"})
			actual, err := os.ReadFile(target)
			if err != nil || string(actual) != "outside-must-not-change" {
				t.Fatal("catalog publication overwrote a guest symlink target outside the runtime")
			}
			if entry != "mpi" {
				info, err := os.Lstat(link)
				if err != nil || !info.Mode().IsRegular() {
					t.Fatal("catalog was not replaced with a regular snapshot file")
				}
			}
		})
	}
}

func TestWriteCapabilityGuideConcurrentSharedConfigDoesNotMutateOrRace(t *testing.T) {
	sharedCfg := &appconfig.Config{}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{
				ID:            "sandbox-race",
				WorkspacePath: filepath.Join(t.TempDir(), "workspace"),
			}}
			WriteCapabilityGuide(context.Background(), CapabilityGuideDeps{
				Provider: &scopedGuideProvider{},
				Config:   sharedCfg,
				WriteGuestFile: func(context.Context, string, []byte) error {
					return nil
				},
			}, sandbox, []string{"dev"})
		}()
	}
	wg.Wait()
	if sharedCfg.GuestRuntimeRoot != "" {
		t.Fatalf("shared config was mutated: GuestRuntimeRoot=%q", sharedCfg.GuestRuntimeRoot)
	}
}
