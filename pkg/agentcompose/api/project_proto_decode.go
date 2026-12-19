package api

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/chaitin/agent-compose/pkg/capabilities"
	"github.com/chaitin/agent-compose/pkg/compose"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

// ProjectSpecFromProto decodes a wire ProjectSpec directly into a compose
// authoring spec, avoiding any intermediate YAML serialization round-trip.
func ProjectSpecFromProto(spec *agentcomposev2.ProjectSpec) (*compose.ProjectSpec, []*agentcomposev2.ProjectValidationIssue) {
	out := &compose.ProjectSpec{}
	if strings.TrimSpace(spec.GetName()) != "" {
		out.Name = spec.GetName()
	}
	if variables, issues := envVarsFromProto("variables", spec.GetVariables()); len(issues) > 0 {
		return nil, issues
	} else if len(variables) > 0 {
		out.Variables = variables
	}
	if workspaces, issues := namedWorkspacesFromProto(spec.GetWorkspaces()); len(issues) > 0 {
		return nil, issues
	} else if len(workspaces) > 0 {
		out.Workspaces = workspaces
	}
	if agents, issues := agentsFromProto(spec.GetAgents()); len(issues) > 0 {
		return nil, issues
	} else if len(agents) > 0 {
		out.Agents = agents
	}
	if volumes, issues := projectVolumesFromProto(spec.GetVolumes()); len(issues) > 0 {
		return nil, issues
	} else if len(volumes) > 0 {
		out.Volumes = volumes
	}
	if mcps, issues := mcpServersFromProto("mcp_servers", spec.GetMcpServers()); len(issues) > 0 {
		return nil, issues
	} else if len(mcps) > 0 {
		out.MCPServers = mcps
	}
	if octobusServers, issues := octoBusServersFromProto(spec.GetOctobusServers()); len(issues) > 0 {
		return nil, issues
	} else if len(octobusServers) > 0 {
		out.OctoBusServers = octobusServers
	}
	return out, nil
}

func projectVolumesFromProto(volumes []*agentcomposev2.ProjectVolumeSpec) (map[string]compose.VolumeSpec, []*agentcomposev2.ProjectValidationIssue) {
	values := make(map[string]compose.VolumeSpec, len(volumes))
	for i, volume := range volumes {
		key := strings.TrimSpace(volume.GetKey())
		if key == "" {
			return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("volumes[%d].key", i), "volume key is required")}
		}
		if _, ok := values[key]; ok {
			return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("volumes[%d].key", i), fmt.Sprintf("duplicate volume %q", key))}
		}
		var item compose.VolumeSpec
		if strings.TrimSpace(volume.GetName()) != "" {
			item.Name = volume.GetName()
		}
		if strings.TrimSpace(volume.GetDriver()) != "" {
			item.Driver = volume.GetDriver()
		}
		item.External = volume.GetExternal()
		if len(volume.GetLabels()) > 0 {
			item.Labels = maps.Clone(volume.GetLabels())
		}
		if len(volume.GetOptions()) > 0 {
			item.Options = maps.Clone(volume.GetOptions())
		}
		values[key] = item
	}
	return values, nil
}

func envVarsFromProto(path string, vars []*agentcomposev2.EnvVarSpec) (map[string]compose.EnvVarSpec, []*agentcomposev2.ProjectValidationIssue) {
	values := make(map[string]compose.EnvVarSpec, len(vars))
	for i, env := range vars {
		name := strings.TrimSpace(env.GetName())
		if _, ok := values[name]; ok {
			return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("%s[%d].name", path, i), fmt.Sprintf("duplicate environment variable %q", name))}
		}
		values[name] = compose.EnvVarSpec{
			Value:  env.GetValue(),
			Secret: env.GetSecret(),
		}
	}
	return values, nil
}

func agentsFromProto(agents []*agentcomposev2.AgentSpec) (map[string]compose.AgentSpec, []*agentcomposev2.ProjectValidationIssue) {
	values := make(map[string]compose.AgentSpec, len(agents))
	for i, agent := range agents {
		name := strings.TrimSpace(agent.GetName())
		if _, ok := values[name]; ok {
			return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("agents[%d].name", i), fmt.Sprintf("duplicate agent %q", name))}
		}
		decoded, issues := agentSpecFromProto(i, agent)
		if len(issues) > 0 {
			return nil, issues
		}
		values[name] = decoded
	}
	return values, nil
}

func agentSpecFromProto(index int, agent *agentcomposev2.AgentSpec) (compose.AgentSpec, []*agentcomposev2.ProjectValidationIssue) {
	var out compose.AgentSpec
	if strings.TrimSpace(agent.GetDisplayName()) != "" {
		out.DisplayName = agent.GetDisplayName()
	}
	if strings.TrimSpace(agent.GetDescription()) != "" {
		out.Description = agent.GetDescription()
	}
	if agent.Enabled != nil {
		enabled := agent.GetEnabled()
		out.Enabled = &enabled
	}
	if strings.TrimSpace(agent.GetProvider()) != "" {
		out.Provider = agent.GetProvider()
	}
	if strings.TrimSpace(agent.GetModel()) != "" {
		out.Model = agent.GetModel()
	}
	if agent.GetSystemPrompt() != "" {
		out.SystemPrompt = agent.GetSystemPrompt()
	}
	if strings.TrimSpace(agent.GetImage()) != "" {
		out.Image = agent.GetImage()
	}
	out.Build = buildSpecFromProto(agent.GetBuild())
	driver, issues := driverSpecFromProto(fmt.Sprintf("agents[%d].driver", index), agent.GetDriver())
	if len(issues) > 0 {
		return compose.AgentSpec{}, issues
	}
	out.Driver = driver
	if env, issues := envVarsFromProto(fmt.Sprintf("agents[%d].env", index), agent.GetEnv()); len(issues) > 0 {
		return compose.AgentSpec{}, issues
	} else if len(env) > 0 {
		out.Env = env
	}
	if capsetIDs := capabilities.NormalizeCapsetIDs(agent.GetCapsetIds()); len(capsetIDs) > 0 {
		out.CapsetIDs = capsetIDs
	}
	if skills, issues := skillsFromProto(fmt.Sprintf("agents[%d].skills", index), agent.GetSkills()); len(issues) > 0 {
		return compose.AgentSpec{}, issues
	} else if len(skills) > 0 {
		out.Skills = skills
	}
	if workspace, err := workspaceSpecFromProto(agent.GetWorkspace()); err != nil {
		return compose.AgentSpec{}, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("agents[%d].workspace.mode", index), err.Error())}
	} else if workspace != nil {
		out.Workspace = workspace
	}
	if policy := agent.GetSandbox(); policy != nil {
		out.Policy = policySpecFromProto(policy)
	}
	if scheduler, issues := schedulerSpecFromProto(fmt.Sprintf("agents[%d].scheduler", index), agent.GetScheduler()); len(issues) > 0 {
		return compose.AgentSpec{}, issues
	} else if scheduler != nil {
		out.Scheduler = scheduler
	}
	out.Jupyter = jupyterSpecFromProto(agent.GetJupyter())
	if volumes := volumeMountsFromProto(agent.GetVolumes()); len(volumes) > 0 {
		out.Volumes = volumes
	}
	if mcps, issues := agentMCPsFromProto(fmt.Sprintf("agents[%d].mcp_servers", index), agent.GetMcpServers()); len(issues) > 0 {
		return compose.AgentSpec{}, issues
	} else if len(mcps) > 0 {
		out.MCPServers = mcps
	}
	return out, nil
}

// policySpecFromProto decodes the agent policy declaration. The network and
// resources blocks are only populated when declared so an omitted block stays
// nil and preserves undeclared behavior.
func policySpecFromProto(policy *agentcomposev2.SandboxSpec) *compose.SandboxSpec {
	out := &compose.SandboxSpec{
		StoppedRuntimePolicy: policy.GetStoppedRuntimePolicy(),
		Resources:            sandboxResourcesSpecFromProto(policy.GetResources()),
	}
	network := policy.GetNetwork()
	if network == nil {
		return out
	}
	networkSpec := &compose.SandboxNetworkSpec{Default: network.GetDefault()}
	if entries := network.GetAllow(); len(entries) > 0 {
		allow := make([]compose.SandboxNetworkAllowSpec, 0, len(entries))
		for _, entry := range entries {
			item := compose.SandboxNetworkAllowSpec{
				Host:          entry.GetHost(),
				Port:          int(entry.GetPort()),
				AllowedIPs:    slices.Clone(entry.GetAllowedIps()),
				Binaries:      slices.Clone(entry.GetBinaries()),
				Methods:       slices.Clone(entry.GetMethods()),
				Paths:         slices.Clone(entry.GetPaths()),
				InjectHeaders: maps.Clone(entry.GetInjectHeaders()),
				Enforcement:   entry.GetEnforcement(),
			}
			allow = append(allow, item)
		}
		networkSpec.Allow = allow
	}
	if entries := network.GetDeny(); len(entries) > 0 {
		deny := make([]compose.SandboxNetworkDenySpec, 0, len(entries))
		for _, entry := range entries {
			deny = append(deny, compose.SandboxNetworkDenySpec{
				Host:     entry.GetHost(),
				Port:     int(entry.GetPort()),
				Binaries: slices.Clone(entry.GetBinaries()),
			})
		}
		networkSpec.Deny = deny
	}
	out.Network = networkSpec
	return out
}

func mcpServersFromProto(path string, mcps []*agentcomposev2.MCPServerSpec) (map[string]compose.MCPServerSpec, []*agentcomposev2.ProjectValidationIssue) {
	values := make(map[string]compose.MCPServerSpec, len(mcps))
	for i, mcp := range mcps {
		name := strings.TrimSpace(mcp.GetName())
		if name == "" {
			return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("%s[%d].name", path, i), "mcp name is required")}
		}
		if _, ok := values[name]; ok {
			return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("%s[%d].name", path, i), fmt.Sprintf("duplicate mcp %q", name))}
		}
		values[name] = mcpServerSpecFromProto(mcp)
	}
	return values, nil
}

func agentMCPsFromProto(path string, mcps []*agentcomposev2.MCPServerSpec) (compose.AgentMCPEntriesSpec, []*agentcomposev2.ProjectValidationIssue) {
	values := make(compose.AgentMCPEntriesSpec, 0, len(mcps))
	seen := make(map[string]struct{}, len(mcps))
	for i, mcp := range mcps {
		name := strings.TrimSpace(mcp.GetName())
		if name == "" {
			return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("%s[%d].name", path, i), "mcp name is required")}
		}
		if _, ok := seen[name]; ok {
			return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("%s[%d].name", path, i), fmt.Sprintf("duplicate mcp %q", name))}
		}
		seen[name] = struct{}{}
		base := mcpServerSpecFromProto(mcp)
		values = append(values, compose.AgentMCPEntrySpec{
			Name:      name,
			Type:      base.Type,
			Transport: base.Transport,
			Command:   base.Command,
			Args:      base.Args,
			Env:       base.Env,
			URL:       base.URL,
			Headers:   base.Headers,
		})
	}
	return values, nil
}

func mcpServerSpecFromProto(mcp *agentcomposev2.MCPServerSpec) compose.MCPServerSpec {
	if mcp == nil {
		return compose.MCPServerSpec{}
	}
	var out compose.MCPServerSpec
	if strings.TrimSpace(mcp.GetType()) != "" {
		out.Type = mcp.GetType()
	}
	if strings.TrimSpace(mcp.GetTransport()) != "" {
		out.Transport = mcp.GetTransport()
	}
	if strings.TrimSpace(mcp.GetCommand()) != "" {
		out.Command = mcp.GetCommand()
	}
	if len(mcp.GetArgs()) > 0 {
		out.Args = slices.Clone(mcp.GetArgs())
	}
	if env, issues := envVarsFromProto("env", mcp.GetEnv()); len(issues) == 0 && len(env) > 0 {
		out.Env = env
	}
	if strings.TrimSpace(mcp.GetUrl()) != "" {
		out.URL = mcp.GetUrl()
	}
	if headers, issues := envVarsFromProto("headers", mcp.GetHeaders()); len(issues) == 0 && len(headers) > 0 {
		out.Headers = headers
	}
	return out
}

func skillsFromProto(path string, skills []*agentcomposev2.SkillSpec) ([]compose.SkillSpec, []*agentcomposev2.ProjectValidationIssue) {
	items := make([]compose.SkillSpec, 0, len(skills))
	seen := make(map[string]struct{}, len(skills))
	for i, skill := range skills {
		name := strings.TrimSpace(skill.GetName())
		if name != "" {
			if _, ok := seen[name]; ok {
				return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("%s[%d].name", path, i), fmt.Sprintf("duplicate skill %q", name))}
			}
			seen[name] = struct{}{}
		}
		var item compose.SkillSpec
		var nonEmpty bool
		set := func(dst *string, val string) {
			if strings.TrimSpace(val) != "" {
				*dst = val
				nonEmpty = true
			}
		}
		if name != "" {
			item.Name = name
			nonEmpty = true
		}
		set(&item.Provider, skill.GetProvider())
		set(&item.URL, skill.GetUrl())
		set(&item.Path, skill.GetPath())
		set(&item.Ref, skill.GetRef())
		set(&item.Format, skill.GetFormat())
		set(&item.Username, skill.GetUsername())
		set(&item.Password, skill.GetPassword())
		set(&item.Token, skill.GetToken())
		if nonEmpty {
			items = append(items, item)
		}
	}
	return items, nil
}

func volumeMountsFromProto(volumes []*agentcomposev2.VolumeMountSpec) []compose.VolumeMountSpec {
	items := make([]compose.VolumeMountSpec, 0, len(volumes))
	for _, volume := range volumes {
		var item compose.VolumeMountSpec
		var nonEmpty bool
		if mountType := VolumeMountTypeText(volume.GetType()); mountType != "" {
			item.Type = mountType
			nonEmpty = true
		}
		if strings.TrimSpace(volume.GetSource()) != "" {
			item.Source = volume.GetSource()
			nonEmpty = true
		}
		if strings.TrimSpace(volume.GetTarget()) != "" {
			item.Target = volume.GetTarget()
			nonEmpty = true
		}
		if volume.GetReadOnly() {
			item.ReadOnly = true
			nonEmpty = true
		}
		if nonEmpty {
			items = append(items, item)
		}
	}
	return items
}

func buildSpecFromProto(build *agentcomposev2.BuildSpec) *compose.BuildSpec {
	if build == nil {
		return nil
	}
	var out compose.BuildSpec
	var nonEmpty bool
	if strings.TrimSpace(build.GetContext()) != "" {
		out.Context = build.GetContext()
		nonEmpty = true
	}
	if strings.TrimSpace(build.GetDockerfile()) != "" {
		out.Dockerfile = build.GetDockerfile()
		nonEmpty = true
	}
	if strings.TrimSpace(build.GetTarget()) != "" {
		out.Target = build.GetTarget()
		nonEmpty = true
	}
	if len(build.GetArgs()) > 0 {
		out.Args = maps.Clone(build.GetArgs())
		nonEmpty = true
	}
	if len(build.GetPlatforms()) > 0 {
		out.Platforms = slices.Clone(build.GetPlatforms())
		nonEmpty = true
	}
	if len(build.GetTags()) > 0 {
		out.Tags = slices.Clone(build.GetTags())
		nonEmpty = true
	}
	if build.GetNoCache() {
		out.NoCache = true
		nonEmpty = true
	}
	if build.GetPull() {
		out.Pull = true
		nonEmpty = true
	}
	if !nonEmpty {
		return nil
	}
	return &out
}

func jupyterSpecFromProto(jupyter *agentcomposev2.JupyterSpec) *compose.JupyterSpec {
	if jupyter == nil {
		return nil
	}
	if !jupyter.GetEnabled() && jupyter.GetGuestPort() == 0 {
		return nil
	}
	return &compose.JupyterSpec{
		Enabled:   jupyter.GetEnabled(),
		GuestPort: int(jupyter.GetGuestPort()),
	}
}

func driverSpecFromProto(path string, driver *agentcomposev2.DriverSpec) (*compose.DriverSpec, []*agentcomposev2.ProjectValidationIssue) {
	if driver == nil {
		return nil, nil
	}
	name := strings.ToLower(strings.TrimSpace(driver.GetName()))
	var configName string
	out := &compose.DriverSpec{}
	switch driver.GetConfig().(type) {
	case *agentcomposev2.DriverSpec_Boxlite:
		configName = compose.DriverBoxlite
		out.Boxlite = &compose.BoxliteDriverSpec{
			Kernel: driver.GetBoxlite().GetKernel(),
			Rootfs: driver.GetBoxlite().GetRootfs(),
		}
	case *agentcomposev2.DriverSpec_Docker:
		configName = compose.DriverDocker
		out.Docker = &compose.DockerDriverSpec{Host: driver.GetDocker().GetHost()}
	case *agentcomposev2.DriverSpec_Microsandbox:
		configName = compose.DriverMicrosandbox
		out.Microsandbox = &compose.MicrosandboxDriverSpec{Profile: driver.GetMicrosandbox().GetProfile()}
	case *agentcomposev2.DriverSpec_K8S:
		configName = compose.DriverK8s
		out.K8s = &compose.K8sDriverSpec{
			Context:   driver.GetK8S().GetContext(),
			Namespace: driver.GetK8S().GetNamespace(),
		}
	default:
		return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(path, "driver requires exactly one runtime config")}
	}
	if name == "" {
		return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(path+".name", "driver name is required")}
	}
	if name != configName {
		return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(path, fmt.Sprintf("driver name %q conflicts with %q runtime config", name, configName))}
	}
	return out, nil
}

func schedulerSpecFromProto(path string, scheduler *agentcomposev2.SchedulerSpec) (*compose.SchedulerSpec, []*agentcomposev2.ProjectValidationIssue) {
	if scheduler == nil {
		return nil, nil
	}
	enabled := scheduler.GetEnabled()
	out := &compose.SchedulerSpec{Enabled: &enabled}
	if strings.TrimSpace(scheduler.GetDisplayName()) != "" {
		out.DisplayName = scheduler.GetDisplayName()
	}
	if strings.TrimSpace(scheduler.GetDescription()) != "" {
		out.Description = scheduler.GetDescription()
	}
	if strings.TrimSpace(scheduler.GetModel()) != "" {
		out.Model = scheduler.GetModel()
	}
	if policy := schedulerSandboxPolicyText(scheduler.GetSandboxPolicy()); policy != "" {
		out.SandboxPolicy = &policy
	}
	if policy := schedulerConcurrencyPolicyText(scheduler.GetConcurrencyPolicy()); policy != "" {
		out.ConcurrencyPolicy = &policy
	}
	if strings.TrimSpace(scheduler.GetRunTimeout()) != "" {
		out.RunTimeout = scheduler.GetRunTimeout()
	}
	if rawTriggers := scheduler.GetTriggers(); len(rawTriggers) > 0 {
		triggers := make([]compose.TriggerSpec, 0, len(rawTriggers))
		for i, trigger := range rawTriggers {
			decoded, issue := triggerSpecFromProto(fmt.Sprintf("%s.triggers[%d]", path, i), trigger)
			if issue != nil {
				return nil, []*agentcomposev2.ProjectValidationIssue{issue}
			}
			triggers = append(triggers, decoded)
		}
		out.Triggers = triggers
	}
	if scheduler.GetScript() != "" {
		out.Script = compose.ScriptSource{Inline: scheduler.GetScript()}
	}
	return out, nil
}

func triggerSpecFromProto(path string, trigger *agentcomposev2.TriggerSpec) (compose.TriggerSpec, *agentcomposev2.ProjectValidationIssue) {
	var out compose.TriggerSpec
	if strings.TrimSpace(trigger.GetName()) != "" {
		out.Name = trigger.GetName()
	}
	if trigger.GetPrompt() != "" {
		out.Prompt = trigger.GetPrompt()
	}
	if strings.TrimSpace(trigger.GetTimezone()) != "" {
		out.Timezone = trigger.GetTimezone()
	}
	if policy := schedulerSandboxPolicyText(trigger.GetSandboxPolicy()); policy != "" {
		out.SandboxPolicy = &policy
	}
	kind := triggerKindText(trigger.GetKind())
	var cronSet, intervalSet, timeoutSet, eventSet bool
	if kind == "" || kind == "cron" {
		if kind == "cron" || strings.TrimSpace(trigger.GetCron()) != "" {
			out.Cron = trigger.GetCron()
			cronSet = true
		}
	}
	if kind == "" || kind == "interval" {
		if kind == "interval" || strings.TrimSpace(trigger.GetInterval()) != "" {
			out.Interval = trigger.GetInterval()
			intervalSet = true
		}
	}
	if kind == "" || kind == "timeout" {
		if kind == "timeout" || strings.TrimSpace(trigger.GetTimeout()) != "" {
			out.Timeout = trigger.GetTimeout()
			timeoutSet = true
		}
	}
	if kind == "" || kind == "event" {
		if kind == "event" || trigger.GetEvent() != nil {
			out.Event = &compose.EventTriggerSpec{Topic: trigger.GetEvent().GetTopic()}
			eventSet = true
		}
	}
	out.MarkKindPresence(cronSet, intervalSet, timeoutSet, eventSet)
	if trigger.IncludeEvent != nil {
		includeEvent := trigger.GetIncludeEvent()
		out.IncludeEvent = &includeEvent
	}
	if kind != "" && kind != "cron" && kind != "interval" && kind != "timeout" && kind != "event" {
		return compose.TriggerSpec{}, ProjectValidationIssue(path, fmt.Sprintf("unknown field %q", kind))
	}
	return out, nil
}

func workspaceSpecFromProto(workspace *agentcomposev2.WorkspaceSpec) (*compose.WorkspaceSpec, error) {
	if workspace == nil {
		return nil, nil
	}
	mode, err := workspaceModeFromProto(workspace.GetMode())
	if err != nil {
		return nil, err
	}
	var out compose.WorkspaceSpec
	var nonEmpty bool
	if mode != "" {
		out.Mode = mode
		nonEmpty = true
	}
	if workspace.GetReadOnly() {
		out.ReadOnly = true
		nonEmpty = true
	}
	set := func(dst *string, val string) {
		if strings.TrimSpace(val) != "" {
			*dst = val
			nonEmpty = true
		}
	}
	set(&out.Name, workspace.GetName())
	set(&out.Provider, workspace.GetProvider())
	set(&out.URL, workspace.GetUrl())
	set(&out.Ref, workspace.GetRef())
	set(&out.Path, workspace.GetPath())
	set(&out.Format, workspace.GetFormat())
	set(&out.Target, workspace.GetTarget())
	set(&out.Username, workspace.GetUsername())
	set(&out.Password, workspace.GetPassword())
	set(&out.Token, workspace.GetToken())
	if !nonEmpty {
		return nil, nil
	}
	return &out, nil
}

func namedWorkspacesFromProto(workspaces []*agentcomposev2.NamedWorkspaceSpec) (map[string]compose.WorkspaceSpec, []*agentcomposev2.ProjectValidationIssue) {
	values := make(map[string]compose.WorkspaceSpec, len(workspaces))
	for i, item := range workspaces {
		name := strings.TrimSpace(item.GetName())
		if name == "" {
			return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("workspaces[%d].name", i), "workspace name is required")}
		}
		if _, ok := values[name]; ok {
			return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("workspaces[%d].name", i), fmt.Sprintf("duplicate workspace %q", name))}
		}
		workspace, err := workspaceSpecFromProto(item.GetWorkspace())
		if err != nil {
			return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("workspaces[%d].mode", i), err.Error())}
		}
		var spec compose.WorkspaceSpec
		if workspace != nil {
			spec = *workspace
			spec.Name = ""
		}
		values[name] = spec
	}
	return values, nil
}
