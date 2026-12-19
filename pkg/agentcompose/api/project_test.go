package api

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/compose"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sources"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

func TestProjectToProtoOnlyIncludesCurrentRevisionArtifacts(t *testing.T) {
	project := domain.ProjectRecord{ID: "project", Name: "current-name", CurrentRevision: 2}
	agents := []domain.ProjectAgentRecord{{ProjectID: "project", AgentName: "old", Revision: 1}, {ProjectID: "project", AgentName: "current", Revision: 2}}
	schedulers := []domain.ProjectSchedulerRecord{{ProjectID: "project", SchedulerID: "old", Revision: 1}, {ProjectID: "project", SchedulerID: "current", Revision: 2}}
	revisionSpec := &agentcomposev2.ProjectSpec{Name: "historical-name"}
	result := ProjectToProto(project, revisionSpec, agents, schedulers)
	if len(result.GetAgents()) != 1 || result.GetAgents()[0].GetAgentName() != "current" {
		t.Fatalf("agents = %#v", result.GetAgents())
	}
	if len(result.GetSchedulers()) != 1 || result.GetSchedulers()[0].GetSchedulerId() != "current" {
		t.Fatalf("schedulers = %#v", result.GetSchedulers())
	}
	if result.GetSummary().GetAgentCount() != 1 || result.GetSummary().GetSchedulerCount() != 1 {
		t.Fatalf("summary = %#v", result.GetSummary())
	}
	if result.GetSpec() != revisionSpec || result.GetSpec().GetName() != "historical-name" {
		t.Fatalf("returned revision spec = %#v, want unchanged input %#v", result.GetSpec(), revisionSpec)
	}
}

func TestResolvedTriggerPreservesDeclaredSpec(t *testing.T) {
	declared := &agentcomposev2.TriggerSpec{Name: "later", Kind: agentcomposev2.TriggerKind_TRIGGER_KIND_TIMEOUT, Timeout: "2s", Prompt: "continue", SandboxPolicy: agentcomposev2.SchedulerSandboxPolicy_SCHEDULER_SANDBOX_POLICY_STICKY}
	trigger := domain.SchedulerTrigger{ID: "trigger-id", Kind: domain.SchedulerTriggerKindTimeout, IntervalMs: 2000, Enabled: true, NextFireAt: time.Unix(10, 0)}
	resolved := resolvedTriggerToProto(trigger, declared)
	if resolved.GetTriggerId() != "trigger-id" || resolved.GetSpec().GetName() != "later" || resolved.GetSpec().GetTimeout() != "2s" || resolved.GetSpec().GetPrompt() != "continue" || resolved.GetSpec().GetInterval() != "" {
		t.Fatalf("resolved = %#v", resolved)
	}
	declared.Prompt = "changed"
	if resolved.GetSpec().GetPrompt() != "continue" {
		t.Fatal("resolved trigger aliases declared spec")
	}
}

func TestProjectSpecToProtoRejectsUnresolvedSchedulerScriptURL(t *testing.T) {
	raw, err := compose.Parse([]byte("name: unresolved-url\nagents:\n  reviewer:\n    scheduler:\n      script:\n        provider: file\n        path: ./scheduler.js\n"))
	if err != nil {
		t.Fatal(err)
	}
	normalized, err := compose.Normalize(raw, compose.NormalizeOptions{ComposePath: "/project/agent-compose.yml"})
	if err != nil {
		t.Fatal(err)
	}
	if result := ProjectSpecToProto(normalized); result != nil {
		t.Fatalf("ProjectSpecToProto unresolved result = %#v", result)
	}
	if _, err := ProjectSpecToProtoChecked(normalized); err == nil || !strings.Contains(err.Error(), "unresolved") {
		t.Fatalf("ProjectSpecToProtoChecked error = %v", err)
	}
	if result := SchedulerSpecToProto(normalized.Agents[0].Scheduler); result != nil {
		t.Fatalf("SchedulerSpecToProto unresolved result = %#v", result)
	}
}

func TestProjectSpecToProtoURLSnapshotMatchesInline(t *testing.T) {
	const script = `scheduler.interval("hourly-review", "1h");`
	inlineRaw, _ := compose.Parse([]byte("name: proto-snapshot\nagents:\n  reviewer:\n    scheduler:\n      script: '" + script + "'\n"))
	inline, err := compose.Normalize(inlineRaw, compose.NormalizeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	urlRaw, _ := compose.Parse([]byte("name: proto-snapshot\nagents:\n  reviewer:\n    scheduler:\n      script:\n        provider: http\n        url: https://example.test/scheduler.js\n"))
	fromURL, err := compose.Normalize(urlRaw, compose.NormalizeOptions{
		ResolveScriptURLs: true,
		ScriptSourceResolver: compose.ScriptSourceResolverFunc(func(context.Context, sources.Source) ([]byte, error) {
			return []byte(script), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	inlineProto, err := ProjectSpecToProtoChecked(inline)
	if err != nil {
		t.Fatal(err)
	}
	urlProto, err := ProjectSpecToProtoChecked(fromURL)
	if err != nil {
		t.Fatal(err)
	}
	if inlineProto.String() != urlProto.String() {
		t.Fatalf("proto snapshots differ:\n%s\n%s", inlineProto, urlProto)
	}
}

func TestProjectSpecToProtoIncludesSchedulerScript(t *testing.T) {
	const script = `scheduler.interval("hourly-review", "1h");`
	spec := &compose.NormalizedProjectSpec{
		Name: "inline-script",
		Agents: []compose.NormalizedAgentSpec{{
			Name: "reviewer",
			Driver: &compose.NormalizedDriverSpec{
				Name:    compose.DriverBoxlite,
				Boxlite: &compose.BoxliteDriverSpec{},
			},
			Scheduler: &compose.NormalizedSchedulerSpec{
				Enabled:           true,
				SandboxPolicy:     "sticky",
				ConcurrencyPolicy: "parallel",
				DisplayName:       "Hourly review",
				Description:       "Reviews pending changes every hour",
				Model:             "baizhi/deepseek-review",
				Script:            script,
				RunTimeout:        "2h",
			},
		}},
	}

	response := ProjectSpecToProto(spec)
	if response == nil || len(response.GetAgents()) != 1 || response.GetAgents()[0].GetScheduler() == nil {
		t.Fatalf("ProjectSpecToProto scheduler missing: %#v", response)
	}
	scheduler := response.GetAgents()[0].GetScheduler()
	if scheduler.GetScript() != script {
		t.Fatalf("scheduler script = %q, want %q", scheduler.GetScript(), script)
	}
	if scheduler.GetSandboxPolicy() != agentcomposev2.SchedulerSandboxPolicy_SCHEDULER_SANDBOX_POLICY_STICKY {
		t.Fatalf("scheduler sandbox policy = %q, want sticky", scheduler.GetSandboxPolicy())
	}
	if scheduler.GetConcurrencyPolicy() != agentcomposev2.SchedulerConcurrencyPolicy_SCHEDULER_CONCURRENCY_POLICY_PARALLEL {
		t.Fatalf("scheduler concurrency policy = %q, want parallel", scheduler.GetConcurrencyPolicy())
	}
	if scheduler.GetDisplayName() != "Hourly review" || scheduler.GetDescription() != "Reviews pending changes every hour" {
		t.Fatalf("scheduler presentation = %#v", scheduler)
	}
	decodedScheduler, issues := schedulerSpecFromProto("agents[0].scheduler", scheduler)
	if len(issues) > 0 {
		t.Fatalf("schedulerSpecFromProto issues = %#v", issues)
	}
	if scheduler.GetModel() != "baizhi/deepseek-review" {
		t.Fatalf("scheduler model = %q", scheduler.GetModel())
	}
	if decodedScheduler == nil || decodedScheduler.SandboxPolicy == nil || *decodedScheduler.SandboxPolicy != "sticky" ||
		decodedScheduler.ConcurrencyPolicy == nil || *decodedScheduler.ConcurrencyPolicy != "parallel" ||
		decodedScheduler.DisplayName != "Hourly review" || decodedScheduler.Description != "Reviews pending changes every hour" ||
		decodedScheduler.Model != "baizhi/deepseek-review" || decodedScheduler.RunTimeout != "2h" {
		t.Fatalf("decoded scheduler = %#v", decodedScheduler)
	}
	if got := len(scheduler.GetTriggers()); got != 0 {
		t.Fatalf("scheduler triggers = %d, want 0", got)
	}
}

func TestProjectSpecToProtoIncludesJupyter(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{
		Name: "jupyter",
		Agents: []compose.NormalizedAgentSpec{{
			Name: "reviewer",
			Driver: &compose.NormalizedDriverSpec{
				Name:   compose.DriverDocker,
				Docker: &compose.DockerDriverSpec{},
			},
			Jupyter: &compose.JupyterSpec{Enabled: true, GuestPort: 8888},
		}},
	}

	response := ProjectSpecToProto(spec)
	if response == nil || len(response.GetAgents()) != 1 || response.GetAgents()[0].GetJupyter() == nil {
		t.Fatalf("ProjectSpecToProto jupyter missing: %#v", response)
	}
	jupyter := response.GetAgents()[0].GetJupyter()
	if !jupyter.GetEnabled() || jupyter.GetGuestPort() != 8888 {
		t.Fatalf("jupyter = %#v, want enabled guest port 8888", jupyter)
	}
}

func TestDriverYAMLShapeRequiresMatchingNameAndConfig(t *testing.T) {
	tests := []struct {
		name       string
		driver     *agentcomposev2.DriverSpec
		wantConfig string
		wantIssue  bool
	}{
		{
			name: "matching docker",
			driver: &agentcomposev2.DriverSpec{
				Name:   compose.DriverDocker,
				Config: &agentcomposev2.DriverSpec_Docker{Docker: &agentcomposev2.DockerDriverSpec{Host: "unix:///docker.sock"}},
			},
			wantConfig: compose.DriverDocker,
		},
		{
			name: "missing name",
			driver: &agentcomposev2.DriverSpec{
				Config: &agentcomposev2.DriverSpec_Docker{Docker: &agentcomposev2.DockerDriverSpec{}},
			},
			wantIssue: true,
		},
		{
			name: "missing config",
			driver: &agentcomposev2.DriverSpec{
				Name: compose.DriverDocker,
			},
			wantIssue: true,
		},
		{
			name: "mismatched config",
			driver: &agentcomposev2.DriverSpec{
				Name:   compose.DriverDocker,
				Config: &agentcomposev2.DriverSpec_Boxlite{Boxlite: &agentcomposev2.BoxliteDriverSpec{}},
			},
			wantIssue: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decoded, issues := driverSpecFromProto("agents.worker.driver", test.driver)
			if test.wantIssue {
				if len(issues) != 1 || decoded != nil {
					t.Fatalf("driver=%#v issues=%#v", decoded, issues)
				}
				return
			}
			if len(issues) != 0 || decoded == nil || (test.wantConfig == compose.DriverDocker && decoded.Docker == nil) {
				t.Fatalf("driver=%#v issues=%#v", decoded, issues)
			}
		})
	}
}

func TestAgentEnablementRoundTripsThroughAPIShape(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{
		Name: "enablement",
		Agents: []compose.NormalizedAgentSpec{{
			Name:     "reviewer",
			Enabled:  false,
			Provider: "codex",
		}},
	}

	protoSpec := ProjectSpecToProto(spec)
	if protoSpec == nil || len(protoSpec.GetAgents()) != 1 || protoSpec.GetAgents()[0].GetEnabled() {
		t.Fatalf("ProjectSpecToProto enablement = %#v", protoSpec)
	}
	decodedAgents, issues := agentsFromProto(protoSpec.GetAgents())
	if len(issues) != 0 {
		t.Fatalf("agentsFromProto issues = %#v", issues)
	}
	reviewer, ok := decodedAgents["reviewer"]
	if !ok || reviewer.Enabled == nil || *reviewer.Enabled {
		t.Fatalf("agentsFromProto = %#v", decodedAgents)
	}
}

func TestAgentYAMLMapPreservesOmittedEnablement(t *testing.T) {
	parsed, issues := ProjectSpecFromProto(&agentcomposev2.ProjectSpec{
		Name: "enablement",
		Agents: []*agentcomposev2.AgentSpec{{
			Name:     "reviewer",
			Provider: "codex",
		}},
	})
	if len(issues) != 0 {
		t.Fatalf("ProjectSpecFromProto issues = %#v", issues)
	}
	reviewer, ok := parsed.Agents["reviewer"]
	if !ok {
		t.Fatalf("parsed agents = %#v", parsed.Agents)
	}
	if reviewer.Enabled != nil {
		t.Fatalf("ProjectSpecFromProto materialized omitted enabled = %#v", reviewer.Enabled)
	}

	normalized, err := compose.Normalize(parsed, compose.NormalizeOptions{})
	if err != nil {
		t.Fatalf("normalize spec: %v", err)
	}
	if len(normalized.Agents) != 1 || !normalized.Agents[0].Enabled {
		t.Fatalf("omitted API enablement normalized as disabled: %#v", normalized.Agents)
	}
}

func TestIntegrationAgentPresentationMetadataRoundTripsThroughProtoAndCompose(t *testing.T) {
	parsed, issues := ProjectSpecFromProto(&agentcomposev2.ProjectSpec{
		Name: "presentation",
		Agents: []*agentcomposev2.AgentSpec{{
			Name:        "legacy-agent-bfe5286dc77f",
			DisplayName: "通用助手",
			Description: "处理日常通用任务",
			Provider:    "codex",
		}},
	})
	if len(issues) != 0 {
		t.Fatalf("ProjectSpecFromProto issues = %#v", issues)
	}
	normalized, err := compose.Normalize(parsed, compose.NormalizeOptions{})
	if err != nil {
		t.Fatalf("normalize project spec: %v", err)
	}
	response := ProjectSpecToProto(normalized)
	if response == nil || len(response.GetAgents()) != 1 {
		t.Fatalf("ProjectSpecToProto response = %#v", response)
	}
	agent := response.GetAgents()[0]
	if agent.GetName() != "legacy-agent-bfe5286dc77f" || agent.GetDisplayName() != "通用助手" || agent.GetDescription() != "处理日常通用任务" {
		t.Fatalf("round-tripped agent = %#v", agent)
	}
}

func TestIntegrationSchedulerConcurrencyPolicyRoundTripsThroughProtoAndCompose(t *testing.T) {
	raw, err := compose.Parse([]byte(`
name: scheduler-policy-round-trip
agents:
  reviewer:
    provider: codex
    driver:
      docker: {}
    scheduler:
      enabled: true
      display_name: Review queue
      description: Processes every pending review
      sandbox_policy: sticky
      concurrency_policy: parallel
      triggers:
        - name: hourly
          cron: "0 * * * *"
          timezone: Asia/Shanghai
          prompt: Review hourly changes
        - name: frequent
          interval: 5m
          prompt: Review recent changes
        - name: later
          timeout: 30s
          prompt: Review after delay
        - name: requested
          event:
            topic: review.requested
          prompt: Review requested change
`))
	if err != nil {
		t.Fatalf("parse authoring YAML: %v", err)
	}
	normalized, err := compose.Normalize(raw, compose.NormalizeOptions{})
	if err != nil {
		t.Fatalf("normalize authoring YAML: %v", err)
	}
	if len(normalized.Agents) != 1 || normalized.Agents[0].Scheduler == nil || normalized.Agents[0].Scheduler.ConcurrencyPolicy != domain.SchedulerConcurrencyPolicyParallel {
		t.Fatalf("normalized scheduler = %#v", normalized.Agents)
	}

	wireSpec, err := ProjectSpecToProtoChecked(normalized)
	if err != nil {
		t.Fatalf("convert normalized project to protobuf: %v", err)
	}
	if got := wireSpec.GetAgents()[0].GetScheduler().GetConcurrencyPolicy(); got != agentcomposev2.SchedulerConcurrencyPolicy_SCHEDULER_CONCURRENCY_POLICY_PARALLEL {
		t.Fatalf("protobuf concurrency policy = %q, want parallel", got)
	}
	if got := wireSpec.GetAgents()[0].GetScheduler().GetTriggers()[0].GetTimezone(); got != "Asia/Shanghai" {
		t.Fatalf("protobuf cron timezone = %q", got)
	}
	reparsed, issues := ProjectSpecFromProto(wireSpec)
	if len(issues) != 0 {
		t.Fatalf("decode protobuf project: %#v", issues)
	}
	roundTripped, err := compose.Normalize(reparsed, compose.NormalizeOptions{})
	if err != nil {
		t.Fatalf("normalize decoded spec: %v", err)
	}
	if len(roundTripped.Agents) != 1 || roundTripped.Agents[0].Scheduler == nil {
		t.Fatalf("round-tripped agents = %#v", roundTripped.Agents)
	}
	scheduler := roundTripped.Agents[0].Scheduler
	if scheduler.ConcurrencyPolicy != domain.SchedulerConcurrencyPolicyParallel || scheduler.SandboxPolicy != domain.SchedulerSandboxPolicySticky || len(scheduler.Triggers) != 4 {
		t.Fatalf("round-tripped scheduler = %#v", scheduler)
	}
	for index, kind := range []string{"cron", "interval", "timeout", "event"} {
		if scheduler.Triggers[index].Kind != kind {
			t.Fatalf("round-tripped trigger %d = %#v, want kind %q", index, scheduler.Triggers[index], kind)
		}
	}
	if scheduler.Triggers[0].Timezone != "Asia/Shanghai" {
		t.Fatalf("round-tripped cron timezone = %q", scheduler.Triggers[0].Timezone)
	}
}

func TestIntegrationProjectSpecRichConfigurationRoundTripsThroughServiceShape(t *testing.T) {
	raw, err := compose.Parse([]byte(`
name: rich-service-round-trip
variables:
  API_TOKEN:
    value: ${API_TOKEN}
    secret: true
mcp_servers:
  local-tools:
    type: local
    command: npx
    args: ["-y", "@example/mcp-server"]
    env:
      TOOL_MODE: strict
  issue-tracker:
    type: remote
    transport: http
    url: https://issues.example.test/mcp
    headers:
      Authorization: Bearer ${ISSUE_TOKEN}
volumes:
  cache:
    name: shared-review-cache
    driver: local
    external: true
    labels:
      purpose: review
    options:
      device: /var/cache/reviews
agents:
  reviewer:
    enabled: true
    display_name: Release reviewer
    description: Reviews release candidates
    provider: codex
    model: gpt-test
    system_prompt: Review every release carefully.
    image: reviewer:test
    build:
      context: ./guest
      dockerfile: Dockerfile.review
      target: runtime
      args:
        CHANNEL: stable
      platforms: [linux/amd64]
      tags: [reviewer:latest]
      no_cache: true
      pull: true
    driver:
      docker:
        host: unix:///var/run/docker.sock
    env:
      LOG_LEVEL: debug
      SERVICE_TOKEN:
        value: ${SERVICE_TOKEN}
        secret: true
    capset_ids: [engineering, audit]
    skills:
      - name: release-check
        provider: git
        url: https://example.test/skills.git
        path: skills/release-check
        ref: main
        username: ${SKILL_USER}
        password: ${SKILL_PASSWORD}
        token: ${SKILL_TOKEN}
    mcp_servers:
      - local-tools
      - name: audit-api
        type: remote
        transport: sse
        url: https://audit.example.test/sse
        headers:
          Authorization: Bearer ${AUDIT_TOKEN}
    volumes:
      - type: volume
        source: cache
        target: /cache
        read_only: true
      - type: bind
        source: ./reports
        target: /workspace/reports
    scheduler:
      enabled: true
      sandbox_policy: sticky
      concurrency_policy: parallel
      triggers:
        - name: hourly-review
          cron: "0 * * * *"
          prompt: Review current release state
    jupyter:
      enabled: true
      guest_port: 8888
    sandbox:
      stopped_runtime_policy: remove
`))
	if err != nil {
		t.Fatalf("parse rich project: %v", err)
	}
	composePath := filepath.Join(t.TempDir(), "agent-compose.yaml")
	normalizeOptions := compose.NormalizeOptions{
		ComposePath: composePath,
		Env: map[string]string{
			"API_TOKEN":      "${API_TOKEN}",
			"ISSUE_TOKEN":    "${ISSUE_TOKEN}",
			"SERVICE_TOKEN":  "${SERVICE_TOKEN}",
			"SKILL_USER":     "${SKILL_USER}",
			"SKILL_PASSWORD": "${SKILL_PASSWORD}",
			"SKILL_TOKEN":    "${SKILL_TOKEN}",
			"AUDIT_TOKEN":    "${AUDIT_TOKEN}",
		},
	}
	normalized, err := compose.Normalize(raw, normalizeOptions)
	if err != nil {
		t.Fatalf("normalize rich project: %v", err)
	}
	wireSpec, err := ProjectSpecToProtoChecked(normalized)
	if err != nil {
		t.Fatalf("convert rich project to protobuf: %v", err)
	}
	reparsed, issues := ProjectSpecFromProto(wireSpec)
	if len(issues) != 0 {
		t.Fatalf("decode rich project: %#v", issues)
	}
	roundTripped, err := compose.Normalize(reparsed, normalizeOptions)
	if err != nil {
		t.Fatalf("normalize rich service spec: %v", err)
	}

	if token := roundTripped.Variables["API_TOKEN"]; token.Value != "${API_TOKEN}" || !token.Secret {
		t.Fatalf("round-tripped project variable = %#v", token)
	}
	volume := roundTripped.Volumes["cache"]
	if volume.Name != "shared-review-cache" || !volume.External || volume.Labels["purpose"] != "review" || volume.Options["device"] != "/var/cache/reviews" {
		t.Fatalf("round-tripped project volume = %#v", volume)
	}
	if len(roundTripped.MCPServers) != 2 || roundTripped.MCPServers["local-tools"].Command != "npx" || roundTripped.MCPServers["issue-tracker"].Transport != "http" {
		t.Fatalf("round-tripped project MCP servers = %#v", roundTripped.MCPServers)
	}
	if len(roundTripped.Agents) != 1 {
		t.Fatalf("round-tripped agents = %#v", roundTripped.Agents)
	}
	agent := roundTripped.Agents[0]
	if agent.Build == nil || agent.Build.Dockerfile != "Dockerfile.review" || !agent.Build.NoCache || !agent.Build.Pull || len(agent.Build.Args) != 1 {
		t.Fatalf("round-tripped build = %#v", agent.Build)
	}
	if agent.Driver == nil || agent.Driver.Docker == nil || agent.Driver.Docker.Host != "unix:///var/run/docker.sock" {
		t.Fatalf("round-tripped driver = %#v", agent.Driver)
	}
	if len(agent.Skills) != 1 || agent.Skills[0].Name != "release-check" || agent.Skills[0].Token != "${SKILL_TOKEN}" {
		t.Fatalf("round-tripped skills = %#v", agent.Skills)
	}
	if len(agent.MCPServers) != 2 || agent.MCPServers["audit-api"].Transport != "sse" {
		t.Fatalf("round-tripped agent MCP servers = %#v", agent.MCPServers)
	}
	if len(agent.Volumes) != 2 || !agent.Volumes[0].ReadOnly || agent.Volumes[1].Type != "bind" {
		t.Fatalf("round-tripped mounts = %#v", agent.Volumes)
	}
	if agent.Jupyter == nil || !agent.Jupyter.Enabled || agent.Jupyter.GuestPort != 8888 {
		t.Fatalf("round-tripped jupyter = %#v", agent.Jupyter)
	}
	if agent.PolicyBlock() == nil || agent.PolicyBlock().StoppedRuntimePolicy != domain.StoppedRuntimePolicyRemove {
		t.Fatalf("round-tripped sandbox = %#v", agent.PolicyBlock())
	}
	if agent.Scheduler == nil || agent.Scheduler.ConcurrencyPolicy != domain.SchedulerConcurrencyPolicyParallel {
		t.Fatalf("round-tripped scheduler = %#v", agent.Scheduler)
	}
}

func TestIntegrationProjectSpecToProtoIncludesWorkspaceRegistry(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{
		Name: "workspace-registry",
		Workspaces: map[string]compose.WorkspaceSpec{
			"docs": {Name: "docs", Provider: "git", URL: "https://example.test/docs.git", Ref: "abc123", Target: "docs"},
			"repo": {Name: "repo", Provider: "file", Path: "."},
		},
		Agents: []compose.NormalizedAgentSpec{{
			Name:      "reviewer",
			Workspace: &compose.WorkspaceSpec{Provider: "file", Path: "."},
			Driver:    &compose.NormalizedDriverSpec{Name: compose.DriverDocker, Docker: &compose.DockerDriverSpec{}},
		}},
	}

	response := ProjectSpecToProto(spec)
	if response == nil || len(response.GetWorkspaces()) != 2 {
		t.Fatalf("ProjectSpecToProto workspaces = %#v", response)
	}
	if response.GetWorkspaces()[0].GetName() != "docs" || response.GetWorkspaces()[0].GetWorkspace().GetProvider() != "git" || response.GetWorkspaces()[0].GetWorkspace().GetRef() != "abc123" {
		t.Fatalf("first workspace = %#v", response.GetWorkspaces()[0])
	}
	if response.GetWorkspaces()[1].GetName() != "repo" || response.GetWorkspaces()[1].GetWorkspace().GetName() != "" {
		t.Fatalf("second workspace = %#v", response.GetWorkspaces()[1])
	}
}

func TestIntegrationProjectSpecYAMLShapeIncludesWorkspaceRegistry(t *testing.T) {
	parsed, issues := ProjectSpecFromProto(&agentcomposev2.ProjectSpec{
		Name: "workspace-shape",
		Workspaces: []*agentcomposev2.NamedWorkspaceSpec{{
			Name:      "repo",
			Workspace: &agentcomposev2.WorkspaceSpec{Provider: "git", Url: "https://example.test/repo.git", Ref: "abc123", Target: "."},
		}},
		Agents: []*agentcomposev2.AgentSpec{{
			Name:      "reviewer",
			Workspace: &agentcomposev2.WorkspaceSpec{Name: "repo"},
		}},
	})
	if len(issues) != 0 {
		t.Fatalf("ProjectSpecFromProto issues = %#v", issues)
	}
	if len(parsed.Workspaces) != 1 {
		t.Fatalf("workspaces = %#v", parsed.Workspaces)
	}
	repo, ok := parsed.Workspaces["repo"]
	if !ok || repo.Ref != "abc123" || repo.Target != "." {
		t.Fatalf("repo workspace = %#v", parsed.Workspaces["repo"])
	}
	reviewer, ok := parsed.Agents["reviewer"]
	if !ok {
		t.Fatalf("agents = %#v", parsed.Agents)
	}
	if reviewer.Workspace == nil || reviewer.Workspace.Name != "repo" {
		t.Fatalf("reviewer workspace = %#v", reviewer.Workspace)
	}
}

func TestProjectSpecToProtoIncludesMCPServers(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{
		Name: "mcp",
		MCPServers: map[string]compose.NormalizedMCPServerSpec{
			"docs": {Type: "remote", Transport: "http", URL: "https://docs.example.com/mcp"},
		},
		Agents: []compose.NormalizedAgentSpec{{
			Name:     "reviewer",
			Provider: "codex",
			Driver: &compose.NormalizedDriverSpec{
				Name:   compose.DriverDocker,
				Docker: &compose.DockerDriverSpec{},
			},
			MCPServers: map[string]compose.NormalizedMCPServerSpec{
				"docs": {Type: "remote", Transport: "http", URL: "https://docs.example.com/mcp"},
			},
		}},
	}

	response := ProjectSpecToProto(spec)
	if response == nil || len(response.GetMcpServers()) != 1 {
		t.Fatalf("project mcp servers missing: %#v", response)
	}
	if response.GetMcpServers()[0].GetName() != "docs" || response.GetMcpServers()[0].GetUrl() != "https://docs.example.com/mcp" {
		t.Fatalf("project mcp servers = %#v", response.GetMcpServers())
	}
	if len(response.GetAgents()) != 1 || len(response.GetAgents()[0].GetMcpServers()) != 1 {
		t.Fatalf("agent mcp servers missing: %#v", response.GetAgents())
	}
}

func TestProjectSpecYAMLShapeIncludesMCPServers(t *testing.T) {
	parsed, issues := ProjectSpecFromProto(ProjectSpecToProto(&compose.NormalizedProjectSpec{
		Name: "mcp",
		MCPServers: map[string]compose.NormalizedMCPServerSpec{
			"filesystem": {Type: "local", Command: "npx", Args: []string{"server"}},
		},
		Agents: []compose.NormalizedAgentSpec{{
			Name:     "reviewer",
			Provider: "claude",
			Driver: &compose.NormalizedDriverSpec{
				Name:   compose.DriverDocker,
				Docker: &compose.DockerDriverSpec{},
			},
			MCPServers: map[string]compose.NormalizedMCPServerSpec{
				"filesystem": {Type: "local", Command: "npx", Args: []string{"server"}},
			},
		}},
	}))
	if len(issues) > 0 {
		t.Fatalf("issues = %#v", issues)
	}
	if len(parsed.MCPServers) != 1 {
		t.Fatalf("project mcp servers = %#v", parsed.MCPServers)
	}
	reviewer, ok := parsed.Agents["reviewer"]
	if !ok {
		t.Fatalf("agents = %#v", parsed.Agents)
	}
	if len(reviewer.MCPServers) != 1 || reviewer.MCPServers[0].Name != "filesystem" {
		t.Fatalf("agent mcp servers = %#v", reviewer.MCPServers)
	}
}

func TestProjectSpecFromProtoPreservesTriggerKindPresence(t *testing.T) {
	tests := []struct {
		name         string
		trigger      *agentcomposev2.TriggerSpec
		wantContains string
	}{
		{
			name: "cron kind with empty expression reports cron validation",
			trigger: &agentcomposev2.TriggerSpec{
				Name:   "bad-cron",
				Kind:   agentcomposev2.TriggerKind_TRIGGER_KIND_CRON,
				Prompt: "tick",
			},
			wantContains: "cron",
		},
		{
			name: "interval kind with empty duration reports interval validation",
			trigger: &agentcomposev2.TriggerSpec{
				Name:   "bad-interval",
				Kind:   agentcomposev2.TriggerKind_TRIGGER_KIND_INTERVAL,
				Prompt: "tick",
			},
			wantContains: "interval",
		},
		{
			name: "timeout kind with empty duration reports timeout validation",
			trigger: &agentcomposev2.TriggerSpec{
				Name:   "bad-timeout",
				Kind:   agentcomposev2.TriggerKind_TRIGGER_KIND_TIMEOUT,
				Prompt: "tick",
			},
			wantContains: "timeout",
		},
		{
			name: "event kind with nil event reports event validation",
			trigger: &agentcomposev2.TriggerSpec{
				Name:   "bad-event",
				Kind:   agentcomposev2.TriggerKind_TRIGGER_KIND_EVENT,
				Prompt: "tick",
			},
			wantContains: "event",
		},
		{
			name: "unknown enum value is rejected",
			trigger: &agentcomposev2.TriggerSpec{
				Name:   "unknown-kind",
				Kind:   agentcomposev2.TriggerKind(99),
				Prompt: "tick",
			},
			wantContains: "trigger",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, issues := ProjectSpecFromProto(&agentcomposev2.ProjectSpec{
				Name: "demo",
				Agents: []*agentcomposev2.AgentSpec{
					{
						Name:  "worker",
						Image: "alpine:latest",
						Scheduler: &agentcomposev2.SchedulerSpec{
							Enabled:  true,
							Triggers: []*agentcomposev2.TriggerSpec{tc.trigger},
						},
					},
				},
			})
			if len(issues) > 0 {
				matched := false
				for _, issue := range issues {
					if strings.Contains(strings.ToLower(issue.GetPath()+" "+issue.GetMessage()), tc.wantContains) {
						matched = true
						break
					}
				}
				if !matched {
					t.Fatalf("proto issues = %#v, want match containing %q", issues, tc.wantContains)
				}
				return
			}
			_, err := compose.Normalize(raw, compose.NormalizeOptions{})
			if err == nil {
				t.Fatalf("expected compose.Normalize error for %s, got nil", tc.name)
			}
			if !strings.Contains(strings.ToLower(err.Error()), tc.wantContains) {
				t.Fatalf("compose.Normalize error = %q, want substring %q", err.Error(), tc.wantContains)
			}
		})
	}
}

func TestProjectSpecFromProtoPreservesEmptyResourcesStruct(t *testing.T) {
	raw, issues := ProjectSpecFromProto(&agentcomposev2.ProjectSpec{
		Name: "demo",
		Agents: []*agentcomposev2.AgentSpec{
			{
				Name:  "worker",
				Image: "alpine:latest",
				Sandbox: &agentcomposev2.SandboxSpec{
					Resources: &agentcomposev2.SandboxResourcesSpec{},
				},
			},
		},
	})
	if len(issues) != 0 {
		t.Fatalf("unexpected proto issues: %#v", issues)
	}
	if raw.Agents["worker"].Policy == nil || raw.Agents["worker"].Policy.Resources == nil {
		t.Fatal("empty proto Sandbox.Resources message collapsed to nil; expected non-nil empty SandboxResourcesSpec")
	}
	if _, err := compose.Normalize(raw, compose.NormalizeOptions{}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "resources") {
		t.Fatalf("compose.Normalize(empty resources) = %v, want resources validation error", err)
	}
}
