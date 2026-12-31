package compose

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sources"

	"github.com/robfig/cron/v3"
)

const (
	DriverBoxlite      = "boxlite"
	DriverDocker       = "docker"
	DriverMicrosandbox = "microsandbox"
	DriverFirecracker  = "firecracker"
	DriverK8s          = "k8s"
)

var stableIdentifierPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
var invalidDefaultProjectNamePattern = regexp.MustCompile(`[^a-z0-9_-]`)
var volumeSourceNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
var volumeDriverPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]*$`)
var envReferencePattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
var composeCronParser = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

type NormalizeOptions struct {
	ProjectDir           string
	ComposePath          string
	Env                  map[string]string
	SourceCredentials    SourceCredentialMode
	ResolveScriptURLs    bool
	ScriptSourceResolver ScriptSourceResolver
	Context              context.Context
}

type NormalizedProjectSpec struct {
	Name           string                                 `yaml:"name" json:"name"`
	Variables      map[string]EnvVarSpec                  `yaml:"variables,omitempty" json:"variables,omitempty"`
	Workspaces     map[string]WorkspaceSpec               `yaml:"workspaces,omitempty" json:"workspaces,omitempty"`
	MCPServers     map[string]NormalizedMCPServerSpec     `yaml:"mcp_servers,omitempty" json:"mcp_servers,omitempty"`
	OctoBusServers map[string]NormalizedOctoBusServerSpec `yaml:"octobus_servers,omitempty" json:"octobus_servers,omitempty"`
	Volumes        map[string]NormalizedVolumeSpec        `yaml:"volumes,omitempty" json:"volumes,omitempty"`
	Agents         []NormalizedAgentSpec                  `yaml:"agents,omitempty" json:"agents,omitempty"`
}

// NormalizedAgentSpec is one normalized agent. Driver is nil when the agent
// omitted its driver: the effective runtime then comes from the deployment, so
// omission is preserved in canonical output and the spec hash.
type NormalizedAgentSpec struct {
	Name         string                             `yaml:"name" json:"name"`
	Enabled      bool                               `yaml:"enabled" json:"enabled"`
	DisplayName  string                             `yaml:"display_name,omitempty" json:"display_name,omitempty"`
	Description  string                             `yaml:"description,omitempty" json:"description,omitempty"`
	Provider     string                             `yaml:"provider,omitempty" json:"provider,omitempty"`
	Model        string                             `yaml:"model,omitempty" json:"model,omitempty"`
	Effort       string                             `yaml:"effort,omitempty" json:"effort,omitempty"`
	SystemPrompt string                             `yaml:"system_prompt,omitempty" json:"system_prompt,omitempty"`
	Image        string                             `yaml:"image,omitempty" json:"image,omitempty"`
	Build        *NormalizedBuildSpec               `yaml:"build,omitempty" json:"build,omitempty"`
	Driver       *NormalizedDriverSpec              `yaml:"driver,omitempty" json:"driver,omitempty"`
	Env          map[string]EnvVarSpec              `yaml:"env,omitempty" json:"env,omitempty"`
	MCPServers   map[string]NormalizedMCPServerSpec `yaml:"mcp_servers,omitempty" json:"mcp_servers,omitempty"`
	CapsetIDs    []string                           `yaml:"capset_ids,omitempty" json:"capset_ids,omitempty"`
	Skills       []NormalizedSkillSpec              `yaml:"skills,omitempty" json:"skills,omitempty"`
	Volumes      []NormalizedVolumeMountSpec        `yaml:"volumes,omitempty" json:"volumes,omitempty"`
	Workspace    *WorkspaceSpec                     `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	// Policy is the normalized agent policy block. Normalization always writes
	// this key.
	Policy *NormalizedSandboxSpec `yaml:"policy,omitempty" json:"policy,omitempty"`
	// Sandbox is the deprecated spelling, read only so specs persisted before
	// the rename keep their declared policy. Normalization never sets it.
	Sandbox   *NormalizedSandboxSpec   `yaml:"sandbox,omitempty" json:"sandbox,omitempty"`
	Scheduler *NormalizedSchedulerSpec `yaml:"scheduler,omitempty" json:"scheduler,omitempty"`
	Jupyter   *JupyterSpec             `yaml:"jupyter,omitempty" json:"jupyter,omitempty"`
}

type NormalizedSandboxSpec struct {
	StoppedRuntimePolicy string `yaml:"stopped_runtime_policy" json:"stopped_runtime_policy"`
	// Network is nil when the sandbox declared no network policy. The
	// omitempty tag is what keeps an undeclared sandbox byte-identical in
	// canonical JSON, and therefore in the spec hash.
	Network *NormalizedSandboxNetworkSpec `yaml:"network,omitempty" json:"network,omitempty"`
	// Resources is nil when the sandbox declared no resource limit. Like
	// Network, omitempty keeps an undeclared sandbox's canonical JSON and spec
	// hash unchanged.
	Resources *NormalizedSandboxResourcesSpec `yaml:"resources,omitempty" json:"resources,omitempty"`
}

// NormalizedSandboxNetworkSpec is the validated declaration. Default is always
// present ("allow-all" or "deny-all") and selects the mode: "deny-all" is
// allowlist mode, "allow-all" is denylist mode. Allow and Deny are sorted so the
// canonical JSON and hash do not depend on declaration order, and duplicates are
// rejected during normalization rather than silently collapsed.
type NormalizedSandboxNetworkSpec struct {
	Default string                              `yaml:"default" json:"default"`
	Allow   []NormalizedSandboxNetworkAllowSpec `yaml:"allow,omitempty" json:"allow,omitempty"`
	Deny    []NormalizedSandboxNetworkDenySpec  `yaml:"deny,omitempty" json:"deny,omitempty"`
}

// NormalizedSandboxNetworkAllowSpec is one validated allowance. It names a
// destination, optionally narrowed by an L7 method/path constraint.
type NormalizedSandboxNetworkAllowSpec struct {
	Host string `yaml:"host" json:"host"`
	Port int    `yaml:"port" json:"port"`
	// Transport is the normalized L4 transport. It is empty for the TCP
	// default, which keeps an existing declaration's canonical JSON and spec
	// hash byte-identical, and "udp" or "any" otherwise.
	Transport string `yaml:"transport,omitempty" json:"transport,omitempty"`
	// AllowedIPs are the canonical CIDRs a name may resolve to for this
	// allowance to apply. It is empty when the declaration left the addresses
	// unconstrained, and it participates in the canonical JSON and spec hash.
	AllowedIPs []string `yaml:"allowed_ips,omitempty" json:"allowed_ips,omitempty"`
	// Binaries are the canonical absolute executable paths this allowance is
	// scoped to. It is empty when the declaration did not scope the entry to a
	// binary, and it participates in the canonical JSON and spec hash.
	Binaries []string `yaml:"binaries,omitempty" json:"binaries,omitempty"`
	// Methods and Paths are the canonical L7 constraint. Empty means the
	// destination-only behavior, and the fields are omitted from canonical JSON
	// so a declaration that does not use L7 keeps its existing hash.
	Methods []string `yaml:"methods,omitempty" json:"methods,omitempty"`
	Paths   []string `yaml:"paths,omitempty" json:"paths,omitempty"`
	// InjectHeaders are validated header templates; values reference daemon
	// environment variables and are resolved only by the proxy.
	InjectHeaders map[string]string `yaml:"inject_headers,omitempty" json:"inject_headers,omitempty"`
	// Enforcement is the normalized per-entry enforcement. It is empty when the
	// declaration omitted it, which keeps an existing spec byte-identical and
	// means the global behavior (enforce).
	Enforcement string `yaml:"enforcement,omitempty" json:"enforcement,omitempty"`
}

// NormalizedSandboxNetworkDenySpec is one validated refusal. It carries no
// address or enforcement constraint: a denial refuses the destination itself,
// and an audit-only denial would not refuse.
type NormalizedSandboxNetworkDenySpec struct {
	Host string `yaml:"host" json:"host"`
	Port int    `yaml:"port" json:"port"`
	// Transport is the normalized L4 transport. It is empty for the TCP
	// default and "udp" or "any" otherwise, matching an allowance entry.
	Transport string `yaml:"transport,omitempty" json:"transport,omitempty"`
	// Binaries are the canonical absolute executable paths this denial is
	// scoped to. It is empty when the denial applies to every executable.
	Binaries []string `yaml:"binaries,omitempty" json:"binaries,omitempty"`
}

type NormalizedMCPServerSpec struct {
	Type      string                `yaml:"type" json:"type"`
	Transport string                `yaml:"transport,omitempty" json:"transport,omitempty"`
	Command   string                `yaml:"command,omitempty" json:"command,omitempty"`
	Args      []string              `yaml:"args,omitempty" json:"args,omitempty"`
	Env       map[string]EnvVarSpec `yaml:"env,omitempty" json:"env,omitempty"`
	URL       string                `yaml:"url,omitempty" json:"url,omitempty"`
	Headers   map[string]EnvVarSpec `yaml:"headers,omitempty" json:"headers,omitempty"`
}

type NormalizedOctoBusServerSpec struct {
	URL   string `yaml:"url" json:"url"`
	Token string `yaml:"token,omitempty" json:"token,omitempty"`
}

type NormalizedSkillSpec struct {
	Name     string `yaml:"name,omitempty" json:"name,omitempty"`
	Provider string `yaml:"provider,omitempty" json:"provider,omitempty"`
	URL      string `yaml:"url,omitempty" json:"url,omitempty"`
	Ref      string `yaml:"ref,omitempty" json:"ref,omitempty"`
	Path     string `yaml:"path,omitempty" json:"path,omitempty"`
	Format   string `yaml:"format,omitempty" json:"format,omitempty"`
	Username string `yaml:"username,omitempty" json:"username,omitempty"`
	Password string `yaml:"password,omitempty" json:"password,omitempty"`
	Token    string `yaml:"token,omitempty" json:"token,omitempty"`
}

type NormalizedVolumeSpec struct {
	Name     string            `yaml:"name,omitempty" json:"name,omitempty"`
	Driver   string            `yaml:"driver,omitempty" json:"driver,omitempty"`
	External bool              `yaml:"external,omitempty" json:"external,omitempty"`
	Labels   map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
	Options  map[string]string `yaml:"options,omitempty" json:"options,omitempty"`
}

type NormalizedVolumeMountSpec struct {
	Type     string `yaml:"type" json:"type"`
	Source   string `yaml:"source" json:"source"`
	Target   string `yaml:"target" json:"target"`
	ReadOnly bool   `yaml:"read_only,omitempty" json:"read_only,omitempty"`
}

type NormalizedBuildSpec struct {
	Context    string            `yaml:"context,omitempty" json:"context,omitempty"`
	Dockerfile string            `yaml:"dockerfile,omitempty" json:"dockerfile,omitempty"`
	Target     string            `yaml:"target,omitempty" json:"target,omitempty"`
	Args       map[string]string `yaml:"args,omitempty" json:"args,omitempty"`
	Platforms  []string          `yaml:"platforms,omitempty" json:"platforms,omitempty"`
	Tags       []string          `yaml:"tags,omitempty" json:"tags,omitempty"`
	NoCache    bool              `yaml:"no_cache,omitempty" json:"no_cache,omitempty"`
	Pull       bool              `yaml:"pull,omitempty" json:"pull,omitempty"`
}

type NormalizedDriverSpec struct {
	Name         string                  `yaml:"name" json:"name"`
	Boxlite      *BoxliteDriverSpec      `yaml:"boxlite,omitempty" json:"boxlite,omitempty"`
	Docker       *DockerDriverSpec       `yaml:"docker,omitempty" json:"docker,omitempty"`
	Microsandbox *MicrosandboxDriverSpec `yaml:"microsandbox,omitempty" json:"microsandbox,omitempty"`
	K8s          *K8sDriverSpec          `yaml:"k8s,omitempty" json:"k8s,omitempty"`
}

type NormalizedSchedulerSpec struct {
	Enabled           bool                    `yaml:"enabled" json:"enabled"`
	SandboxPolicy     string                  `yaml:"sandbox_policy" json:"sandbox_policy"`
	ConcurrencyPolicy string                  `yaml:"concurrency_policy" json:"concurrency_policy"`
	RunTimeout        string                  `yaml:"run_timeout,omitempty" json:"run_timeout,omitempty"`
	DisplayName       string                  `yaml:"display_name,omitempty" json:"display_name,omitempty"`
	Description       string                  `yaml:"description,omitempty" json:"description,omitempty"`
	Model             string                  `yaml:"model,omitempty" json:"model,omitempty"`
	Script            string                  `yaml:"script,omitempty" json:"script,omitempty"`
	Triggers          []NormalizedTriggerSpec `yaml:"triggers,omitempty" json:"triggers,omitempty"`

	scriptSource *sources.Source
}

// HasScript reports whether a scheduler has either an inline script snapshot
// or an unresolved URL source.
func (s *NormalizedSchedulerSpec) HasScript() bool {
	return s != nil && (strings.TrimSpace(s.Script) != "" || s.scriptSource != nil)
}

func (s *NormalizedSchedulerSpec) hasUnresolvedScriptSource() bool {
	return s != nil && s.scriptSource != nil
}

type NormalizedTriggerSpec struct {
	Name          string            `yaml:"name,omitempty" json:"name,omitempty"`
	Kind          string            `yaml:"kind" json:"kind"`
	Cron          string            `yaml:"cron,omitempty" json:"cron,omitempty"`
	Timezone      string            `yaml:"timezone,omitempty" json:"timezone,omitempty"`
	Interval      string            `yaml:"interval,omitempty" json:"interval,omitempty"`
	Timeout       string            `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Event         *EventTriggerSpec `yaml:"event,omitempty" json:"event,omitempty"`
	Prompt        string            `yaml:"prompt,omitempty" json:"prompt,omitempty"`
	IncludeEvent  *bool             `yaml:"include_event,omitempty" json:"include_event,omitempty"`
	SandboxPolicy string            `yaml:"sandbox_policy,omitempty" json:"sandbox_policy,omitempty"`
}

// IncludesEvent reports whether the trigger appends its triggering event to
// the prompt. Only event triggers do, unless they set include_event: false;
// normalization keeps IncludeEvent nil for the default.
func (t NormalizedTriggerSpec) IncludesEvent() bool {
	return t.Kind == "event" && t.Event != nil && (t.IncludeEvent == nil || *t.IncludeEvent)
}

type ValidationError struct {
	Path    string
	Message string
}

func (e *ValidationError) Error() string {
	if e.Path == "" {
		return "validate compose: " + e.Message
	}
	return fmt.Sprintf("validate compose field %s: %s", e.Path, e.Message)
}

func Normalize(spec *ProjectSpec, options NormalizeOptions) (*NormalizedProjectSpec, error) {
	if spec == nil {
		return nil, &ValidationError{Message: "spec is required"}
	}

	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = defaultProjectName(options)
	}
	if err := validateProjectName("name", name); err != nil {
		return nil, err
	}

	normalized := &NormalizedProjectSpec{Name: name}
	variables, err := normalizeEnvVarMap("variables", spec.Variables, options)
	if err != nil {
		return nil, err
	}
	normalized.Variables = variables
	workspaces, err := normalizeProjectWorkspaces(spec.Workspaces, options)
	if err != nil {
		return nil, err
	}
	normalized.Workspaces = workspaces
	mcps, err := normalizeMCPMap("mcp_servers", spec.MCPServers, options)
	if err != nil {
		return nil, err
	}
	normalized.MCPServers = mcps
	octobusServers, err := normalizeOctoBusMap("octobus_servers", spec.OctoBusServers, options)
	if err != nil {
		return nil, err
	}
	normalized.OctoBusServers = octobusServers
	volumes, err := normalizeProjectVolumes(spec.Volumes)
	if err != nil {
		return nil, err
	}
	normalized.Volumes = volumes
	// The policy library is resolved into each agent and is not carried further:
	// what the engine enforces is the agent's effective policy block. Every entry
	// is normalized here so a broken definition fails the project even when no
	// agent selects it yet.
	policies, err := normalizePolicyMap("policies", spec.Policies)
	if err != nil {
		return nil, err
	}

	agentNames := make([]string, 0, len(spec.Agents))
	for name := range spec.Agents {
		agentNames = append(agentNames, name)
	}
	slices.Sort(agentNames)

	for _, agentName := range agentNames {
		if err := validateStableIdentifier(joinPath("agents", agentName), agentName, "agent name"); err != nil {
			return nil, err
		}
		agent := spec.Agents[agentName]
		normalizedAgent, err := normalizeAgent(agentName, agent, options, normalized, policies)
		if err != nil {
			return nil, err
		}
		normalized.Agents = append(normalized.Agents, normalizedAgent)
	}

	return normalized, nil
}

func NormalizeFile(path string) (*NormalizedProjectSpec, error) {
	spec, err := ParseFile(path)
	if err != nil {
		return nil, err
	}
	normalized, err := Normalize(spec, NormalizeOptions{ComposePath: path})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return normalized, nil
}

func normalizeAgent(name string, agent AgentSpec, options NormalizeOptions, project *NormalizedProjectSpec, policies map[string]NormalizedSandboxSpec) (NormalizedAgentSpec, error) {
	enabled := true
	if agent.Enabled != nil {
		enabled = *agent.Enabled
	}
	driver, err := normalizeDriverSpec(joinPath("agents", name)+".driver", agent.Driver)
	if err != nil {
		return NormalizedAgentSpec{}, err
	}
	scheduler, err := normalizeSchedulerSpec(joinPath("agents", name)+".scheduler", agent.Scheduler, options)
	if err != nil {
		return NormalizedAgentSpec{}, err
	}
	jupyter, err := normalizeJupyterSpec(joinPath("agents", name)+".jupyter", agent.Jupyter)
	if err != nil {
		return NormalizedAgentSpec{}, err
	}
	env, err := normalizeEnvVarMap(joinPath("agents", name)+".env", agent.Env, options)
	if err != nil {
		return NormalizedAgentSpec{}, err
	}
	agentMCPServers, err := normalizeAgentMCPEntries(joinPath("agents", name), agent.MCPServers, project.MCPServers, options)
	if err != nil {
		return NormalizedAgentSpec{}, err
	}
	build, err := normalizeBuildSpec(joinPath("agents", name)+".build", agent.Build)
	if err != nil {
		return NormalizedAgentSpec{}, err
	}
	volumes, err := normalizeVolumeMountSpecs(joinPath("agents", name)+".volumes", agent.Volumes, project.Volumes)
	if err != nil {
		return NormalizedAgentSpec{}, err
	}
	skills, err := normalizeSkillSpecs(joinPath("agents", name)+".skills", agent.Skills, options)
	if err != nil {
		return NormalizedAgentSpec{}, err
	}
	if err := validateDshSkillNames(joinPath("agents", name)+".skills", agent.Provider, skills); err != nil {
		return NormalizedAgentSpec{}, err
	}
	effort := strings.TrimSpace(agent.Effort)
	if effort != "" {
		path := joinPath("agents", name) + ".effort"
		switch effort {
		case "off", "minimal", "low", "medium", "high", "xhigh", "max":
		default:
			return NormalizedAgentSpec{}, &ValidationError{Path: path, Message: "expected off, minimal, low, medium, high, xhigh or max"}
		}
	}
	model, err := interpolateEnvValue(joinPath("agents", name)+".model", strings.TrimSpace(agent.Model), options)
	if err != nil {
		return NormalizedAgentSpec{}, err
	}
	workspace, err := resolveAgentWorkspace(joinPath("agents", name)+".workspace", agent.Workspace, project.Workspaces, options)
	if err != nil {
		return NormalizedAgentSpec{}, err
	}
	policyKey, declaredPolicy, err := resolveDeclaredPolicyBlock(joinPath("agents", name), agent.Policy, agent.Sandbox)
	if err != nil {
		return NormalizedAgentSpec{}, err
	}
	policy, err := normalizeAgentPolicy(joinPath("agents", name)+"."+policyKey, declaredPolicy, policies)
	if err != nil {
		return NormalizedAgentSpec{}, err
	}
	capsetIDs := normalizeStringList(agent.CapsetIDs)
	if err := validateAgentCapsetReferences(joinPath("agents", name)+".capset_ids", capsetIDs, project.OctoBusServers); err != nil {
		return NormalizedAgentSpec{}, err
	}
	normalized := NormalizedAgentSpec{
		Name:         name,
		Enabled:      enabled,
		DisplayName:  strings.TrimSpace(agent.DisplayName),
		Description:  strings.TrimSpace(agent.Description),
		Provider:     strings.TrimSpace(agent.Provider),
		Model:        model,
		Effort:       effort,
		SystemPrompt: agent.SystemPrompt,
		Image:        strings.TrimSpace(agent.Image),
		Build:        build,
		Driver:       driver,
		Env:          env,
		MCPServers:   agentMCPServers,
		CapsetIDs:    capsetIDs,
		Skills:       skills,
		Volumes:      volumes,
		Workspace:    workspace,
		Policy:       policy,
		Scheduler:    scheduler,
		Jupyter:      jupyter,
	}
	// A declared driver is the effective driver, so its runtime constraints are
	// checked here. When the agent omits its driver, the effective driver comes
	// from the deployment and is only known to the daemon, which validates the
	// normalized agent through ValidateRuntimeDriver.
	if driver != nil {
		if err := normalized.validateRuntimeDriver(driver.Name, policyKey); err != nil {
			return NormalizedAgentSpec{}, err
		}
	}
	return normalized, nil
}

// normalizePolicyMap normalizes the project's policy library. An entry is a
// definition, never a reference to another entry, so a scalar there is rejected
// rather than silently resolved.
func normalizePolicyMap(path string, policies map[string]SandboxSpec) (map[string]NormalizedSandboxSpec, error) {
	if len(policies) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(policies))
	for name := range policies {
		names = append(names, name)
	}
	slices.Sort(names)
	normalized := make(map[string]NormalizedSandboxSpec, len(policies))
	for _, name := range names {
		itemPath := joinPath(path, name)
		definition := policies[name]
		if ref := strings.TrimSpace(definition.Ref); ref != "" {
			return nil, &ValidationError{
				Path:    itemPath,
				Message: fmt.Sprintf("a project policy defines a block; it cannot reference %q", ref),
			}
		}
		block, err := normalizeSandboxSpec(itemPath, &definition)
		if err != nil {
			return nil, err
		}
		if block != nil {
			normalized[name] = *block
		}
	}
	return normalized, nil
}

// normalizeAgentPolicy produces the policy block an agent actually enforces:
// either the project policy it named, or the block it declared inline.
//
// A name and an inline block cannot both be present, because a scalar decodes to
// a reference and a mapping to a block. The two forms are exclusive by
// construction rather than by validation, so there is no precedence rule to
// document.
func normalizeAgentPolicy(path string, declared *SandboxSpec, policies map[string]NormalizedSandboxSpec) (*NormalizedSandboxSpec, error) {
	if declared == nil {
		return nil, nil
	}
	if ref := strings.TrimSpace(declared.Ref); ref != "" {
		policy, ok := policies[ref]
		if !ok {
			return nil, &ValidationError{Path: path, Message: fmt.Sprintf("policy %q is not defined in policies", ref)}
		}
		// Every agent that references one library policy gets its own copy: the
		// map value shares its Network block with the library entry, so returning
		// it directly would let an edit through one agent change every other
		// agent that references the same policy.
		return cloneNormalizedSandboxSpec(&policy), nil
	}
	return normalizeSandboxSpec(path, declared)
}

// resolveDeclaredPolicyBlock returns the policy block an agent declared and the
// key it used. `sandbox` is the deprecated spelling of `policy`; declaring both
// is rejected rather than silently resolved, because the two blocks could
// disagree about a policy that the engine enforces.
func resolveDeclaredPolicyBlock(path string, policy, legacy *SandboxSpec) (string, *SandboxSpec, error) {
	switch {
	case policy != nil && legacy != nil:
		return "", nil, &ValidationError{
			Path:    path + ".sandbox",
			Message: "declare either policy or its deprecated spelling sandbox, not both",
		}
	case policy != nil:
		return "policy", policy, nil
	case legacy != nil:
		return "sandbox", legacy, nil
	default:
		return "policy", nil, nil
	}
}

func normalizeSandboxSpec(path string, sandbox *SandboxSpec) (*NormalizedSandboxSpec, error) {
	if sandbox == nil {
		return nil, nil
	}
	policy, err := NormalizeStoppedRuntimePolicy(sandbox.StoppedRuntimePolicy)
	if err != nil {
		return nil, &ValidationError{Path: path + ".stopped_runtime_policy", Message: err.Error()}
	}
	network, err := NormalizeSandboxNetworkSpec(path+".network", sandbox.Network)
	if err != nil {
		return nil, err
	}
	resources, err := NormalizeSandboxResourcesSpec(path+".resources", sandbox.Resources)
	if err != nil {
		return nil, err
	}
	return &NormalizedSandboxSpec{StoppedRuntimePolicy: policy, Network: network, Resources: resources}, nil
}

func normalizeProjectWorkspaces(values map[string]WorkspaceSpec, options NormalizeOptions) (map[string]WorkspaceSpec, error) {
	if len(values) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	normalized := make(map[string]WorkspaceSpec, len(values))
	for _, rawKey := range keys {
		key := strings.TrimSpace(rawKey)
		if err := validateStableIdentifier(joinPath("workspaces", rawKey), key, "workspace name"); err != nil {
			return nil, err
		}
		if _, exists := normalized[key]; exists {
			return nil, &ValidationError{Path: joinPath("workspaces", rawKey), Message: fmt.Sprintf("duplicate workspace %q", key)}
		}
		item := values[rawKey]
		workspace, err := normalizeInlineWorkspaceSpec(joinPath("workspaces", key), &item, key, options)
		if err != nil {
			return nil, err
		}
		normalized[key] = *workspace
	}
	return normalized, nil
}

func normalizeMCPMap(path string, values map[string]MCPServerSpec, options NormalizeOptions) (map[string]NormalizedMCPServerSpec, error) {
	if len(values) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	normalized := make(map[string]NormalizedMCPServerSpec, len(values))
	for _, key := range keys {
		if err := validateStableIdentifier(joinPath(path, key), key, "mcp name"); err != nil {
			return nil, err
		}
		server, err := normalizeMCPServer(joinPath(path, key), values[key], options)
		if err != nil {
			return nil, err
		}
		normalized[key] = server
	}
	return normalized, nil
}

func resolveAgentWorkspace(path string, spec *WorkspaceSpec, globals map[string]WorkspaceSpec, options NormalizeOptions) (*WorkspaceSpec, error) {
	if spec == nil {
		return nil, nil
	}
	trimmed := cloneWorkspaceSpec(spec)
	hasName := trimmed.Name != ""
	hasInline := workspaceSource(*trimmed).HasContent() || trimmed.Target != ""
	if !hasInline && (trimmed.Mode != "" || trimmed.ReadOnly) {
		return nil, &ValidationError{Path: path, Message: "workspace mode and read_only require an inline source; set them on the named workspace definition instead"}
	}
	switch {
	case hasName && !hasInline:
		workspace, ok := globals[trimmed.Name]
		if !ok {
			return nil, &ValidationError{Path: path + ".name", Message: fmt.Sprintf("workspace %q is not defined", trimmed.Name)}
		}
		resolved := cloneWorkspaceSpec(&workspace)
		resolved.Name = ""
		return resolved, nil
	case hasInline:
		return normalizeInlineWorkspaceSpec(path, trimmed, trimmed.Name, options)
	default:
		return nil, &ValidationError{Path: path, Message: "workspace is required"}
	}
}

func normalizeInlineWorkspaceSpec(path string, spec *WorkspaceSpec, defaultName string, options NormalizeOptions) (*WorkspaceSpec, error) {
	if spec == nil {
		return nil, &ValidationError{Path: path, Message: "workspace is required"}
	}
	workspace := cloneWorkspaceSpec(spec)
	workspace.Name = strings.TrimSpace(workspace.Name)
	provider := strings.ToLower(strings.TrimSpace(workspace.Provider))
	if provider == "" {
		return nil, &ValidationError{Path: path + ".provider", Message: "workspace provider is required"}
	}
	normalizedSource := workspaceSource(*workspace).Normalized()
	var err error
	normalizedSource, err = normalizeSourceCredentials(path, normalizedSource, options)
	if err != nil {
		return nil, err
	}
	applyWorkspaceSource(workspace, normalizedSource)
	workspace.Provider = provider
	workspace.Name = defaultName
	if err := normalizeWorkspaceDelivery(path, workspace); err != nil {
		return nil, err
	}
	switch provider {
	case sources.ProviderFile:
		if strings.TrimSpace(workspace.URL) != "" {
			return nil, &ValidationError{Path: path + ".url", Message: "file workspace does not support url"}
		}
		if strings.TrimSpace(workspace.Ref) != "" {
			return nil, &ValidationError{Path: path + ".ref", Message: "file workspace does not support ref"}
		}
		if strings.TrimSpace(workspace.Format) != "" {
			return nil, &ValidationError{Path: path + ".format", Message: "file workspace does not support format"}
		}
		if normalizedSource.HasAuthentication() {
			return nil, &ValidationError{Path: path, Message: "file workspace does not support authentication"}
		}
		cleanPath, err := sources.CleanLocalWorkspacePath(workspace.Path)
		if err != nil {
			return nil, &ValidationError{Path: path + ".path", Message: err.Error()}
		}
		workspace.Path = cleanPath
	case sources.ProviderGit:
		if strings.TrimSpace(workspace.URL) == "" {
			return nil, &ValidationError{Path: path + ".url", Message: "git workspace url is required"}
		}
		if strings.TrimSpace(workspace.Path) != "" {
			return nil, &ValidationError{Path: path + ".path", Message: "git workspace does not support a source path"}
		}
		if strings.TrimSpace(workspace.Format) != "" {
			return nil, &ValidationError{Path: path + ".format", Message: "git workspace does not support format"}
		}
		workspace.URL = strings.TrimSpace(workspace.URL)
	case sources.ProviderHTTP:
		if strings.TrimSpace(workspace.URL) == "" {
			return nil, &ValidationError{Path: path + ".url", Message: "http workspace url is required"}
		}
		if strings.TrimSpace(workspace.Ref) != "" {
			return nil, &ValidationError{Path: path + ".ref", Message: "http workspace does not support ref"}
		}
		if workspace.Format != sources.FormatZIP {
			return nil, &ValidationError{Path: path + ".format", Message: "http workspace format must be zip"}
		}
		workspace.URL = strings.TrimSpace(workspace.URL)
	default:
		return nil, &ValidationError{Path: path + ".provider", Message: fmt.Sprintf("unsupported workspace provider %q", workspace.Provider)}
	}
	target, err := cleanWorkspaceTarget(workspace.Target)
	if err != nil {
		return nil, &ValidationError{Path: path + ".target", Message: err.Error()}
	}
	workspace.Target = target
	return workspace, nil
}

func cleanWorkspaceTarget(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ".", nil
	}
	if filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("workspace target %q must be relative", trimmed)
	}
	clean := filepath.Clean(trimmed)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("workspace target %q must stay within workspace root", trimmed)
	}
	return clean, nil
}

func normalizeMCPServer(path string, server MCPServerSpec, options NormalizeOptions) (NormalizedMCPServerSpec, error) {
	serverType := strings.ToLower(strings.TrimSpace(server.Type))
	transport := strings.ToLower(strings.TrimSpace(server.Transport))
	command := strings.TrimSpace(server.Command)
	args := normalizeStringList(server.Args)
	env, err := normalizeEnvVarMap(path+".env", server.Env, options)
	if err != nil {
		return NormalizedMCPServerSpec{}, err
	}
	url, err := interpolateEnvValue(path+".url", strings.TrimSpace(server.URL), options)
	if err != nil {
		return NormalizedMCPServerSpec{}, err
	}
	headers, err := normalizeEnvVarMap(path+".headers", server.Headers, options)
	if err != nil {
		return NormalizedMCPServerSpec{}, err
	}
	switch serverType {
	case "local":
		if command == "" {
			return NormalizedMCPServerSpec{}, &ValidationError{Path: path + ".command", Message: "command is required for local mcp"}
		}
		if transport != "" {
			return NormalizedMCPServerSpec{}, &ValidationError{Path: path + ".transport", Message: "transport is not supported for local mcp"}
		}
		if url != "" {
			return NormalizedMCPServerSpec{}, &ValidationError{Path: path + ".url", Message: "url is not supported for local mcp"}
		}
		if len(headers) > 0 {
			return NormalizedMCPServerSpec{}, &ValidationError{Path: path + ".headers", Message: "headers are not supported for local mcp"}
		}
		return NormalizedMCPServerSpec{Type: serverType, Command: command, Args: args, Env: env}, nil
	case "remote":
		if transport != "sse" && transport != "http" {
			return NormalizedMCPServerSpec{}, &ValidationError{Path: path + ".transport", Message: "transport must be sse or http for remote mcp"}
		}
		if url == "" {
			return NormalizedMCPServerSpec{}, &ValidationError{Path: path + ".url", Message: "url is required for remote mcp"}
		}
		if command != "" {
			return NormalizedMCPServerSpec{}, &ValidationError{Path: path + ".command", Message: "command is not supported for remote mcp"}
		}
		if len(args) > 0 {
			return NormalizedMCPServerSpec{}, &ValidationError{Path: path + ".args", Message: "args are not supported for remote mcp"}
		}
		if len(env) > 0 {
			return NormalizedMCPServerSpec{}, &ValidationError{Path: path + ".env", Message: "env is not supported for remote mcp"}
		}
		return NormalizedMCPServerSpec{Type: serverType, Transport: transport, URL: url, Headers: headers}, nil
	default:
		return NormalizedMCPServerSpec{}, &ValidationError{Path: path + ".type", Message: "type must be local or remote"}
	}
}

func normalizeAgentMCPEntries(path string, entries AgentMCPEntriesSpec, projectMCPServers map[string]NormalizedMCPServerSpec, options NormalizeOptions) (map[string]NormalizedMCPServerSpec, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	result := make(map[string]NormalizedMCPServerSpec, len(entries))
	seenNames := make(map[string]string, len(entries))
	for index, entry := range entries {
		itemPath := fmt.Sprintf("%s.mcp_servers[%d]", path, index)
		if ref := strings.TrimSpace(entry.Ref); ref != "" {
			server, ok := projectMCPServers[ref]
			if !ok {
				return nil, &ValidationError{Path: itemPath, Message: fmt.Sprintf("mcp %q is not defined", ref)}
			}
			if _, ok := seenNames[ref]; ok {
				continue
			}
			seenNames[ref] = itemPath
			result[ref] = server
			continue
		}
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			return nil, &ValidationError{Path: itemPath + ".name", Message: "name is required for inline agent mcp"}
		}
		if prev, ok := seenNames[name]; ok {
			return nil, &ValidationError{Path: itemPath + ".name", Message: fmt.Sprintf("mcp %q is already declared at %s", name, prev)}
		}
		server, err := normalizeMCPServer(itemPath, MCPServerSpec{
			Type:      entry.Type,
			Transport: entry.Transport,
			Command:   entry.Command,
			Args:      entry.Args,
			Env:       entry.Env,
			URL:       entry.URL,
			Headers:   entry.Headers,
		}, options)
		if err != nil {
			return nil, err
		}
		seenNames[name] = itemPath
		result[name] = server
	}
	if len(result) == 0 {
		return nil, nil
	}
	return result, nil
}

func normalizeSkillSpecs(path string, values []SkillSpec, options NormalizeOptions) ([]NormalizedSkillSpec, error) {
	if len(values) == 0 {
		return nil, nil
	}
	normalized := make([]NormalizedSkillSpec, 0, len(values))
	seenNames := make(map[string]struct{}, len(values))
	for index, value := range values {
		itemPath := fmt.Sprintf("%s[%d]", path, index)
		current, err := normalizeSkillSpec(itemPath, value, options)
		if err != nil {
			return nil, err
		}
		if _, ok := seenNames[current.Name]; ok {
			return nil, &ValidationError{Path: itemPath + ".name", Message: fmt.Sprintf("duplicate skill name %q", current.Name)}
		}
		seenNames[current.Name] = struct{}{}
		normalized = append(normalized, current)
	}
	return normalized, nil
}

// interpolateSkillSourceFields interpolates each raw SkillSpec field and
// assembles them into a normalized sources.Source, ready for credential
// normalization and provider-specific validation.
func interpolateSkillSourceFields(path string, value SkillSpec, options NormalizeOptions) (string, sources.Source, error) {
	name, err := interpolateEnvValue(path+".name", strings.TrimSpace(value.Name), options)
	if err != nil {
		return "", sources.Source{}, err
	}
	provider, err := interpolateEnvValue(path+".provider", strings.TrimSpace(value.Provider), options)
	if err != nil {
		return "", sources.Source{}, err
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	urlValue, err := interpolateEnvValue(path+".url", strings.TrimSpace(value.URL), options)
	if err != nil {
		return "", sources.Source{}, err
	}
	pathValue, err := interpolateEnvValue(path+".path", strings.TrimSpace(value.Path), options)
	if err != nil {
		return "", sources.Source{}, err
	}
	ref, err := interpolateEnvValue(path+".ref", strings.TrimSpace(value.Ref), options)
	if err != nil {
		return "", sources.Source{}, err
	}
	format, err := interpolateEnvValue(path+".format", strings.TrimSpace(value.Format), options)
	if err != nil {
		return "", sources.Source{}, err
	}
	format = strings.ToLower(strings.TrimSpace(format))
	source := sources.Source{
		Provider: provider,
		URL:      urlValue,
		Ref:      ref,
		Path:     pathValue,
		Format:   format,
		Username: strings.TrimSpace(value.Username),
		Password: strings.TrimSpace(value.Password),
		Token:    strings.TrimSpace(value.Token),
	}.Normalized()
	return name, source, nil
}

func normalizeSkillSpec(path string, value SkillSpec, options NormalizeOptions) (NormalizedSkillSpec, error) {
	name, commonSource, err := interpolateSkillSourceFields(path, value, options)
	if err != nil {
		return NormalizedSkillSpec{}, err
	}
	commonSource, err = normalizeSourceCredentials(path, commonSource, options)
	if err != nil {
		return NormalizedSkillSpec{}, err
	}
	if err := validateSkillSource(path, &commonSource, options); err != nil {
		return NormalizedSkillSpec{}, err
	}
	if name == "" {
		name = inferSkillName(commonSource.URL, commonSource.Path)
	}
	if err := validateStableIdentifier(path+".name", name, "skill name"); err != nil {
		return NormalizedSkillSpec{}, err
	}
	return NormalizedSkillSpec{
		Name:     name,
		Provider: commonSource.Provider,
		URL:      commonSource.URL,
		Ref:      commonSource.Ref,
		Path:     commonSource.Path,
		Format:   commonSource.Format,
		Username: commonSource.Username,
		Password: commonSource.Password,
		Token:    commonSource.Token,
	}, nil
}

func validateSkillSource(path string, commonSource *sources.Source, options NormalizeOptions) error {
	if commonSource.Provider == "" {
		return &ValidationError{Path: path + ".provider", Message: "skill provider is required"}
	}
	switch commonSource.Provider {
	case sources.ProviderGit:
		if strings.TrimSpace(commonSource.URL) == "" {
			return &ValidationError{Path: path + ".url", Message: "git skill url is required"}
		}
		if commonSource.Format != "" {
			return &ValidationError{Path: path + ".format", Message: "git skill does not support format"}
		}
	case sources.ProviderFile:
		if commonSource.URL != "" {
			return &ValidationError{Path: path + ".url", Message: "file skill does not support url"}
		}
		if strings.TrimSpace(commonSource.Path) == "" {
			return &ValidationError{Path: path + ".path", Message: "file skill path is required"}
		}
		if commonSource.Ref != "" {
			return &ValidationError{Path: path + ".ref", Message: "file skill does not support ref"}
		}
		if commonSource.Format != "" && commonSource.Format != sources.FormatZIP {
			return &ValidationError{Path: path + ".format", Message: fmt.Sprintf("file skill format %q is not supported", commonSource.Format)}
		}
		if commonSource.HasAuthentication() {
			return &ValidationError{Path: path, Message: "file skill does not support authentication"}
		}
		commonSource.Path = normalizeFileSkillPath(commonSource.Path, options)
	case sources.ProviderHTTP:
		if strings.TrimSpace(commonSource.URL) == "" {
			return &ValidationError{Path: path + ".url", Message: "http skill url is required"}
		}
		if commonSource.Ref != "" {
			return &ValidationError{Path: path + ".ref", Message: "http skill does not support ref"}
		}
		if commonSource.Format != sources.FormatZIP {
			return &ValidationError{Path: path + ".format", Message: "http skill format must be zip"}
		}
	default:
		return &ValidationError{Path: path + ".provider", Message: fmt.Sprintf("skill provider %q is not supported", commonSource.Provider)}
	}
	return nil
}

func workspaceSource(value WorkspaceSpec) sources.Source {
	return sources.Source{
		Provider: value.Provider,
		URL:      value.URL,
		Ref:      value.Ref,
		Path:     value.Path,
		Format:   value.Format,
		Username: value.Username,
		Password: value.Password,
		Token:    value.Token,
	}.Normalized()
}

func applyWorkspaceSource(value *WorkspaceSpec, source sources.Source) {
	value.Provider = source.Provider
	value.URL = source.URL
	value.Ref = source.Ref
	value.Path = source.Path
	value.Format = source.Format
	value.Username = source.Username
	value.Password = source.Password
	value.Token = source.Token
}

func validateSourceSecrets(path string, source sources.Source) error {
	if err := sources.ValidateSecretReference("password", source.Password); err != nil {
		return &ValidationError{Path: path + ".password", Message: err.Error()}
	}
	if err := sources.ValidateSecretReference("token", source.Token); err != nil {
		return &ValidationError{Path: path + ".token", Message: err.Error()}
	}
	return nil
}

func normalizeFileSkillPath(value string, options NormalizeOptions) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	if filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	base := composeBaseDir(options)
	if base == "" {
		return filepath.Clean(value)
	}
	return filepath.Clean(filepath.Join(base, value))
}

func composeBaseDir(options NormalizeOptions) string {
	if strings.TrimSpace(options.ComposePath) != "" {
		if abs, err := filepath.Abs(strings.TrimSpace(options.ComposePath)); err == nil {
			return filepath.Dir(abs)
		}
		return filepath.Dir(strings.TrimSpace(options.ComposePath))
	}
	if strings.TrimSpace(options.ProjectDir) != "" {
		if abs, err := filepath.Abs(strings.TrimSpace(options.ProjectDir)); err == nil {
			return abs
		}
		return strings.TrimSpace(options.ProjectDir)
	}
	return ""
}

func inferSkillName(urlValue, pathValue string) string {
	candidate := strings.TrimSpace(pathValue)
	if candidate == "" {
		candidate = strings.TrimSpace(urlValue)
	}
	candidate = strings.TrimSuffix(candidate, "/")
	candidate = strings.TrimSuffix(candidate, ".zip")
	candidate = strings.TrimSuffix(candidate, ".git")
	name := filepath.Base(candidate)
	name = strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-_")
}

func normalizeProjectVolumes(values map[string]VolumeSpec) (map[string]NormalizedVolumeSpec, error) {
	if len(values) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	normalized := make(map[string]NormalizedVolumeSpec, len(values))
	for _, key := range keys {
		if err := validateStableIdentifier(joinPath("volumes", key), key, "volume key"); err != nil {
			return nil, err
		}
		value := values[key]
		driver := strings.ToLower(strings.TrimSpace(value.Driver))
		// An omitted driver inherits the deployment default (local for a Docker
		// deployment, k8s for a Kubernetes deployment), so it is preserved as
		// empty rather than resolved here. Which drivers exist is owned by the
		// deployment policy and volume manager, so only the name's syntax is
		// checked here.
		if driver != "" && !volumeDriverPattern.MatchString(driver) {
			return nil, &ValidationError{
				Path:    joinPath(joinPath("volumes", key), "driver"),
				Message: "volume driver must start with a letter and contain only lowercase letters, digits, dots, underscores, or hyphens",
			}
		}
		normalized[key] = NormalizedVolumeSpec{
			Name:     strings.TrimSpace(value.Name),
			Driver:   driver,
			External: value.External,
			Labels:   normalizeStringMap(value.Labels),
			Options:  normalizeStringMap(value.Options),
		}
	}
	return normalized, nil
}

func normalizeStringMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	out := make(map[string]string, len(values))
	for _, key := range keys {
		name := strings.TrimSpace(key)
		if name == "" {
			continue
		}
		out[name] = strings.TrimSpace(values[key])
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeVolumeMountSpecs(path string, values []VolumeMountSpec, projectVolumes map[string]NormalizedVolumeSpec) ([]NormalizedVolumeMountSpec, error) {
	if len(values) == 0 {
		return nil, nil
	}
	normalized := make([]NormalizedVolumeMountSpec, 0, len(values))
	seenTargets := make(map[string]struct{}, len(values))
	for index, value := range values {
		itemPath := fmt.Sprintf("%s[%d]", path, index)
		current, err := normalizeVolumeMountSpec(itemPath, value, projectVolumes)
		if err != nil {
			return nil, err
		}
		if _, ok := seenTargets[current.Target]; ok {
			return nil, &ValidationError{Path: itemPath + ".target", Message: fmt.Sprintf("duplicate volume target %q", current.Target)}
		}
		seenTargets[current.Target] = struct{}{}
		normalized = append(normalized, current)
	}
	return normalized, nil
}

func normalizeVolumeMountSpec(path string, value VolumeMountSpec, projectVolumes map[string]NormalizedVolumeSpec) (NormalizedVolumeMountSpec, error) {
	source := strings.TrimSpace(value.Source)
	target := strings.TrimSpace(value.Target)
	if source == "" {
		return NormalizedVolumeMountSpec{}, &ValidationError{Path: path + ".source", Message: "volume source is required"}
	}
	if target == "" {
		return NormalizedVolumeMountSpec{}, &ValidationError{Path: path + ".target", Message: "volume target is required"}
	}
	if !filepath.IsAbs(target) {
		return NormalizedVolumeMountSpec{}, &ValidationError{Path: path + ".target", Message: "volume target must be absolute"}
	}
	mountType := strings.ToLower(strings.TrimSpace(value.Type))
	if mountType == "" {
		mountType = inferVolumeMountType(source, projectVolumes)
	}
	switch mountType {
	case "volume":
		if !volumeSourceNamePattern.MatchString(source) {
			return NormalizedVolumeMountSpec{}, &ValidationError{Path: path + ".source", Message: "volume source name is invalid"}
		}
	case "bind":
		if source == "" {
			return NormalizedVolumeMountSpec{}, &ValidationError{Path: path + ".source", Message: "bind source is required"}
		}
	default:
		return NormalizedVolumeMountSpec{}, &ValidationError{Path: path + ".type", Message: fmt.Sprintf("volume mount type %q is not supported", mountType)}
	}
	return NormalizedVolumeMountSpec{
		Type:     mountType,
		Source:   source,
		Target:   filepath.Clean(target),
		ReadOnly: value.ReadOnly,
	}, nil
}

func inferVolumeMountType(source string, projectVolumes map[string]NormalizedVolumeSpec) string {
	if _, ok := projectVolumes[source]; ok {
		return "volume"
	}
	if filepath.IsAbs(source) || strings.HasPrefix(source, ".") {
		return "bind"
	}
	return "volume"
}

func parseVolumeMountShortSyntax(raw string) (VolumeMountSpec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return VolumeMountSpec{}, fmt.Errorf("volume short syntax is required")
	}
	parts := strings.Split(raw, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return VolumeMountSpec{}, fmt.Errorf("volume short syntax must be source:target[:ro]")
	}
	source := strings.TrimSpace(parts[0])
	target := strings.TrimSpace(parts[1])
	if source == "" || target == "" {
		return VolumeMountSpec{}, fmt.Errorf("volume short syntax requires source and target")
	}
	readOnly := false
	if len(parts) == 3 {
		mode := strings.ToLower(strings.TrimSpace(parts[2]))
		switch mode {
		case "ro", "readonly":
			readOnly = true
		case "rw", "":
		default:
			return VolumeMountSpec{}, fmt.Errorf("unsupported volume short syntax mode %q", parts[2])
		}
	}
	return VolumeMountSpec{Source: source, Target: target, ReadOnly: readOnly}, nil
}

func normalizeBuildSpec(path string, build *BuildSpec) (*NormalizedBuildSpec, error) {
	if build == nil {
		return nil, nil
	}
	contextDir := strings.TrimSpace(build.Context)
	if contextDir == "" {
		contextDir = "."
	}
	dockerfile := strings.TrimSpace(build.Dockerfile)
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	platforms := normalizeStringList(build.Platforms)
	if len(platforms) > 1 {
		return nil, &ValidationError{Path: path + ".platforms", Message: "multiple build platforms are not supported yet"}
	}
	args := make(map[string]string, len(build.Args))
	for key, value := range build.Args {
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, &ValidationError{Path: path + ".args", Message: "build arg name is required"}
		}
		args[key] = value
	}
	if len(args) == 0 {
		args = nil
	}
	return &NormalizedBuildSpec{
		Context:    contextDir,
		Dockerfile: dockerfile,
		Target:     strings.TrimSpace(build.Target),
		Args:       args,
		Platforms:  platforms,
		Tags:       normalizeStringList(build.Tags),
		NoCache:    build.NoCache,
		Pull:       build.Pull,
	}, nil
}

func normalizeJupyterSpec(path string, jupyter *JupyterSpec) (*JupyterSpec, error) {
	if jupyter == nil {
		return nil, nil
	}
	normalized := *jupyter
	if normalized.GuestPort < 0 || normalized.GuestPort > 65535 {
		return nil, &ValidationError{Path: path + ".guest_port", Message: "guest_port must be 0 or a valid TCP port between 1 and 65535"}
	}
	if !normalized.Enabled && normalized.GuestPort == 0 {
		return nil, nil
	}
	return &normalized, nil
}

func normalizeStringList(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	normalized := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		normalized = append(normalized, value)
	}
	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

// ValidateRuntimeDriver reports the first constraint the agent's normalized
// declaration violates for the effective runtime driver. Normalization cannot
// apply these checks when the agent omits its driver, because the effective
// driver then comes from the deployment. A Kubernetes runtime returns nil:
// Kubernetes restrictions (bind mounts, retained runtimes) are deployment
// policy, not compose schema constraints.
func (n NormalizedAgentSpec) ValidateRuntimeDriver(driver string) *ValidationError {
	return n.validateRuntimeDriver(driver, "policy")
}

// validateRuntimeDriver is ValidateRuntimeDriver with the declared policy key
// kept for error paths, so an explicit driver's errors point at the legacy
// `sandbox` spelling when that is what the agent declared.
func (n NormalizedAgentSpec) validateRuntimeDriver(driver, policyKey string) *ValidationError {
	driver = strings.ToLower(strings.TrimSpace(driver))
	if driver == DriverK8s {
		return nil
	}
	path := joinPath("agents", n.Name)
	if n.Workspace != nil && n.Workspace.Mode == domain.WorkspaceModeMount && driver != DriverDocker {
		return &ValidationError{Path: path + ".workspace.mode", Message: "workspace mount mode is only supported by the docker driver"}
	}
	policy := n.PolicyBlock()
	if policy == nil {
		return nil
	}
	return validateSandboxResourcesForDriver(path+"."+policyKey+".resources", driver, policy.Resources)
}

func normalizeDriverSpec(path string, driver *DriverSpec) (*NormalizedDriverSpec, error) {
	if driver == nil {
		return nil, nil
	}
	// K8s is a deployment mode, not an agent driver. DriverSpec.K8s and
	// K8sDriverSpec remain as parse-only tombstones so the stable YAML contract
	// keeps accepting the key and reports a migration message instead of an
	// unknown-field parse error.
	if driver.K8s != nil {
		return nil, &ValidationError{
			Path:    path + ".k8s",
			Message: fmt.Sprintf("k8s is a deployment mode, not an agent driver; remove %s and set DEPLOYMENT_MODE=k8s to run on Kubernetes", path),
		}
	}

	enabled := make([]string, 0, 4)
	if driver.Boxlite != nil {
		enabled = append(enabled, DriverBoxlite)
	}
	if driver.Docker != nil {
		enabled = append(enabled, DriverDocker)
	}
	if driver.Microsandbox != nil {
		enabled = append(enabled, DriverMicrosandbox)
	}
	if driver.Firecracker != nil {
		enabled = append(enabled, DriverFirecracker)
	}
	if len(enabled) == 0 {
		return nil, &ValidationError{Path: path, Message: "driver requires exactly one runtime"}
	}
	if len(enabled) > 1 {
		return nil, &ValidationError{Path: path, Message: fmt.Sprintf("driver requires exactly one runtime, got %s", strings.Join(enabled, ", "))}
	}
	if enabled[0] == DriverFirecracker {
		return nil, &ValidationError{Path: path + ".firecracker", Message: "unsupported runtime driver firecracker"}
	}

	normalized := &NormalizedDriverSpec{Name: enabled[0]}
	switch enabled[0] {
	case DriverBoxlite:
		normalized.Boxlite = cloneBoxliteDriverSpec(driver.Boxlite)
	case DriverDocker:
		normalized.Docker = cloneDockerDriverSpec(driver.Docker)
	case DriverMicrosandbox:
		normalized.Microsandbox = cloneMicrosandboxDriverSpec(driver.Microsandbox)
	}
	return normalized, nil
}

func normalizeSchedulerSpec(path string, scheduler *SchedulerSpec, options NormalizeOptions) (*NormalizedSchedulerSpec, error) {
	if scheduler == nil {
		return nil, nil
	}

	enabled := true
	if scheduler.Enabled != nil {
		enabled = *scheduler.Enabled
	}
	script := strings.TrimSpace(scheduler.Script.Inline)
	scriptSource := scheduler.Script.Source.Normalized()
	if scheduler.Script.Inline != "" && scriptSource.HasContent() {
		return nil, &ValidationError{Path: path + ".script", Message: "script must use exactly one of inline content or a provider"}
	}
	if scriptSource.HasContent() {
		var err error
		scriptSource, err = normalizeSchedulerScriptSource(path+".script", scriptSource, options)
		if err != nil {
			return nil, err
		}
	}
	if (script != "" || scriptSource.HasContent()) && len(scheduler.Triggers) > 0 {
		return nil, &ValidationError{Path: path, Message: "scheduler script and triggers are mutually exclusive"}
	}
	sandboxPolicy, err := normalizeSandboxPolicy(path+".sandbox_policy", scheduler.SandboxPolicy, "new")
	if err != nil {
		return nil, err
	}
	concurrencyPolicy, err := normalizeSchedulerConcurrencyPolicy(path+".concurrency_policy", scheduler.ConcurrencyPolicy)
	if err != nil {
		return nil, err
	}
	runTimeout := strings.TrimSpace(scheduler.RunTimeout)
	if runTimeout != "" {
		if err := validatePositiveDuration(path+".run_timeout", runTimeout); err != nil {
			return nil, err
		}
	}
	normalized := &NormalizedSchedulerSpec{
		Enabled:           enabled,
		SandboxPolicy:     sandboxPolicy,
		ConcurrencyPolicy: concurrencyPolicy,
		RunTimeout:        runTimeout,
		DisplayName:       strings.TrimSpace(scheduler.DisplayName),
		Description:       strings.TrimSpace(scheduler.Description),
		Model:             strings.TrimSpace(scheduler.Model),
		Script:            script,
	}
	if scriptSource.HasContent() {
		if !options.ResolveScriptURLs {
			normalized.scriptSource = &scriptSource
		} else {
			resolver := options.ScriptSourceResolver
			if resolver == nil {
				resolver = NewDefaultScriptSourceResolver(options.Env)
			}
			ctx := options.Context
			if ctx == nil {
				ctx = context.Background()
			}
			content, err := resolver.Resolve(ctx, scriptSource)
			if err != nil {
				return nil, &ValidationError{Path: path + ".script", Message: err.Error()}
			}
			if !utf8.Valid(content) {
				return nil, &ValidationError{Path: path + ".script", Message: "script content must be valid UTF-8"}
			}
			text := strings.TrimPrefix(string(content), "\ufeff")
			normalized.Script = strings.TrimSpace(text)
			if normalized.Script == "" {
				return nil, &ValidationError{Path: path + ".script", Message: "script content is empty"}
			}
		}
	}
	seenTriggerNames := make(map[string]struct{}, len(scheduler.Triggers))
	for i, trigger := range scheduler.Triggers {
		triggerPath := fmt.Sprintf("%s.triggers[%d]", path, i)
		normalizedTrigger, err := normalizeTriggerSpec(triggerPath, trigger)
		if err != nil {
			return nil, err
		}
		if normalizedTrigger.Name != "" {
			if _, ok := seenTriggerNames[normalizedTrigger.Name]; ok {
				return nil, &ValidationError{Path: triggerPath + ".name", Message: fmt.Sprintf("duplicate scheduler trigger name %q", normalizedTrigger.Name)}
			}
			seenTriggerNames[normalizedTrigger.Name] = struct{}{}
		}
		normalized.Triggers = append(normalized.Triggers, normalizedTrigger)
	}
	return normalized, nil
}

func normalizeSchedulerScriptSource(path string, source sources.Source, options NormalizeOptions) (sources.Source, error) {
	if err := validateSourceSecrets(path, source); err != nil {
		return sources.Source{}, err
	}
	if source.Format != "" {
		return sources.Source{}, &ValidationError{Path: path + ".format", Message: "scheduler script does not support format"}
	}
	switch source.Provider {
	case sources.ProviderFile:
		if source.Path == "" {
			return sources.Source{}, &ValidationError{Path: path + ".path", Message: "file script path is required"}
		}
		if source.URL != "" || source.Ref != "" || source.HasAuthentication() {
			return sources.Source{}, &ValidationError{Path: path, Message: "file script only supports path"}
		}
		location, err := normalizeScriptSourceURL(source.Path, options)
		if err != nil {
			return sources.Source{}, &ValidationError{Path: path + ".path", Message: err.Error()}
		}
		parsed, _ := url.Parse(location)
		if parsed.Scheme != "" && parsed.Scheme != "file" {
			return sources.Source{}, &ValidationError{Path: path + ".path", Message: "file script path must use a local path or file URL"}
		}
		source.Path = location
	case sources.ProviderHTTP:
		if source.URL == "" {
			return sources.Source{}, &ValidationError{Path: path + ".url", Message: "http script url is required"}
		}
		if source.Path != "" || source.Ref != "" {
			return sources.Source{}, &ValidationError{Path: path, Message: "http script only supports url and authentication"}
		}
		location, err := normalizeScriptSourceURL(source.URL, options)
		if err != nil {
			return sources.Source{}, &ValidationError{Path: path + ".url", Message: err.Error()}
		}
		parsed, _ := url.Parse(location)
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return sources.Source{}, &ValidationError{Path: path + ".url", Message: "http script url must use http or https"}
		}
		source.URL = location
	case sources.ProviderGit:
		if source.URL == "" {
			return sources.Source{}, &ValidationError{Path: path + ".url", Message: "git script url is required"}
		}
		if source.Path == "" {
			return sources.Source{}, &ValidationError{Path: path + ".path", Message: "git script path is required"}
		}
		clean := filepath.Clean(filepath.FromSlash(source.Path))
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return sources.Source{}, &ValidationError{Path: path + ".path", Message: "git script path must stay within the repository"}
		}
		source.Path = filepath.ToSlash(clean)
	default:
		return sources.Source{}, &ValidationError{Path: path + ".provider", Message: fmt.Sprintf("scheduler script provider %q is not supported", source.Provider)}
	}
	return source, nil
}

func normalizeTriggerSpec(path string, trigger TriggerSpec) (NormalizedTriggerSpec, error) {
	kinds := make([]string, 0, 4)
	if trigger.cronSet {
		kinds = append(kinds, "cron")
	}
	if trigger.intervalSet {
		kinds = append(kinds, "interval")
	}
	if trigger.timeoutSet {
		kinds = append(kinds, "timeout")
	}
	if trigger.eventSet {
		kinds = append(kinds, "event")
	}
	if len(kinds) == 0 {
		return NormalizedTriggerSpec{}, &ValidationError{Path: path, Message: "trigger requires exactly one kind"}
	}
	if len(kinds) > 1 {
		return NormalizedTriggerSpec{}, &ValidationError{Path: path, Message: fmt.Sprintf("trigger requires exactly one kind, got %s", strings.Join(kinds, ", "))}
	}

	normalized := NormalizedTriggerSpec{
		Name:   strings.TrimSpace(trigger.Name),
		Kind:   kinds[0],
		Prompt: trigger.Prompt,
	}
	var err error
	normalized.SandboxPolicy, err = normalizeSandboxPolicy(path+".sandbox_policy", trigger.SandboxPolicy, "")
	if err != nil {
		return NormalizedTriggerSpec{}, err
	}
	switch kinds[0] {
	case "cron":
		normalized.Cron = strings.TrimSpace(trigger.Cron)
		if normalized.Cron == "" {
			return NormalizedTriggerSpec{}, &ValidationError{Path: path + ".cron", Message: "cron expression is required"}
		}
		if _, err := composeCronParser.Parse(normalized.Cron); err != nil {
			return NormalizedTriggerSpec{}, &ValidationError{Path: path + ".cron", Message: fmt.Sprintf("invalid cron expression: %v", err)}
		}
		normalized.Timezone = strings.TrimSpace(trigger.Timezone)
		if strings.EqualFold(normalized.Timezone, "local") {
			normalized.Timezone = "Local"
		}
		if normalized.Timezone != "" {
			if _, err := time.LoadLocation(normalized.Timezone); err != nil {
				return NormalizedTriggerSpec{}, &ValidationError{Path: path + ".timezone", Message: fmt.Sprintf("invalid timezone: %v", err)}
			}
		}
	case "interval":
		if strings.TrimSpace(trigger.Timezone) != "" {
			return NormalizedTriggerSpec{}, &ValidationError{Path: path + ".timezone", Message: "timezone is only supported for cron triggers"}
		}
		normalized.Interval = strings.TrimSpace(trigger.Interval)
		if err := validatePositiveDuration(path+".interval", normalized.Interval); err != nil {
			return NormalizedTriggerSpec{}, err
		}
	case "timeout":
		if strings.TrimSpace(trigger.Timezone) != "" {
			return NormalizedTriggerSpec{}, &ValidationError{Path: path + ".timezone", Message: "timezone is only supported for cron triggers"}
		}
		normalized.Timeout = strings.TrimSpace(trigger.Timeout)
		if err := validatePositiveDuration(path+".timeout", normalized.Timeout); err != nil {
			return NormalizedTriggerSpec{}, err
		}
	case "event":
		if strings.TrimSpace(trigger.Timezone) != "" {
			return NormalizedTriggerSpec{}, &ValidationError{Path: path + ".timezone", Message: "timezone is only supported for cron triggers"}
		}
		if trigger.Event == nil {
			return NormalizedTriggerSpec{}, &ValidationError{Path: path + ".event.topic", Message: "event trigger topic is required"}
		}
		topic := strings.TrimSpace(trigger.Event.Topic)
		if topic == "" {
			return NormalizedTriggerSpec{}, &ValidationError{Path: path + ".event.topic", Message: "event trigger topic is required"}
		}
		normalized.Event = &EventTriggerSpec{Topic: topic}
		if trigger.IncludeEvent != nil && !*trigger.IncludeEvent {
			normalized.IncludeEvent = trigger.IncludeEvent
		}
	}
	if trigger.IncludeEvent != nil && normalized.Kind != "event" {
		return NormalizedTriggerSpec{}, &ValidationError{Path: path + ".include_event", Message: "include_event is only supported for event triggers"}
	}
	// A declarative trigger compiles to scheduler.agent(prompt), so the script
	// API's non-empty prompt requirement applies to it too. An omitted prompt
	// used to be filled with "Run agent <name>." - a caller-facing sentence the
	// model then had to interpret as a task. Refuse the declaration instead, so
	// the failure is reported here rather than as a run that starts an agent
	// with no task.
	if strings.TrimSpace(trigger.Prompt) == "" {
		return NormalizedTriggerSpec{}, &ValidationError{Path: path + ".prompt", Message: "trigger prompt is required; the trigger compiles to scheduler.agent, which rejects an empty prompt"}
	}

	return normalized, nil
}

func normalizeSandboxPolicy(path string, value *string, fallback string) (string, error) {
	if value == nil {
		return fallback, nil
	}
	policy := strings.ToLower(strings.TrimSpace(*value))
	switch policy {
	case "sticky", "new":
		return policy, nil
	default:
		return "", &ValidationError{Path: path, Message: fmt.Sprintf("sandbox_policy must be sticky or new, got %q", policy)}
	}
}

func normalizeSchedulerConcurrencyPolicy(path string, value *string) (string, error) {
	if value == nil {
		return "skip", nil
	}
	policy := strings.ToLower(strings.TrimSpace(*value))
	switch policy {
	case "skip", "parallel":
		return policy, nil
	default:
		return "", &ValidationError{Path: path, Message: fmt.Sprintf("concurrency_policy must be skip or parallel, got %q", policy)}
	}
}

func validatePositiveDuration(path string, value string) error {
	duration, err := time.ParseDuration(value)
	if err != nil {
		return &ValidationError{Path: path, Message: fmt.Sprintf("invalid duration: %v", err)}
	}
	if duration <= 0 {
		return &ValidationError{Path: path, Message: "duration must be positive"}
	}
	return nil
}

func validateStableIdentifier(path string, value string, label string) error {
	if value == "" {
		return &ValidationError{Path: path, Message: label + " is required"}
	}
	if !stableIdentifierPattern.MatchString(value) {
		return &ValidationError{Path: path, Message: label + " must match " + stableIdentifierPattern.String()}
	}
	return nil
}

func validateProjectName(path, value string) error {
	if value == "" {
		return &ValidationError{Path: path, Message: "project name is required"}
	}
	if !IsProjectName(value) {
		return &ValidationError{Path: path, Message: "project name must match " + ProjectNamePattern}
	}
	return nil
}

func defaultProjectName(options NormalizeOptions) string {
	dir := strings.TrimSpace(options.ProjectDir)
	if dir == "" && strings.TrimSpace(options.ComposePath) != "" {
		composePath := strings.TrimSpace(options.ComposePath)
		if abs, err := filepath.Abs(composePath); err == nil {
			composePath = abs
		}
		dir = filepath.Dir(composePath)
	}
	if dir == "" {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	name := strings.ToLower(filepath.Base(filepath.Clean(dir)))
	name = invalidDefaultProjectNamePattern.ReplaceAllString(name, "")
	return strings.TrimLeft(name, "-_")
}

// normalizeEnvVarMap interpolates and validates one map of environment values.
//
// A value that is still the redaction placeholder after interpolation is
// rejected. The placeholder is reserved: every view the daemon returns hides a
// credential behind it, and a client that feeds such a view back must have the
// value restored before normalization (restoreEnvSecrets does that for
// PatchProject). Reaching normalization with the placeholder means either the
// client tried to apply a redacted view or wrote the placeholder by hand, and
// persisting it would replace a real credential with eight asterisks. OctoBus
// tokens already fail this way; environment values must not be an exception.
func normalizeEnvVarMap(path string, values map[string]EnvVarSpec, options NormalizeOptions) (map[string]EnvVarSpec, error) {
	if len(values) == 0 {
		return nil, nil
	}
	normalized := make(map[string]EnvVarSpec, len(values))
	for key, value := range values {
		itemPath := joinPath(path, key) + ".value"
		interpolated, err := interpolateEnvValue(itemPath, value.Value, options)
		if err != nil {
			return nil, err
		}
		if interpolated == redactedEnvValue {
			return nil, &ValidationError{
				Path:    itemPath,
				Message: "redacted value placeholder cannot be used as an environment value",
			}
		}
		value.Value = interpolated
		normalized[key] = value
	}
	return normalized, nil
}

func interpolateEnvValue(path string, value string, options NormalizeOptions) (string, error) {
	matches := envReferencePattern.FindAllStringSubmatchIndex(value, -1)
	if len(matches) == 0 {
		return value, nil
	}
	var b strings.Builder
	b.Grow(len(value))
	last := 0
	for _, match := range matches {
		b.WriteString(value[last:match[0]])
		name := value[match[2]:match[3]]
		envValue, ok := lookupInterpolationEnv(name, options)
		if !ok {
			return "", &ValidationError{Path: path, Message: fmt.Sprintf("environment variable %s is required", name)}
		}
		b.WriteString(envValue)
		last = match[1]
	}
	b.WriteString(value[last:])
	return b.String(), nil
}

// interpolateEnvValueLoose resolves environment references like
// interpolateEnvValue, but leaves a reference unresolved when its variable is
// missing from the environment instead of failing. It is used for source
// credential fields where a reference may be intentionally resolved later at
// clone time, and where persisted legacy data may still contain references.
func interpolateEnvValueLoose(path string, value string, options NormalizeOptions) (string, error) {
	matches := envReferencePattern.FindAllStringSubmatchIndex(value, -1)
	if len(matches) == 0 {
		return value, nil
	}
	var b strings.Builder
	b.Grow(len(value))
	last := 0
	for _, match := range matches {
		b.WriteString(value[last:match[0]])
		name := value[match[2]:match[3]]
		envValue, ok := lookupInterpolationEnv(name, options)
		if ok {
			b.WriteString(envValue)
		} else {
			b.WriteString(value[match[0]:match[1]])
		}
		last = match[1]
	}
	b.WriteString(value[last:])
	return b.String(), nil
}

func lookupInterpolationEnv(name string, options NormalizeOptions) (string, bool) {
	if options.Env != nil {
		value, ok := options.Env[name]
		return value, ok
	}
	return os.LookupEnv(name)
}

func cloneWorkspaceSpec(value *WorkspaceSpec) *WorkspaceSpec {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.Name = strings.TrimSpace(cloned.Name)
	cloned.Mode = strings.TrimSpace(cloned.Mode)
	applyWorkspaceSource(&cloned, workspaceSource(cloned))
	cloned.Target = strings.TrimSpace(cloned.Target)
	return &cloned
}

func cloneBoxliteDriverSpec(value *BoxliteDriverSpec) *BoxliteDriverSpec {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.Kernel = strings.TrimSpace(cloned.Kernel)
	cloned.Rootfs = strings.TrimSpace(cloned.Rootfs)
	return &cloned
}

func cloneDockerDriverSpec(value *DockerDriverSpec) *DockerDriverSpec {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.Host = strings.TrimSpace(cloned.Host)
	return &cloned
}

func cloneK8sDriverSpec(value *K8sDriverSpec) *K8sDriverSpec {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.Context = strings.TrimSpace(cloned.Context)
	cloned.Namespace = strings.TrimSpace(cloned.Namespace)
	return &cloned
}

func cloneMicrosandboxDriverSpec(value *MicrosandboxDriverSpec) *MicrosandboxDriverSpec {
	if value == nil {
		return nil
	}
	cloned := *value
	cloned.Profile = strings.TrimSpace(cloned.Profile)
	return &cloned
}
