package compose

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sources"

	"gopkg.in/yaml.v3"
)

const redactedEnvValue = "********"
const redactedOctoBusToken = "********"
const redactedSourceCredential = "********"

type orderedEnvVarSpec struct {
	Name   string `yaml:"name" json:"name"`
	Value  string `yaml:"value" json:"value"`
	Secret bool   `yaml:"secret,omitempty" json:"secret,omitempty"`
}

type orderedProjectSpec struct {
	Name           string                     `yaml:"name" json:"name"`
	Variables      []orderedEnvVarSpec        `yaml:"variables,omitempty" json:"variables,omitempty"`
	Workspaces     []orderedNamedWorkspace    `yaml:"workspaces,omitempty" json:"workspaces,omitempty"`
	MCPServers     []orderedMCPServerSpec     `yaml:"mcp_servers,omitempty" json:"mcp_servers,omitempty"`
	OctoBusServers []orderedOctoBusServerSpec `yaml:"octobus_servers,omitempty" json:"octobus_servers,omitempty"`
	Volumes        []orderedVolumeSpec        `yaml:"volumes,omitempty" json:"volumes,omitempty"`
	Agents         []orderedAgentSpec         `yaml:"agents,omitempty" json:"agents,omitempty"`
}

type orderedNamedWorkspace struct {
	Mode     string `yaml:"mode,omitempty" json:"mode,omitempty"`
	ReadOnly bool   `yaml:"read_only,omitempty" json:"read_only,omitempty"`
	Key      string `yaml:"key" json:"key"`
	Name     string `yaml:"name,omitempty" json:"name,omitempty"`
	Provider string `yaml:"provider,omitempty" json:"provider,omitempty"`
	URL      string `yaml:"url,omitempty" json:"url,omitempty"`
	Ref      string `yaml:"ref,omitempty" json:"ref,omitempty"`
	Path     string `yaml:"path,omitempty" json:"path,omitempty"`
	Format   string `yaml:"format,omitempty" json:"format,omitempty"`
	Username string `yaml:"username,omitempty" json:"username,omitempty"`
	Password string `yaml:"password,omitempty" json:"password,omitempty"`
	Token    string `yaml:"token,omitempty" json:"token,omitempty"`
	Target   string `yaml:"target,omitempty" json:"target,omitempty"`
}

type orderedAgentSpec struct {
	Name         string                      `yaml:"name" json:"name"`
	Enabled      bool                        `yaml:"enabled" json:"enabled"`
	DisplayName  string                      `yaml:"display_name,omitempty" json:"display_name,omitempty"`
	Description  string                      `yaml:"description,omitempty" json:"description,omitempty"`
	Provider     string                      `yaml:"provider,omitempty" json:"provider,omitempty"`
	Model        string                      `yaml:"model,omitempty" json:"model,omitempty"`
	SystemPrompt string                      `yaml:"system_prompt,omitempty" json:"system_prompt,omitempty"`
	Image        string                      `yaml:"image,omitempty" json:"image,omitempty"`
	Build        *NormalizedBuildSpec        `yaml:"build,omitempty" json:"build,omitempty"`
	Driver       *NormalizedDriverSpec       `yaml:"driver" json:"driver"`
	Env          []orderedEnvVarSpec         `yaml:"env,omitempty" json:"env,omitempty"`
	MCPServers   []orderedMCPServerSpec      `yaml:"mcp_servers,omitempty" json:"mcp_servers,omitempty"`
	CapsetIDs    []string                    `yaml:"capset_ids,omitempty" json:"capset_ids,omitempty"`
	Skills       []NormalizedSkillSpec       `yaml:"skills,omitempty" json:"skills,omitempty"`
	Volumes      []NormalizedVolumeMountSpec `yaml:"volumes,omitempty" json:"volumes,omitempty"`
	Workspace    *WorkspaceSpec              `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	Policy       *NormalizedSandboxSpec      `yaml:"policy,omitempty" json:"policy,omitempty"`
	Sandbox      *NormalizedSandboxSpec      `yaml:"sandbox,omitempty" json:"sandbox,omitempty"`
	Scheduler    *NormalizedSchedulerSpec    `yaml:"scheduler,omitempty" json:"scheduler,omitempty"`
	Jupyter      *JupyterSpec                `yaml:"jupyter,omitempty" json:"jupyter,omitempty"`
	Entrypoint   *EntrypointSpec             `yaml:"entrypoint,omitempty" json:"entrypoint,omitempty"`
}

type orderedMCPServerSpec struct {
	Name      string              `yaml:"name" json:"name"`
	Type      string              `yaml:"type" json:"type"`
	Transport string              `yaml:"transport,omitempty" json:"transport,omitempty"`
	Command   string              `yaml:"command,omitempty" json:"command,omitempty"`
	Args      []string            `yaml:"args,omitempty" json:"args,omitempty"`
	Env       []orderedEnvVarSpec `yaml:"env,omitempty" json:"env,omitempty"`
	URL       string              `yaml:"url,omitempty" json:"url,omitempty"`
	Headers   []orderedEnvVarSpec `yaml:"headers,omitempty" json:"headers,omitempty"`
}

type orderedOctoBusServerSpec struct {
	Name  string `yaml:"name" json:"name"`
	URL   string `yaml:"url" json:"url"`
	Token string `yaml:"token,omitempty" json:"token,omitempty"`
}

type orderedVolumeSpec struct {
	Key      string            `yaml:"key" json:"key"`
	Name     string            `yaml:"name,omitempty" json:"name,omitempty"`
	Driver   string            `yaml:"driver,omitempty" json:"driver,omitempty"`
	External bool              `yaml:"external,omitempty" json:"external,omitempty"`
	Labels   map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
	Options  map[string]string `yaml:"options,omitempty" json:"options,omitempty"`
}

func (s *NormalizedProjectSpec) Redacted() *NormalizedProjectSpec {
	if s == nil {
		return nil
	}
	return s.clone(true)
}

func (s *NormalizedProjectSpec) Hash() (string, error) {
	data, err := s.MarshalCanonicalJSON(false)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func (s *NormalizedProjectSpec) MarshalCanonicalJSON(redactSecrets bool) ([]byte, error) {
	if err := s.ValidateResolvedScriptURLs(); err != nil {
		return nil, err
	}
	return json.Marshal(s.ordered(redactSecrets))
}

func (s *NormalizedProjectSpec) MarshalCanonicalYAML(redactSecrets bool) ([]byte, error) {
	if err := s.ValidateResolvedScriptURLs(); err != nil {
		return nil, err
	}
	return yaml.Marshal(s.ordered(redactSecrets))
}

// ValidateResolvedScriptURLs fails when a CLI-only URL source has not been
// materialized into an inline snapshot yet.
func (s *NormalizedProjectSpec) ValidateResolvedScriptURLs() error {
	if s == nil {
		return nil
	}
	for _, agent := range s.Agents {
		if agent.Scheduler.hasUnresolvedScriptSource() {
			return &ValidationError{
				Path:    joinPath("agents", agent.Name) + ".scheduler.script",
				Message: "script source is unresolved",
			}
		}
	}
	return nil
}

func (s *NormalizedProjectSpec) ordered(redactSecrets bool) orderedProjectSpec {
	if s == nil {
		return orderedProjectSpec{}
	}
	mcps := orderedMCPServers(s.MCPServers, redactSecrets)
	octobusServers := orderedOctoBusServers(s.OctoBusServers, redactSecrets)
	agents := make([]orderedAgentSpec, 0, len(s.Agents))
	for _, agent := range s.Agents {
		agents = append(agents, orderedAgentSpec{
			Name:         agent.Name,
			Enabled:      agent.Enabled,
			DisplayName:  agent.DisplayName,
			Description:  agent.Description,
			Provider:     agent.Provider,
			Model:        agent.Model,
			SystemPrompt: agent.SystemPrompt,
			Image:        agent.Image,
			Build:        cloneNormalizedBuildSpec(agent.Build),
			Driver:       cloneNormalizedDriverSpec(agent.Driver),
			Env:          orderedEnvVars(agent.Env, redactSecrets),
			MCPServers:   orderedMCPServers(agent.MCPServers, redactSecrets),
			CapsetIDs:    slices.Clone(agent.CapsetIDs),
			Skills:       outputSkillSpecs(agent.Skills, redactSecrets),
			Volumes:      cloneNormalizedVolumeMountSpecs(agent.Volumes),
			Workspace:    outputWorkspace(agent.Workspace, redactSecrets),
			Policy:       cloneNormalizedSandboxSpec(agent.Policy),
			Sandbox:      cloneNormalizedSandboxSpec(agent.Sandbox),
			Scheduler:    cloneNormalizedSchedulerSpec(agent.Scheduler),
			Jupyter:      cloneJupyterSpec(agent.Jupyter),
			Entrypoint:   cloneEntrypointSpec(agent.Entrypoint),
		})
	}
	slices.SortFunc(agents, func(a, b orderedAgentSpec) int {
		return strings.Compare(a.Name, b.Name)
	})
	return orderedProjectSpec{
		Name:           s.Name,
		Variables:      orderedEnvVars(s.Variables, redactSecrets),
		Workspaces:     orderedWorkspaces(s.Workspaces, redactSecrets),
		MCPServers:     mcps,
		OctoBusServers: octobusServers,
		Volumes:        orderedVolumes(s.Volumes),
		Agents:         agents,
	}
}

func (s *NormalizedProjectSpec) clone(redactSecrets bool) *NormalizedProjectSpec {
	ordered := s.ordered(redactSecrets)
	cloned := &NormalizedProjectSpec{
		Name:           ordered.Name,
		Variables:      envVarMapFromOrdered(ordered.Variables),
		Workspaces:     workspaceMapFromOrdered(ordered.Workspaces),
		MCPServers:     mcpMapFromOrdered(ordered.MCPServers),
		OctoBusServers: octoBusMapFromOrdered(ordered.OctoBusServers),
		Volumes:        volumeMapFromOrdered(ordered.Volumes),
	}
	for _, agent := range ordered.Agents {
		cloned.Agents = append(cloned.Agents, NormalizedAgentSpec{
			Name:         agent.Name,
			Enabled:      agent.Enabled,
			DisplayName:  agent.DisplayName,
			Description:  agent.Description,
			Provider:     agent.Provider,
			Model:        agent.Model,
			SystemPrompt: agent.SystemPrompt,
			Image:        agent.Image,
			Build:        agent.Build,
			Driver:       agent.Driver,
			Env:          envVarMapFromOrdered(agent.Env),
			MCPServers:   mcpMapFromOrdered(agent.MCPServers),
			CapsetIDs:    slices.Clone(agent.CapsetIDs),
			Skills:       cloneNormalizedSkillSpecs(agent.Skills),
			Volumes:      cloneNormalizedVolumeMountSpecs(agent.Volumes),
			Workspace:    agent.Workspace,
			Policy:       cloneNormalizedSandboxSpec(agent.Policy),
			Sandbox:      cloneNormalizedSandboxSpec(agent.Sandbox),
			Scheduler:    agent.Scheduler,
			Jupyter:      agent.Jupyter,
			Entrypoint:   cloneEntrypointSpec(agent.Entrypoint),
		})
	}
	return cloned
}

func orderedWorkspaces(values map[string]WorkspaceSpec, redactSecrets bool) []orderedNamedWorkspace {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	out := make([]orderedNamedWorkspace, 0, len(keys))
	for _, key := range keys {
		value := values[key]
		credentials := outputWorkspace(&value, redactSecrets)
		out = append(out, orderedNamedWorkspace{
			Mode:     credentials.Mode,
			ReadOnly: value.ReadOnly,
			Key:      key,
			Name:     value.Name,
			Provider: value.Provider,
			URL:      value.URL,
			Ref:      value.Ref,
			Path:     value.Path,
			Format:   value.Format,
			Username: credentials.Username,
			Password: credentials.Password,
			Token:    credentials.Token,
			Target:   value.Target,
		})
	}
	return out
}

func outputWorkspace(value *WorkspaceSpec, redactSecrets bool) *WorkspaceSpec {
	result := cloneWorkspaceSpec(value)
	if result != nil && result.Mode == domain.WorkspaceModeCopy {
		result.Mode = ""
	}
	if result == nil || !redactSecrets {
		return result
	}
	if result.Username != "" {
		result.Username = redactedSourceCredential
	}
	if result.Password != "" {
		result.Password = redactedSourceCredential
	}
	if result.Token != "" {
		result.Token = redactedSourceCredential
	}
	return result
}

func outputSkillSpecs(values []NormalizedSkillSpec, redactSecrets bool) []NormalizedSkillSpec {
	result := cloneNormalizedSkillSpecs(values)
	if !redactSecrets {
		return result
	}
	for index := range result {
		if result[index].Username != "" {
			result[index].Username = redactedSourceCredential
		}
		if result[index].Password != "" {
			result[index].Password = redactedSourceCredential
		}
		if result[index].Token != "" {
			result[index].Token = redactedSourceCredential
		}
	}
	return result
}

func workspaceMapFromOrdered(values []orderedNamedWorkspace) map[string]WorkspaceSpec {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]WorkspaceSpec, len(values))
	for _, value := range values {
		out[value.Key] = WorkspaceSpec{
			Mode:     value.Mode,
			ReadOnly: value.ReadOnly,
			Name:     value.Name,
			Provider: value.Provider,
			URL:      value.URL,
			Ref:      value.Ref,
			Path:     value.Path,
			Format:   value.Format,
			Username: value.Username,
			Password: value.Password,
			Token:    value.Token,
			Target:   value.Target,
		}
	}
	return out
}

func orderedVolumes(values map[string]NormalizedVolumeSpec) []orderedVolumeSpec {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	out := make([]orderedVolumeSpec, 0, len(keys))
	for _, key := range keys {
		value := values[key]
		out = append(out, orderedVolumeSpec{
			Key:      key,
			Name:     value.Name,
			Driver:   value.Driver,
			External: value.External,
			Labels:   cloneStringMap(value.Labels),
			Options:  cloneStringMap(value.Options),
		})
	}
	return out
}

func volumeMapFromOrdered(values []orderedVolumeSpec) map[string]NormalizedVolumeSpec {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]NormalizedVolumeSpec, len(values))
	for _, value := range values {
		out[value.Key] = NormalizedVolumeSpec{
			Name:     value.Name,
			Driver:   value.Driver,
			External: value.External,
			Labels:   cloneStringMap(value.Labels),
			Options:  cloneStringMap(value.Options),
		}
	}
	return out
}

func cloneNormalizedSkillSpecs(values []NormalizedSkillSpec) []NormalizedSkillSpec {
	if len(values) == 0 {
		return nil
	}
	return slices.Clone(values)
}

func cloneNormalizedVolumeMountSpecs(values []NormalizedVolumeMountSpec) []NormalizedVolumeMountSpec {
	if len(values) == 0 {
		return nil
	}
	return slices.Clone(values)
}

func cloneNormalizedBuildSpec(value *NormalizedBuildSpec) *NormalizedBuildSpec {
	if value == nil {
		return nil
	}
	cloned := &NormalizedBuildSpec{
		Context:    value.Context,
		Dockerfile: value.Dockerfile,
		Target:     value.Target,
		Args:       cloneStringMap(value.Args),
		Platforms:  slices.Clone(value.Platforms),
		Tags:       slices.Clone(value.Tags),
		NoCache:    value.NoCache,
		Pull:       value.Pull,
	}
	return cloned
}

func cloneStringMap(value map[string]string) map[string]string {
	if len(value) == 0 {
		return nil
	}
	return maps.Clone(value)
}

func orderedEnvVars(values map[string]EnvVarSpec, redactSecrets bool) []orderedEnvVarSpec {
	if len(values) == 0 {
		return nil
	}
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	slices.Sort(names)
	ordered := make([]orderedEnvVarSpec, 0, len(names))
	for _, name := range names {
		value := values[name]
		displayValue := value.Value
		if redactSecrets && value.Secret {
			displayValue = redactedEnvValue
		}
		ordered = append(ordered, orderedEnvVarSpec{
			Name:   name,
			Value:  displayValue,
			Secret: value.Secret,
		})
	}
	return ordered
}

func envVarMapFromOrdered(values []orderedEnvVarSpec) map[string]EnvVarSpec {
	if len(values) == 0 {
		return nil
	}
	result := make(map[string]EnvVarSpec, len(values))
	for _, value := range values {
		result[value.Name] = EnvVarSpec{Value: value.Value, Secret: value.Secret}
	}
	return result
}

func orderedMCPServers(values map[string]NormalizedMCPServerSpec, redactSecrets bool) []orderedMCPServerSpec {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	ordered := make([]orderedMCPServerSpec, 0, len(keys))
	for _, key := range keys {
		value := values[key]
		ordered = append(ordered, orderedMCPServerSpec{
			Name:      key,
			Type:      value.Type,
			Transport: value.Transport,
			Command:   value.Command,
			Args:      slices.Clone(value.Args),
			Env:       orderedEnvVars(value.Env, redactSecrets),
			URL:       value.URL,
			Headers:   orderedEnvVars(value.Headers, redactSecrets),
		})
	}
	return ordered
}

func mcpMapFromOrdered(values []orderedMCPServerSpec) map[string]NormalizedMCPServerSpec {
	if len(values) == 0 {
		return nil
	}
	result := make(map[string]NormalizedMCPServerSpec, len(values))
	for _, value := range values {
		result[value.Name] = NormalizedMCPServerSpec{
			Type:      value.Type,
			Transport: value.Transport,
			Command:   value.Command,
			Args:      slices.Clone(value.Args),
			Env:       envVarMapFromOrdered(value.Env),
			URL:       value.URL,
			Headers:   envVarMapFromOrdered(value.Headers),
		}
	}
	return result
}

func cloneNormalizedDriverSpec(value *NormalizedDriverSpec) *NormalizedDriverSpec {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.Boxlite = cloneBoxliteDriverSpec(value.Boxlite)
	cloned.Docker = cloneDockerDriverSpec(value.Docker)
	cloned.Microsandbox = cloneMicrosandboxDriverSpec(value.Microsandbox)
	cloned.K8s = cloneK8sDriverSpec(value.K8s)
	return &cloned
}

func cloneNormalizedSchedulerSpec(value *NormalizedSchedulerSpec) *NormalizedSchedulerSpec {
	if value == nil {
		return nil
	}
	cloned := &NormalizedSchedulerSpec{
		Enabled:           value.Enabled,
		SandboxPolicy:     value.SandboxPolicy,
		ConcurrencyPolicy: value.ConcurrencyPolicy,
		RunTimeout:        value.RunTimeout,
		DisplayName:       value.DisplayName,
		Description:       value.Description,
		Model:             value.Model,
		Script:            value.Script,
		scriptSource:      cloneSourcePointer(value.scriptSource),
	}
	for _, trigger := range value.Triggers {
		cloned.Triggers = append(cloned.Triggers, cloneNormalizedTriggerSpec(trigger))
	}
	return cloned
}

func cloneSourcePointer(value *sources.Source) *sources.Source {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneNormalizedTriggerSpec(value NormalizedTriggerSpec) NormalizedTriggerSpec {
	cloned := value
	if value.Event != nil {
		event := *value.Event
		cloned.Event = &event
	}
	return cloned
}

func cloneJupyterSpec(value *JupyterSpec) *JupyterSpec {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneEntrypointSpec(value *EntrypointSpec) *EntrypointSpec {
	if value == nil {
		return nil
	}
	return &EntrypointSpec{
		Command: append([]string(nil), value.Command...),
		Cwd:     value.Cwd,
	}
}

// cloneNormalizedSandboxSpec deep-clones the nested network declaration. The
// sandbox spec is otherwise shared by pointer between the ordered output and
// the normalized spec, which would let a caller that mutates one view change
// the canonical JSON of the other.
func cloneNormalizedSandboxSpec(value *NormalizedSandboxSpec) *NormalizedSandboxSpec {
	if value == nil {
		return nil
	}
	cloned := *value
	if value.Network != nil {
		network := *value.Network
		network.Allow = cloneNormalizedNetworkAllow(value.Network.Allow)
		network.Deny = cloneNormalizedNetworkDeny(value.Network.Deny)
		cloned.Network = &network
	}
	if value.Resources != nil {
		resources := *value.Resources
		cloned.Resources = &resources
	}
	return &cloned
}

// cloneNormalizedNetworkAllow copies the allowances deeply, including each
// entry's address list and L7 constraint. A shallow copy would share those
// backing arrays with the source declaration, so an in-place edit through one
// view would change the canonical JSON and hash the clone exists to protect.
func cloneNormalizedNetworkAllow(values []NormalizedSandboxNetworkAllowSpec) []NormalizedSandboxNetworkAllowSpec {
	if values == nil {
		return nil
	}
	cloned := make([]NormalizedSandboxNetworkAllowSpec, len(values))
	for i, value := range values {
		value.AllowedIPs = append([]string(nil), value.AllowedIPs...)
		value.Binaries = append([]string(nil), value.Binaries...)
		value.Methods = append([]string(nil), value.Methods...)
		value.Paths = append([]string(nil), value.Paths...)
		value.InjectHeaders = cloneStringMap(value.InjectHeaders)
		cloned[i] = value
	}
	return cloned
}

// cloneNormalizedNetworkDeny copies the denial list. Deny entries are value
// types, but each carries a binary scope slice that must be copied too.
func cloneNormalizedNetworkDeny(values []NormalizedSandboxNetworkDenySpec) []NormalizedSandboxNetworkDenySpec {
	if values == nil {
		return nil
	}
	cloned := make([]NormalizedSandboxNetworkDenySpec, len(values))
	for i, value := range values {
		value.Binaries = append([]string(nil), value.Binaries...)
		cloned[i] = value
	}
	return cloned
}
