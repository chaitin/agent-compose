package adapters

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/llms"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	"github.com/chaitin/agent-compose/pkg/storage/configstore"
)

// LLMClient makes daemon-side model calls for LLMService and Scheduler.
type LLMClient struct {
	config *appconfig.Config
	store  *configstore.ConfigStore
	client *http.Client
}

func NewLLMClient(config *appconfig.Config, store *configstore.ConfigStore) *LLMClient {
	var timeout time.Duration
	if config != nil {
		timeout = config.LLMTimeout
	}
	return &LLMClient{
		config: config,
		store:  store,
		client: &http.Client{Timeout: timeout},
	}
}

// Generate is the daemon-wide LLMService call. It has no Agent configuration.
func (c *LLMClient) Generate(ctx context.Context, prompt, model, outputSchemaJSON string) (llms.GenerateResult, error) {
	if c == nil || c.store == nil {
		return llms.GenerateResult{}, fmt.Errorf("llm client is unavailable")
	}
	target, err := llms.ResolveAgentLLMTarget(ctx, llms.AgentLLMTargetRequest{
		Config: c.config,
		Store:  c.store,
		Model:  model,
	})
	if err != nil {
		return llms.GenerateResult{}, err
	}
	return c.generate(ctx, target, prompt, outputSchemaJSON)
}

func (c *LLMClient) generateForAgent(ctx context.Context, request schedulers.HostLLMGenerateRequest) (llms.GenerateResult, error) {
	if c == nil || c.store == nil {
		return llms.GenerateResult{}, fmt.Errorf("llm client is unavailable")
	}
	agentKind := firstNonEmpty(strings.TrimSpace(request.AgentKind), domain.DefaultAgentProvider)
	// The zero dialect leaves catalog protocol preference at the daemon default
	// when fallback is allowed.
	dialect, _ := llms.DialectFor(agentKind)
	if credential, ok := llms.ClassifyDeclaredLLMCredential(request.EnvItems); ok && !credential.Absorbed {
		return llms.GenerateResult{}, fmt.Errorf("scheduler.llm cannot use the Agent's declared %s connection", credential.EnvName)
	}
	target, err := llms.ResolveAgentLLMTarget(ctx, llms.AgentLLMTargetRequest{
		Config:   c.config,
		Store:    c.store,
		Dialect:  dialect,
		Model:    request.Model,
		AgentEnv: request.EnvItems,
	})
	if err != nil {
		return llms.GenerateResult{}, err
	}
	return c.generate(ctx, target, request.Prompt, request.OutputSchema)
}

func (c *LLMClient) generate(ctx context.Context, target llms.ResolvedTarget, prompt, outputSchemaJSON string) (llms.GenerateResult, error) {
	client := c.client
	if llms.IsDeclaredConnectionID(target.Provider.ID) {
		// Never follow a redirect with project-provided credentials such as x-api-key.
		scoped := *client
		scoped.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &scoped
	}
	return llms.Generate(ctx, client, llms.GenerateRequest{
		Endpoint:         target.Endpoint,
		Protocol:         target.WireAPI,
		Prompt:           prompt,
		Model:            firstNonEmpty(target.Model.ID, target.Model.Name),
		OutputSchemaJSON: outputSchemaJSON,
		Headers:          target.Headers,
		MaxOutputTokens:  firstPositive(target.MaxOutputTokens, configuredMaxOutputTokens(c.config)),
	})
}

func configuredMaxOutputTokens(config *appconfig.Config) int {
	if config == nil {
		return 0
	}
	return config.LLMMaxOutputTokens
}

func firstPositive(values ...int) int {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
