//go:build k8scompose

package app

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/samber/do/v2"

	"github.com/chaitin/agent-compose/internal/projects"
	"github.com/chaitin/agent-compose/pkg/agentcompose/api"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/internal/testutil"
	"github.com/chaitin/agent-compose/pkg/volumes"
	v2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
)

func TestIntegrationApplyCreatesPVCForInheritedVolumeDriver(t *testing.T) {
	var claims atomic.Int32
	kube := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/namespaces/sandboxes/persistentvolumeclaims" {
			http.NotFound(w, r)
			return
		}
		claims.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"namespace":"sandboxes","name":"test-claim"}}`)
	}))
	t.Cleanup(kube.Close)
	root := t.TempDir()
	config := &appconfig.Config{
		DataRoot: root, DbAddr: filepath.Join(root, "data.db"), DbTimeout: 5 * time.Second,
		RuntimeDriver: "k8s", K8sNamespace: "sandboxes", K8sKubeconfigPath: filepath.Join(root, "kubeconfig"),
	}
	kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters: [{name: test, cluster: {server: %s}}]
contexts: [{name: test, context: {cluster: test}}]
current-context: test
`, kube.URL)
	if err := os.WriteFile(config.K8sKubeconfigPath, []byte(kubeconfig), 0600); err != nil {
		t.Fatal(err)
	}
	di := do.New()
	do.ProvideValue(di, t.Context())
	do.ProvideValue(di, config)
	store, err := testutil.OpenConfigStore(t, di)
	if err != nil {
		t.Fatal(err)
	}
	manager := volumes.NewManager(store, volumes.NewLocalDriver(config), volumes.NewK8sDriver(config))
	controller := projects.NewController(projects.ControllerDependencies{Config: config, Store: store, Volumes: manager})
	handler := api.NewProjectHandler(projectControllerDelegate{controller: controller, config: config}, store, nil, nil)
	_, connectHandler := agentcomposev2connect.NewProjectServiceHandler(handler)
	server := httptest.NewServer(connectHandler)
	t.Cleanup(server.Close)
	client := agentcomposev2connect.NewProjectServiceClient(server.Client(), server.URL)

	spec := &v2.ProjectSpec{
		Name:    "pvc-default",
		Volumes: []*v2.ProjectVolumeSpec{{Key: "cache", Name: "shared-data"}},
		Agents:  []*v2.AgentSpec{{Name: "worker", Provider: "codex", Volumes: []*v2.VolumeMountSpec{{Type: v2.VolumeMountType_VOLUME_MOUNT_TYPE_VOLUME, Source: "shared-data", Target: "/cache"}}}},
	}
	validated, err := client.ValidateProject(t.Context(), connect.NewRequest(&v2.ValidateProjectRequest{Spec: spec}))
	if err != nil || !validated.Msg.GetValid() || claims.Load() != 0 {
		t.Fatalf("ValidateProject = %v, %v; PVC creates = %d", validated, err, claims.Load())
	}
	request := &v2.ApplyProjectRequest{Spec: spec, SubmittedSpecHash: validated.Msg.GetSpecHash()}
	applied, err := client.ApplyProject(t.Context(), connect.NewRequest(request))
	if err != nil || !applied.Msg.GetApplied() || claims.Load() != 1 {
		t.Fatalf("ApplyProject = %v, %v; PVC creates = %d", applied, err, claims.Load())
	}
	projectID := applied.Msg.GetProject().GetSummary().GetProjectId()
	linked, err := store.ListProjectVolumes(t.Context(), projectID)
	if err != nil || linked["cache"].Driver != "k8s" || !strings.HasPrefix(linked["cache"].Path, "sandboxes/") {
		t.Fatalf("stored project volumes = %#v, %v", linked, err)
	}
	if saved := applied.Msg.GetProject().GetSpec().GetVolumes(); len(saved) != 1 || saved[0].GetDriver() != "" {
		t.Fatalf("saved declaration pinned a volume driver: %v", saved)
	}
	if _, err := client.ApplyProject(t.Context(), connect.NewRequest(request)); err != nil || claims.Load() != 1 {
		t.Fatalf("reapply error = %v; PVC creates = %d", err, claims.Load())
	}
}
