package projects

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/capabilities"
	"github.com/chaitin/agent-compose/pkg/compose"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestNewAgentDefinitionFromSpecKeepsOmittedDriverAndDropsK8sOverrides(t *testing.T) {
	project := domain.ProjectRecord{ID: "project-1", Name: "project"}

	omitted := compose.NormalizedAgentSpec{Name: "worker", Enabled: true, Provider: "codex"}
	record, err := NewAgentRecordFromSpec(project.ID, 1, omitted)
	if err != nil {
		t.Fatalf("NewAgentRecordFromSpec returned error: %v", err)
	}
	if record.Driver != "" {
		t.Fatalf("omitted driver record = %q, want empty inheritance", record.Driver)
	}
	definition, err := NewAgentDefinitionFromSpec(project, 1, omitted, AgentDefinitionProjectRefs{})
	if err != nil {
		t.Fatalf("NewAgentDefinitionFromSpec returned error: %v", err)
	}
	if definition.Driver != "" {
		t.Fatalf("omitted driver definition = %q, want empty inheritance", definition.Driver)
	}
	if definition.ConfigJSON != "{}" {
		t.Fatalf("config json = %s, want empty object", definition.ConfigJSON)
	}

	// Per-agent k8s context/namespace overrides are no longer persisted in the
	// definition config; the deployment owns the kubeconfig and namespace.
	withK8s := compose.NormalizedAgentSpec{
		Name:     "worker",
		Enabled:  true,
		Provider: "codex",
		Driver: &compose.NormalizedDriverSpec{
			Name: "docker",
			K8s:  &compose.K8sDriverSpec{Context: "cluster-a", Namespace: "namespace-a"},
		},
	}
	definition, err = NewAgentDefinitionFromSpec(project, 1, withK8s, AgentDefinitionProjectRefs{})
	if err != nil {
		t.Fatalf("NewAgentDefinitionFromSpec with k8s override returned error: %v", err)
	}
	if definition.Driver != "docker" {
		t.Fatalf("explicit driver definition = %q, want docker", definition.Driver)
	}
	if strings.Contains(definition.ConfigJSON, "driver_k8s") {
		t.Fatalf("config json = %s, must not carry driver_k8s", definition.ConfigJSON)
	}
	if definition.ConfigJSON != "{}" {
		t.Fatalf("config json = %s, want empty object", definition.ConfigJSON)
	}
}

func TestNewAgentDefinitionFromSpecPreservesJupyterConfig(t *testing.T) {
	project := domain.ProjectRecord{ID: "project-1", Name: "project"}
	agent := compose.NormalizedAgentSpec{
		Name:     "reviewer",
		Enabled:  true,
		Provider: "codex",
		Jupyter:  &compose.JupyterSpec{Enabled: true, GuestPort: 8888},
	}

	definition, err := NewAgentDefinitionFromSpec(project, 1, agent, AgentDefinitionProjectRefs{MCPServers: nil, OctoBusServers: nil})
	if err != nil {
		t.Fatalf("NewAgentDefinitionFromSpec returned error: %v", err)
	}
	var config struct {
		Jupyter *compose.JupyterSpec `json:"jupyter"`
	}
	if err := json.Unmarshal([]byte(definition.ConfigJSON), &config); err != nil {
		t.Fatalf("unmarshal config json: %v", err)
	}
	if config.Jupyter == nil || !config.Jupyter.Enabled || config.Jupyter.GuestPort != 8888 {
		t.Fatalf("config json = %s, want jupyter enabled guest port 8888", definition.ConfigJSON)
	}
}

func TestNewAgentDefinitionFromSpecPreservesStoppedRuntimePolicy(t *testing.T) {
	project := domain.ProjectRecord{ID: "project-1", Name: "project"}
	agent := compose.NormalizedAgentSpec{
		Name: "reviewer", Enabled: true, Provider: "codex",
		Sandbox: &compose.NormalizedSandboxSpec{StoppedRuntimePolicy: domain.StoppedRuntimePolicyRemove},
	}
	definition, err := NewAgentDefinitionFromSpec(project, 1, agent, AgentDefinitionProjectRefs{MCPServers: nil, OctoBusServers: nil})
	if err != nil {
		t.Fatalf("NewAgentDefinitionFromSpec returned error: %v", err)
	}
	var config struct {
		Policy *compose.NormalizedSandboxSpec `json:"policy"`
	}
	if err := json.Unmarshal([]byte(definition.ConfigJSON), &config); err != nil {
		t.Fatalf("unmarshal config json: %v", err)
	}
	if config.Policy == nil || config.Policy.StoppedRuntimePolicy != domain.StoppedRuntimePolicyRemove {
		t.Fatalf("config json = %s, want stopped runtime remove", definition.ConfigJSON)
	}
}

func TestNewAgentDefinitionFromSpecKeepsEmptyConfigWithoutJupyter(t *testing.T) {
	project := domain.ProjectRecord{ID: "project-1", Name: "project"}
	agent := compose.NormalizedAgentSpec{Name: "reviewer", Enabled: true, Provider: "codex"}

	definition, err := NewAgentDefinitionFromSpec(project, 1, agent, AgentDefinitionProjectRefs{MCPServers: nil, OctoBusServers: nil})
	if err != nil {
		t.Fatalf("NewAgentDefinitionFromSpec returned error: %v", err)
	}
	if definition.ConfigJSON != "{}" {
		t.Fatalf("config json = %s, want empty object", definition.ConfigJSON)
	}
}

func TestNewAgentDefinitionFromSpecKeepsStableNameWithPresentationMetadata(t *testing.T) {
	project := domain.ProjectRecord{ID: "project-1", Name: "project"}
	agent := compose.NormalizedAgentSpec{
		Name:        "legacy-agent-bfe5286dc77f",
		Enabled:     true,
		DisplayName: "通用助手",
		Description: "处理日常通用任务",
		Provider:    "codex",
	}

	definition, err := NewAgentDefinitionFromSpec(project, 1, agent, AgentDefinitionProjectRefs{MCPServers: nil, OctoBusServers: nil})
	if err != nil {
		t.Fatalf("NewAgentDefinitionFromSpec returned error: %v", err)
	}
	if definition.Name != agent.Name || definition.Description != "处理日常通用任务" || definition.AgentName != agent.Name {
		t.Fatalf("managed agent definition = %#v", definition)
	}
}

func TestProjectRecordsCarryVolumeMountSpecs(t *testing.T) {
	project := domain.ProjectRecord{ID: "project-1", Name: "project"}
	agent := compose.NormalizedAgentSpec{
		Name:     "reviewer",
		Enabled:  true,
		Provider: "codex",
		Image:    "guest:latest",
		Volumes: []compose.NormalizedVolumeMountSpec{
			{Type: "volume", Source: "cache", Target: "/cache"},
			{Type: "bind", Source: "./fixtures", Target: "/fixtures", ReadOnly: true},
		},
		Scheduler: &compose.NormalizedSchedulerSpec{Enabled: true, DisplayName: "缓存巡检", Description: "检查缓存状态", Script: "scheduler.agent('hi')"},
	}
	definition, err := NewAgentDefinitionFromSpec(project, 1, agent, AgentDefinitionProjectRefs{MCPServers: nil, OctoBusServers: nil})
	if err != nil {
		t.Fatalf("NewAgentDefinitionFromSpec returned error: %v", err)
	}
	if len(definition.Volumes) != 2 || !definition.Volumes[1].ReadOnly {
		t.Fatalf("agent definition volumes = %#v", definition.Volumes)
	}
	schedulerRecord, ok, err := NewSchedulerRecordFromSpec(project.ID, 1, agent)
	if err != nil || !ok {
		t.Fatalf("NewSchedulerRecordFromSpec = %#v/%v/%v", schedulerRecord, ok, err)
	}
	schedulerDefinition, err := NewSchedulerDefinition(project, schedulerRecord, agent, nil)
	if err != nil {
		t.Fatalf("NewSchedulerDefinition returned error: %v", err)
	}
	if len(schedulerDefinition.Volumes) != 2 || schedulerDefinition.Volumes[0].Source != "cache" {
		t.Fatalf("scheduler volumes = %#v", schedulerDefinition.Volumes)
	}
	if schedulerDefinition.Summary.Name != "缓存巡检" || schedulerDefinition.Summary.Description != "检查缓存状态" {
		t.Fatalf("scheduler presentation = %#v", schedulerDefinition.Summary)
	}
}

func TestSchedulerConcurrencyPolicyFlowsIntoManagedScheduler(t *testing.T) {
	for _, test := range []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "default skip",
			raw:  "name: default-policy\nagents:\n  reviewer:\n    scheduler:\n      triggers:\n        - interval: 1m\n          prompt: review changes\n",
			want: domain.SchedulerConcurrencyPolicySkip,
		},
		{
			name: "parallel",
			raw:  "name: parallel-policy\nagents:\n  reviewer:\n    scheduler:\n      concurrency_policy: parallel\n      triggers:\n        - interval: 1m\n          prompt: review changes\n",
			want: domain.SchedulerConcurrencyPolicyParallel,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec, err := compose.Parse([]byte(test.raw))
			if err != nil {
				t.Fatalf("Parse returned error: %v", err)
			}
			normalized, err := compose.Normalize(spec, compose.NormalizeOptions{})
			if err != nil {
				t.Fatalf("Normalize returned error: %v", err)
			}
			builds, err := NewSchedulerBuildsFromSpec(domain.ProjectRecord{ID: "project-1", Name: normalized.Name}, 1, normalized)
			if err != nil {
				t.Fatalf("NewSchedulerBuildsFromSpec returned error: %v", err)
			}
			if len(builds) != 1 {
				t.Fatalf("scheduler builds = %d, want 1", len(builds))
			}
			if got := builds[0].Definition.Summary.ConcurrencyPolicy; got != test.want {
				t.Fatalf("scheduler concurrency policy = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSchedulerRunTimeoutFlowsIntoManagedScheduler(t *testing.T) {
	spec, err := compose.Parse([]byte(`name: timeout-policy
agents:
  reviewer:
    scheduler:
      run_timeout: 2h
      triggers:
        - interval: 1m
          prompt: review changes
`))
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	normalized, err := compose.Normalize(spec, compose.NormalizeOptions{})
	if err != nil {
		t.Fatalf("Normalize returned error: %v", err)
	}
	builds, err := NewSchedulerBuildsFromSpec(domain.ProjectRecord{ID: "project-1", Name: normalized.Name}, 1, normalized)
	if err != nil {
		t.Fatalf("NewSchedulerBuildsFromSpec returned error: %v", err)
	}
	if len(builds) != 1 || builds[0].Definition.RunTimeout != 2*time.Hour {
		t.Fatalf("scheduler run timeout = %s, want 2h", builds[0].Definition.RunTimeout)
	}
}

func TestDisabledAgentDisablesManagedAgentAndSchedulerRecords(t *testing.T) {
	project := domain.ProjectRecord{ID: "project-1", Name: "project"}
	agent := compose.NormalizedAgentSpec{
		Name:      "reviewer",
		Provider:  "codex",
		Enabled:   false,
		Scheduler: &compose.NormalizedSchedulerSpec{Enabled: true, Script: "scheduler.agent('hi')"},
	}
	definition, err := NewAgentDefinitionFromSpec(project, 1, agent, AgentDefinitionProjectRefs{MCPServers: nil, OctoBusServers: nil})
	if err != nil {
		t.Fatalf("NewAgentDefinitionFromSpec returned error: %v", err)
	}
	if definition.Enabled {
		t.Fatalf("definition enabled = true, want false")
	}
	record, err := NewAgentRecordFromSpec(project.ID, 1, agent)
	if err != nil {
		t.Fatalf("NewAgentRecordFromSpec returned error: %v", err)
	}
	if record.SchedulerEnabled {
		t.Fatalf("agent scheduler enabled = true, want false")
	}
	schedulerRecord, ok, err := NewSchedulerRecordFromSpec(project.ID, 1, agent)
	if err != nil || !ok {
		t.Fatalf("NewSchedulerRecordFromSpec = %#v/%v/%v", schedulerRecord, ok, err)
	}
	if schedulerRecord.Enabled {
		t.Fatalf("scheduler enabled = true, want false")
	}
	schedulerDefinition, err := NewSchedulerDefinition(project, schedulerRecord, agent, nil)
	if err != nil {
		t.Fatalf("NewSchedulerDefinition returned error: %v", err)
	}
	if schedulerDefinition.Summary.Enabled {
		t.Fatalf("scheduler enabled = true, want false")
	}
}

func TestNewAgentDefinitionFromSpecPreservesMCPConfig(t *testing.T) {
	project := domain.ProjectRecord{ID: "project-1", Name: "project"}
	agent := compose.NormalizedAgentSpec{
		Name:     "reviewer",
		Enabled:  true,
		Provider: "codex",
		MCPServers: map[string]compose.NormalizedMCPServerSpec{
			"filesystem": {
				Type:    "local",
				Command: "npx",
				Args:    []string{"-y", "@modelcontextprotocol/server-filesystem", "/workspace"},
			},
			"docs": {
				Type:      "remote",
				Transport: "http",
				URL:       "https://docs.example.com/mcp",
				Headers: map[string]compose.EnvVarSpec{
					"Authorization": {Value: "Bearer secret", Secret: true},
				},
			},
		},
	}
	projectMCPServers := map[string]compose.NormalizedMCPServerSpec{}

	definition, err := NewAgentDefinitionFromSpec(project, 1, agent, AgentDefinitionProjectRefs{MCPServers: projectMCPServers, OctoBusServers: nil})
	if err != nil {
		t.Fatalf("NewAgentDefinitionFromSpec returned error: %v", err)
	}
	var config struct {
		MCPServers map[string]compose.NormalizedMCPServerSpec `json:"mcp_servers"`
	}
	if err := json.Unmarshal([]byte(definition.ConfigJSON), &config); err != nil {
		t.Fatalf("unmarshal config json: %v", err)
	}
	if len(config.MCPServers) != 2 || config.MCPServers["filesystem"].Command != "npx" || config.MCPServers["docs"].Transport != "http" {
		t.Fatalf("config json = %s, want mcp_servers preserved", definition.ConfigJSON)
	}
}

func TestNewAgentDefinitionFromSpecSelectsReferencedOctoBusServers(t *testing.T) {
	project := domain.ProjectRecord{ID: "project-1", Name: "project"}
	agent := compose.NormalizedAgentSpec{
		Name:      "reviewer",
		Enabled:   true,
		Provider:  "codex",
		CapsetIDs: []string{"legacy", "internal/dev", "internal/review"},
	}
	servers := map[string]compose.NormalizedOctoBusServerSpec{
		"internal": {URL: "https://internal.example", Token: "internal-token"},
		"unused":   {URL: "https://unused.example", Token: "unused-token"},
	}

	definition, err := NewAgentDefinitionFromSpec(project, 1, agent, AgentDefinitionProjectRefs{MCPServers: nil, OctoBusServers: servers})
	if err != nil {
		t.Fatalf("NewAgentDefinitionFromSpec returned error: %v", err)
	}
	config, err := capabilities.AgentOctoBusServers(definition)
	if err != nil {
		t.Fatalf("AgentOctoBusServers returned error: %v", err)
	}
	if len(config) != 1 || config["internal"].Token != "internal-token" {
		t.Fatalf("selected octobus servers = %#v", config)
	}
	if _, ok := config["unused"]; ok {
		t.Fatalf("unused server persisted in config: %s", definition.ConfigJSON)
	}
}

func TestNewAgentDefinitionFromSpecCarriesSkills(t *testing.T) {
	project := domain.ProjectRecord{ID: "project-1", Name: "project", SourcePath: "/repo/agent-compose.yml"}
	agent := compose.NormalizedAgentSpec{
		Name:     "reviewer",
		Enabled:  true,
		Provider: "codex",
		Skills: []compose.NormalizedSkillSpec{
			{Name: "pdf", Provider: "git", URL: "https://github.com/anthropics/skills.git", Path: "skills/pdf", Ref: "main", Token: "${GIT_TOKEN}"},
			{Name: "local-review", Provider: "file", Path: "/tmp/skills/local-review"},
		},
	}

	definition, err := NewAgentDefinitionFromSpec(project, 1, agent, AgentDefinitionProjectRefs{MCPServers: nil, OctoBusServers: nil})
	if err != nil {
		t.Fatalf("NewAgentDefinitionFromSpec returned error: %v", err)
	}
	if len(definition.Skills) != 2 {
		t.Fatalf("skills = %#v, want 2", definition.Skills)
	}
	if definition.Skills[0].Name != "pdf" || definition.Skills[0].Token != "${GIT_TOKEN}" {
		t.Fatalf("first skill = %#v", definition.Skills[0])
	}
	if definition.Skills[1].SourceRoot != "/repo" {
		t.Fatalf("second skill source root = %q, want /repo", definition.Skills[1].SourceRoot)
	}
}

func TestAgentDefinitionUnchangedComparesSkills(t *testing.T) {
	existing := domain.AgentDefinition{
		ID: "agent-1", Name: "Agent", Enabled: true, Provider: "codex", ConfigJSON: "{}",
		Skills: []domain.AgentSkill{{Name: "pdf", Provider: "git", URL: "https://github.com/anthropics/skills.git", Path: "skills/pdf"}},
	}
	current := existing
	if !AgentDefinitionUnchanged(existing, current) {
		t.Fatalf("matching skills should be unchanged")
	}
	current.Skills = []domain.AgentSkill{{Name: "docx", Provider: "git", URL: "https://github.com/anthropics/skills.git", Path: "skills/docx"}}
	if AgentDefinitionUnchanged(existing, current) {
		t.Fatalf("different skills should mark managed agent changed")
	}
}
