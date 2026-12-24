package adapters

import (
	"context"
	"reflect"
	"testing"

	"github.com/chaitin/agent-compose/pkg/capabilities"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

type trustedHeaderSandboxStore struct {
	sandbox *domain.Sandbox
}

func (s trustedHeaderSandboxStore) ListSandboxes(context.Context, domain.SandboxListOptions) (domain.SandboxListResult, error) {
	return domain.SandboxListResult{Sandboxes: []*domain.Sandbox{s.sandbox}}, nil
}

func TestCapabilitySandboxTrustedHeadersAreTransient(t *testing.T) {
	sandbox := &domain.Sandbox{
		Summary: domain.SandboxSummary{
			ID:       "sandbox-1",
			VMStatus: domain.VMStatusRunning,
			Tags: []domain.SandboxTag{
				{Name: capabilities.CapsetTagName, Value: "dev"},
			},
		},
		EnvItems: []domain.SandboxEnvVar{
			{Name: capabilities.SandboxTokenEnvName, Value: "sandbox-token", Secret: true},
		},
	}
	resolver := NewCapabilitySandboxResolver(trustedHeaderSandboxStore{sandbox: sandbox})
	if err := resolver.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}

	trusted := []domain.TrustedHeader{
		{Name: "x-mpi-user-id", Value: "user-1"},
		{Name: "x-mpi-role", Value: "admin"},
		{Name: "X-Mpi-Role", Value: "auditor"},
		{Name: "x-other", Value: "ignored"},
	}
	ctx := domain.WithRootExecution(domain.NewContextWithTrustedHeaders(context.Background(), trusted), domain.ExecutionAgent, "turn-1")
	resolver.IndexSandbox(ctx, sandbox)
	token, release, err := resolver.BindExecution(ctx, sandbox)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	binding, err := resolver.ResolveCapabilitySandbox(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.TrustedHeader{
		{Name: "x-octobus-ext-user-id", Value: "user-1"},
		{Name: "x-octobus-ext-role", Value: "admin"},
		{Name: "x-octobus-ext-role", Value: "auditor"},
	}
	if !reflect.DeepEqual(binding.TrustedHeaders, want) {
		t.Fatalf("trusted headers = %#v, want %#v", binding.TrustedHeaders, want)
	}

	if binding.Execution.ClientRequestID != "turn-1" {
		t.Fatal("execution not indexed")
	}
	resolver.IndexSandbox(context.Background(), sandbox)
	binding, err = resolver.ResolveCapabilitySandbox(context.Background(), "sandbox-token")
	if err != nil {
		t.Fatal(err)
	}
	if len(binding.TrustedHeaders) != 0 {
		t.Fatalf("ordinary re-index retained trusted headers: %#v", binding.TrustedHeaders)
	}

	resolver.IndexSandbox(ctx, sandbox)
	if _, err := resolver.ResolveCapabilitySandbox(ctx, token); err != nil {
		t.Fatal("re-index revoked a live execution")
	}
	if err := resolver.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolveCapabilitySandbox(ctx, token); err == nil {
		t.Fatal("execution token survived resolver rebuild")
	}
	binding, err = resolver.ResolveCapabilitySandbox(context.Background(), "sandbox-token")
	if err != nil {
		t.Fatal(err)
	}
	if len(binding.TrustedHeaders) != 0 || binding.Execution.ClientRequestID != "" {
		t.Fatalf("resolver rebuild retained trusted headers: %#v", binding.TrustedHeaders)
	}
}
