package adapters

import (
	"context"

	"github.com/chaitin/agent-compose/pkg/capabilities"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runs"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
)

// CapabilityGuideWriterDeps groups the dependencies NewCapabilityGuideWriter
// uses to construct a sandboxes.CapabilityGuideWriter callback.
type CapabilityGuideWriterDeps struct {
	Provider      capabilities.Provider
	ProviderFunc  func() capabilities.Provider
	Store         runs.SandboxRuntimeStore
	Streams       *sandboxes.StreamBroker
	Config        *appconfig.Config
	AgentExecutor *AgentExecutor
}

// NewCapabilityGuideWriter constructs a sandboxes.CapabilityGuideWriter that
// falls back to sandbox capset tags when capsetIDs is empty, strips caller
// request metadata so standalone sandbox guides stay identity-free, and pushes
// the rendered guide into non-mounted guest runtimes via AgentExecutor.
func NewCapabilityGuideWriter(deps CapabilityGuideWriterDeps) sandboxes.CapabilityGuideWriter {
	return func(ctx context.Context, session *domain.Sandbox, capsetIDs []string) {
		if len(capsetIDs) == 0 {
			capsetIDs = capabilities.SandboxCapsets(session)
		}
		provider := deps.Provider
		if deps.ProviderFunc != nil {
			provider = deps.ProviderFunc()
		}
		runs.WriteCapabilityGuide(domain.NewContextWithRequestMetadata(ctx, domain.RequestMetadata{}), runs.CapabilityGuideDeps{
			Provider:       provider,
			Store:          deps.Store,
			Streams:        deps.Streams,
			Config:         deps.Config,
			WriteGuestFile: deps.AgentExecutor.GuestFileWriterFor(session),
		}, session, capsetIDs)
	}
}
