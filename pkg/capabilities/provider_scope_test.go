package capabilities

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/chaitin/agent-compose/pkg/capability"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestDynamicProviderCapabilityGuideForScopeCarriesScope(t *testing.T) {
	var gotProject, gotUsername, gotAuthorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProject = r.Header.Get(capability.ProjectScopeHeader)
		gotUsername = r.Header.Get(capability.ExtUsernameHeader)
		gotAuthorization = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("# guide"))
	}))
	defer server.Close()

	provider := NewDynamicProvider(fakeGatewaySource{settings: domain.CapabilityGatewaySettings{Addr: server.URL, Token: "deploy-token"}}, "proxy:1")
	ctx := domain.NewContextWithTrustedHeaders(t.Context(), []domain.TrustedHeader{{Name: "x-mpi-username", Value: "alice"}})
	if _, err := provider.CapabilityGuideForScope(ctx, GuideScope{
		ProjectID: "project-1",
		AgentID:   "agent-1",
	}, "dev"); err != nil {
		t.Fatal(err)
	}
	if gotProject != "project-1" || gotUsername != "alice" {
		t.Fatalf("scope headers = %q/%q", gotProject, gotUsername)
	}
	if gotAuthorization != "Bearer deploy-token" {
		t.Fatalf("authorization = %q", gotAuthorization)
	}
}

func TestIntegrationGatewayDirectoryTrustedHeaders(t *testing.T) {
	for _, kind := range []string{domain.ExecutionAgent, domain.ExecutionScheduler} {
		t.Run(kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for name, want := range map[string][]string{
					capability.ProjectScopeHeader:    {"project-1"},
					capability.ExecutionTypeHeader:   {kind},
					capability.ClientRequestIDHeader: {"turn-1"},
					capability.ExtUsernameHeader:     {"alice"},
					"x-octobus-ext-role":             {"admin", "auditor"},
					"x-octobus-ext-tenant.id_v2":     {"tenant-1"},
					"x-octobus-ext-project-id":       {"external-project"},
					"x-octobus-ext-ignored":          nil,
					"x-mpi-role":                     nil,
				} {
					if !slices.Equal(r.Header.Values(name), want) {
						t.Errorf("%s: unexpected values for %s", r.Header.Get("Accept"), name)
					}
				}
				_, _ = w.Write([]byte(`{"capset_id":"dev"}`))
			}))
			defer server.Close()
			provider := NewDynamicProvider(fakeGatewaySource{settings: domain.CapabilityGatewaySettings{Addr: server.URL}}, "proxy:1")
			ctx := domain.WithRootExecution(t.Context(), kind, "turn-1")
			ctx = domain.NewContextWithTrustedHeaders(ctx, []domain.TrustedHeader{
				{Name: "x-mpi-username", Value: "alice"},
				{Name: "X-Mpi-Role", Value: "admin"},
				{Name: "x-mpi-tenant.id_v2", Value: "tenant-1"},
				{Name: "x-mpi-role", Value: "auditor"},
				{Name: "x-mpi-project-id", Value: "external-project"},
				{Name: "x-octobus-ext-ignored", Value: "untrusted"},
			})
			scope := GuideScope{ProjectID: "project-1"}
			if _, err := provider.CatalogForScope(ctx, scope, "dev"); err != nil {
				t.Fatal(err)
			}
			if _, err := provider.CapabilityGuideForScope(ctx, scope, "dev"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGatewayDirectoryTrustedHeadersWithoutExecutionDoNotFollowRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("scoped directory read followed redirect")
	}))
	defer target.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Equal(r.Header.Values(capability.ExtUsernameHeader), []string{"alice", "bob"}) {
			t.Error("trusted username values were collapsed or duplicated")
		}
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer gateway.Close()
	provider := NewDynamicProvider(fakeGatewaySource{settings: domain.CapabilityGatewaySettings{Addr: gateway.URL}}, "proxy:1")
	ctx := domain.NewContextWithTrustedHeaders(t.Context(), []domain.TrustedHeader{
		{Name: "x-mpi-username", Value: "alice"},
		{Name: "x-mpi-username", Value: "bob"},
	})
	if _, err := provider.CapabilityGuideForScope(ctx, GuideScope{ProjectID: "project-1"}, "dev"); err == nil {
		t.Fatal("redirect reported success")
	}
}

func TestDynamicProviderCapabilityGuideForScopeOmitsEmptyScope(t *testing.T) {
	var gotProject, gotUsername string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProject = r.Header.Get(capability.ProjectScopeHeader)
		gotUsername = r.Header.Get(capability.ExtUsernameHeader)
		if r.Header.Get("x-octobus-ext-role") != "" || r.Header.Get(capability.ExecutionTypeHeader) != "" {
			t.Error("unscoped read carried execution metadata")
		}
		_, _ = w.Write([]byte("# guide"))
	}))
	defer server.Close()

	provider := NewDynamicProvider(fakeGatewaySource{settings: domain.CapabilityGatewaySettings{Addr: server.URL}}, "proxy:1")
	ctx := domain.WithRootExecution(t.Context(), domain.ExecutionAgent, "turn-1")
	ctx = domain.NewContextWithTrustedHeaders(ctx, []domain.TrustedHeader{
		{Name: "x-mpi-username", Value: "alice"},
		{Name: "x-mpi-role", Value: "admin"},
	})
	if _, err := provider.CapabilityGuideForScope(ctx, GuideScope{AgentID: "agent-1"}, "dev"); err != nil {
		t.Fatal(err)
	}
	if gotProject != "" || gotUsername != "" {
		t.Fatalf("scope headers = %q/%q, want none", gotProject, gotUsername)
	}
}

func TestDynamicProviderCapabilityGuideForScopeRejectsQualifiedDeclaration(t *testing.T) {
	provider := NewDynamicProvider(fakeGatewaySource{settings: domain.CapabilityGatewaySettings{Addr: "http://127.0.0.1:1"}}, "")
	_, err := provider.CapabilityGuideForScope(context.Background(), GuideScope{ProjectID: "project-1"}, "internal/dev")
	if err == nil || !errors.Is(err, errProjectOctoBusNotConfigured) {
		t.Fatalf("error = %v", err)
	}
}
