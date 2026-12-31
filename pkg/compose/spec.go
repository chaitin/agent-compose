package compose

import (
	"fmt"
	"os"
	"strings"

	"github.com/chaitin/agent-compose/pkg/sources"

	"gopkg.in/yaml.v3"
)

type ProjectSpec struct {
	Name           string                       `yaml:"name,omitempty" json:"name,omitempty"`
	EnvFiles       EnvFileSpec                  `yaml:"env_file,omitempty" json:"env_file,omitempty"`
	Variables      map[string]EnvVarSpec        `yaml:"variables,omitempty" json:"variables,omitempty"`
	Workspaces     map[string]WorkspaceSpec     `yaml:"workspaces,omitempty" json:"workspaces,omitempty"`
	MCPServers     map[string]MCPServerSpec     `yaml:"mcp_servers,omitempty" json:"mcp_servers,omitempty"`
	OctoBusServers map[string]OctoBusServerSpec `yaml:"octobus_servers,omitempty" json:"octobus_servers,omitempty"`
	Volumes        map[string]VolumeSpec        `yaml:"volumes,omitempty" json:"volumes,omitempty"`
	// Policies is the project's policy library. An agent selects one by name
	// instead of repeating the block, the same way `mcp_servers` and
	// `workspaces` entries are reused.
	Policies map[string]SandboxSpec `yaml:"policies,omitempty" json:"policies,omitempty"`
	Agents   map[string]AgentSpec   `yaml:"agents,omitempty" json:"agents,omitempty"`
}

type OctoBusServerSpec struct {
	URL   string `yaml:"url,omitempty" json:"url,omitempty"`
	Token string `yaml:"token,omitempty" json:"token,omitempty"`
}

// EnvFileSpec lists dotenv files used while loading a project configuration.
// The scalar form is shorthand for a single-item list.
type EnvFileSpec []string

func (s *EnvFileSpec) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		var path string
		if err := value.Decode(&path); err != nil {
			return err
		}
		*s = EnvFileSpec{path}
		return nil
	}
	if value.Kind != yaml.SequenceNode {
		return fmt.Errorf("env_file must be a string or list of strings")
	}
	var paths []string
	if err := value.Decode(&paths); err != nil {
		return err
	}
	*s = paths
	return nil
}

type AgentSpec struct {
	Enabled      *bool                 `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	DisplayName  string                `yaml:"display_name,omitempty" json:"display_name,omitempty"`
	Description  string                `yaml:"description,omitempty" json:"description,omitempty"`
	Provider     string                `yaml:"provider,omitempty" json:"provider,omitempty"`
	Model        string                `yaml:"model,omitempty" json:"model,omitempty"`
	Effort       string                `yaml:"effort,omitempty" json:"effort,omitempty"`
	SystemPrompt string                `yaml:"system_prompt,omitempty" json:"system_prompt,omitempty"`
	Image        string                `yaml:"image,omitempty" json:"image,omitempty"`
	Build        *BuildSpec            `yaml:"build,omitempty" json:"build,omitempty"`
	Driver       *DriverSpec           `yaml:"driver,omitempty" json:"driver,omitempty"`
	Env          map[string]EnvVarSpec `yaml:"env,omitempty" json:"env,omitempty"`
	MCPServers   AgentMCPEntriesSpec   `yaml:"mcp_servers,omitempty" json:"mcp_servers,omitempty"`
	CapsetIDs    []string              `yaml:"capset_ids,omitempty" json:"capset_ids,omitempty"`
	Skills       []SkillSpec           `yaml:"skills,omitempty" json:"skills,omitempty"`
	Volumes      []VolumeMountSpec     `yaml:"volumes,omitempty" json:"volumes,omitempty"`
	Workspace    *WorkspaceSpec        `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	// Policy groups the runtime policies this agent declares. `network` holds
	// the outbound network policy; later policies (files, and other runtime
	// behavior) belong in this same block, so one declaration states everything
	// the engine enforces for the agent's sandboxes.
	Policy *SandboxSpec `yaml:"policy,omitempty" json:"policy,omitempty"`
	// Sandbox is the deprecated spelling of Policy, kept so projects written
	// before the rename keep parsing. Declaring both in one agent is rejected
	// rather than silently resolved, because the two blocks could disagree.
	Sandbox   *SandboxSpec   `yaml:"sandbox,omitempty" json:"sandbox,omitempty"`
	Scheduler *SchedulerSpec `yaml:"scheduler,omitempty" json:"scheduler,omitempty"`
	Jupyter   *JupyterSpec   `yaml:"jupyter,omitempty" json:"jupyter,omitempty"`
}

// SandboxSpec is a policy block: the runtime policies one agent declares, or one
// entry of the project's `policies` library. The type keeps its historical name
// because the stable authoring contract
// (testdata/compat/contract-v2608.1.0.json) records it for the deprecated
// `sandbox` key.
// UnmarshalYAML lets an agent select a project policy by name or declare one
// inline. A scalar is the name of a `policies` entry; a mapping is a policy
// block, exactly like the project entry it could have referenced.
func (s *SandboxSpec) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var ref string
		if err := value.Decode(&ref); err != nil {
			return err
		}
		*s = SandboxSpec{Ref: ref}
		return nil
	case yaml.MappingNode:
		type alias SandboxSpec
		var decoded alias
		if err := value.Decode(&decoded); err != nil {
			return err
		}
		decoded.Ref = ""
		*s = SandboxSpec(decoded)
		return nil
	default:
		return fmt.Errorf("expected a policy name or mapping, got %s", nodeKindName(value.Kind))
	}
}

type SandboxSpec struct {
	// Ref names a project `policies` entry. It is set only when an agent declares
	// its policy as a scalar, the shape `mcp_servers` entries use for a project
	// server. A policy definition in `policies` itself cannot carry a reference.
	Ref                  string `yaml:"-" json:"-"`
	StoppedRuntimePolicy string `yaml:"stopped_runtime_policy,omitempty" json:"stopped_runtime_policy,omitempty"`
	// Network declares this agent's outbound network policy. A nil Network is
	// undeclared, and undeclared keeps the engine's existing behavior:
	// unrestricted outbound access. Default-deny is a policy that takes effect
	// only because this block was declared; it is not an engine default (D3).
	Network *SandboxNetworkSpec `yaml:"network,omitempty" json:"network,omitempty"`
	// Resources declares the CPU and memory ceiling of this agent's sandboxes.
	// A nil Resources is undeclared: microVM drivers keep the daemon-wide
	// SANDBOX_CPUS/SANDBOX_MEMORY_MIB sizing and Docker and Kubernetes apply no
	// limit, exactly as before the block existed. A declared block is a hard
	// requirement: a sandbox whose driver cannot apply it is refused, never
	// started unconstrained.
	Resources *SandboxResourcesSpec `yaml:"resources,omitempty" json:"resources,omitempty"`
}

// SandboxNetworkSpec declares the outbound network policy for one agent's
// sandboxes. Declaring the block is what makes the policy exist; omitting it
// leaves outbound access exactly as it is today.
type SandboxNetworkSpec struct {
	// Default selects the mode and the action for traffic no entry matches. It
	// is "allow-all" (the value an omitted default normalizes to) or "deny-all".
	//
	// "deny-all" is allowlist mode: only an Allow entry can permit a destination.
	// "allow-all" is denylist mode: every destination is permitted unless a Deny
	// entry refuses it. A Deny entry wins over an Allow entry in either mode, so
	// allowlist mode can carve exceptions out of a broad allowance.
	Default string                    `yaml:"default,omitempty" json:"default,omitempty"`
	Allow   []SandboxNetworkAllowSpec `yaml:"allow,omitempty" json:"allow,omitempty"`
	Deny    []SandboxNetworkDenySpec  `yaml:"deny,omitempty" json:"deny,omitempty"`
}

// SandboxNetworkAllowSpec is one declared allowance. Host may be a host name,
// a label-wise pattern whose labels are separated by ".", an IP literal, or a
// CIDR range; "*" matches exactly one label in a pattern.
type SandboxNetworkAllowSpec struct {
	Host string `yaml:"host,omitempty" json:"host,omitempty"`
	// Port and Ports are alternatives: exactly one destination port, or a list
	// of ports that normalization expands into one canonical entry per port.
	// Specifying both is rejected so the declaration has no ambiguous meaning.
	Port  int   `yaml:"port,omitempty" json:"port,omitempty"`
	Ports []int `yaml:"ports,omitempty" json:"ports,omitempty"`
	// Transport is the L4 transport this allowance covers: "tcp" (the omitted
	// default), "udp", or "any". UDP and any entries are L4-only: methods,
	// paths, and inject_headers require TCP.
	Transport string `yaml:"transport,omitempty" json:"transport,omitempty"`
	// AllowedIPs optionally restricts which addresses Host may resolve to. Each
	// entry is an IP address or a CIDR range; a name that resolves outside them
	// is not covered by this allowance, so a name the declaration trusts cannot
	// be pointed at an address it does not.
	AllowedIPs []string `yaml:"allowed_ips,omitempty" json:"allowed_ips,omitempty"`
	// Binaries optionally scopes the allowance to processes whose executable
	// is one of these absolute paths. An unknown executable never satisfies a
	// binary-scoped allowance, so the declaration fails closed for traffic the
	// engine cannot attribute.
	Binaries []string `yaml:"binaries,omitempty" json:"binaries,omitempty"`
	// Methods optionally narrows the allowance to the HTTP methods listed. It
	// requires L7 inspection: a plain HTTP request is inspected by the forward
	// proxy, and an HTTPS request needs TLS interception (EGRESS_L7_TLS_MITM).
	// Omitted (with an empty Paths) keeps the destination-only behavior.
	Methods []string `yaml:"methods,omitempty" json:"methods,omitempty"`
	// Paths optionally narrows the allowance to these request paths. Each entry
	// is an exact path or a prefix ending in "*" (for example "/v1/*"). Queries
	// are not matched. Omitted permits every path.
	Paths []string `yaml:"paths,omitempty" json:"paths,omitempty"`
	// InjectHeaders adds header templates to allowed HTTP requests. Values must
	// reference environment variables with ${NAME}; the daemon resolves them
	// and the guest never sees the value. Injection requires methods or paths
	// so the proxy can inspect the request.
	InjectHeaders map[string]string `yaml:"inject_headers,omitempty" json:"inject_headers,omitempty"`
	// Enforcement selects how a matched allowance is applied. "enforce" is the
	// default and the behavior an omitted field keeps; "audit" records the
	// match and allows the request without enforcing it.
	// A denial has no enforcement field: a refusal always refuses.
	Enforcement string `yaml:"enforcement,omitempty" json:"enforcement,omitempty"`
}

// SandboxNetworkDenySpec is one declared refusal. It has the same destination
// shape as an allowance but no AllowedIPs or Enforcement field: a denial refuses
// the destination, and constraining it to selected addresses would turn a deny
// entry into something the declaration cannot express unambiguously, while an
// audit-only refusal would not refuse.
type SandboxNetworkDenySpec struct {
	Host string `yaml:"host,omitempty" json:"host,omitempty"`
	// Port and Ports are alternatives, as on an allowance; normalization
	// expands each listed port into its own canonical denial.
	Port  int   `yaml:"port,omitempty" json:"port,omitempty"`
	Ports []int `yaml:"ports,omitempty" json:"ports,omitempty"`
	// Transport is the L4 transport this denial covers: "tcp" (the omitted
	// default), "udp", or "any".
	Transport string `yaml:"transport,omitempty" json:"transport,omitempty"`
	// Binaries optionally scopes the denial to processes whose executable is
	// one of these absolute paths. An unknown executable is still refused by a
	// binary-scoped denial, so dropping the attribution cannot bypass it.
	Binaries []string `yaml:"binaries,omitempty" json:"binaries,omitempty"`
}

type AgentMCPEntriesSpec []AgentMCPEntrySpec

type AgentMCPEntrySpec struct {
	Ref       string                `yaml:"-" json:"-"`
	Name      string                `yaml:"name,omitempty" json:"name,omitempty"`
	Type      string                `yaml:"type,omitempty" json:"type,omitempty"`
	Transport string                `yaml:"transport,omitempty" json:"transport,omitempty"`
	Command   string                `yaml:"command,omitempty" json:"command,omitempty"`
	Args      []string              `yaml:"args,omitempty" json:"args,omitempty"`
	Env       map[string]EnvVarSpec `yaml:"env,omitempty" json:"env,omitempty"`
	URL       string                `yaml:"url,omitempty" json:"url,omitempty"`
	Headers   map[string]EnvVarSpec `yaml:"headers,omitempty" json:"headers,omitempty"`
}

type MCPServerSpec struct {
	Type      string                `yaml:"type,omitempty" json:"type,omitempty"`
	Transport string                `yaml:"transport,omitempty" json:"transport,omitempty"`
	Command   string                `yaml:"command,omitempty" json:"command,omitempty"`
	Args      []string              `yaml:"args,omitempty" json:"args,omitempty"`
	Env       map[string]EnvVarSpec `yaml:"env,omitempty" json:"env,omitempty"`
	URL       string                `yaml:"url,omitempty" json:"url,omitempty"`
	Headers   map[string]EnvVarSpec `yaml:"headers,omitempty" json:"headers,omitempty"`
}

type BuildSpec struct {
	Context    string            `yaml:"context,omitempty" json:"context,omitempty"`
	Dockerfile string            `yaml:"dockerfile,omitempty" json:"dockerfile,omitempty"`
	Target     string            `yaml:"target,omitempty" json:"target,omitempty"`
	Args       map[string]string `yaml:"args,omitempty" json:"args,omitempty"`
	Platforms  []string          `yaml:"platforms,omitempty" json:"platforms,omitempty"`
	Tags       []string          `yaml:"tags,omitempty" json:"tags,omitempty"`
	NoCache    bool              `yaml:"no_cache,omitempty" json:"no_cache,omitempty"`
	Pull       bool              `yaml:"pull,omitempty" json:"pull,omitempty"`
}

type JupyterSpec struct {
	Enabled   bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	GuestPort int  `yaml:"guest_port,omitempty" json:"guest_port,omitempty"`
}

type VolumeSpec struct {
	Name     string            `yaml:"name,omitempty" json:"name,omitempty"`
	Driver   string            `yaml:"driver,omitempty" json:"driver,omitempty"`
	External bool              `yaml:"external,omitempty" json:"external,omitempty"`
	Labels   map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
	Options  map[string]string `yaml:"options,omitempty" json:"options,omitempty"`
}

type VolumeMountSpec struct {
	Type     string `yaml:"type,omitempty" json:"type,omitempty"`
	Source   string `yaml:"source,omitempty" json:"source,omitempty"`
	Target   string `yaml:"target,omitempty" json:"target,omitempty"`
	ReadOnly bool   `yaml:"read_only,omitempty" json:"read_only,omitempty"`
}

type SkillSpec struct {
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

type SchedulerSpec struct {
	Enabled           *bool         `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	SandboxPolicy     *string       `yaml:"sandbox_policy,omitempty" json:"sandbox_policy,omitempty"`
	ConcurrencyPolicy *string       `yaml:"concurrency_policy,omitempty" json:"concurrency_policy,omitempty"`
	RunTimeout        string        `yaml:"run_timeout,omitempty" json:"run_timeout,omitempty"`
	DisplayName       string        `yaml:"display_name,omitempty" json:"display_name,omitempty"`
	Description       string        `yaml:"description,omitempty" json:"description,omitempty"`
	Model             string        `yaml:"model,omitempty" json:"model,omitempty"`
	Triggers          []TriggerSpec `yaml:"triggers,omitempty" json:"triggers,omitempty"`
	Script            ScriptSource  `yaml:"script,omitempty" json:"script,omitempty"`
}

// ScriptSource is the authoring shape accepted by scheduler.script. Inline is
// populated for the scalar form and Source for a flat provider mapping. The
// two forms are mutually exclusive.
type ScriptSource struct {
	Inline string
	Source sources.Source
}

// IsZero reports whether neither authoring form is set.
func (s ScriptSource) IsZero() bool {
	return s.Inline == "" && !s.Source.HasContent()
}

func (s *ScriptSource) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var inline string
		if err := value.Decode(&inline); err != nil {
			return err
		}
		*s = ScriptSource{Inline: inline}
		return nil
	case yaml.MappingNode:
		var source sources.Source
		if err := value.Decode(&source); err != nil {
			return err
		}
		*s = ScriptSource{Source: source}
		return nil
	default:
		return fmt.Errorf("expected scalar or mapping, got %s", nodeKindName(value.Kind))
	}
}

func (s ScriptSource) MarshalYAML() (any, error) {
	if s.Source.HasContent() {
		return s.Source, nil
	}
	return s.Inline, nil
}

type TriggerSpec struct {
	Name          string            `yaml:"name,omitempty" json:"name,omitempty"`
	Cron          string            `yaml:"cron,omitempty" json:"cron,omitempty"`
	Timezone      string            `yaml:"timezone,omitempty" json:"timezone,omitempty"`
	Interval      string            `yaml:"interval,omitempty" json:"interval,omitempty"`
	Timeout       string            `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Event         *EventTriggerSpec `yaml:"event,omitempty" json:"event,omitempty"`
	Prompt        string            `yaml:"prompt,omitempty" json:"prompt,omitempty"`
	IncludeEvent  *bool             `yaml:"include_event,omitempty" json:"include_event,omitempty"`
	SandboxPolicy *string           `yaml:"sandbox_policy,omitempty" json:"sandbox_policy,omitempty"`

	cronSet     bool
	intervalSet bool
	timeoutSet  bool
	eventSet    bool
}

type EventTriggerSpec struct {
	Topic string `yaml:"topic,omitempty" json:"topic,omitempty"`
}

type WorkspaceSpec struct {
	Mode     string `yaml:"mode,omitempty" json:"mode,omitempty"`
	ReadOnly bool   `yaml:"read_only,omitempty" json:"read_only,omitempty"`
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

func (s WorkspaceSpec) ContentSource() sources.Source {
	return sources.Source{
		Provider: s.Provider,
		URL:      s.URL,
		Ref:      s.Ref,
		Path:     s.Path,
		Format:   s.Format,
		Username: s.Username,
		Password: s.Password,
		Token:    s.Token,
	}.Normalized()
}

type DriverSpec struct {
	Boxlite      *BoxliteDriverSpec      `yaml:"boxlite,omitempty" json:"boxlite,omitempty"`
	Docker       *DockerDriverSpec       `yaml:"docker,omitempty" json:"docker,omitempty"`
	Microsandbox *MicrosandboxDriverSpec `yaml:"microsandbox,omitempty" json:"microsandbox,omitempty"`
	Firecracker  *FirecrackerDriverSpec  `yaml:"firecracker,omitempty" json:"firecracker,omitempty"`
	// K8s is a parse-only tombstone: Kubernetes is a deployment mode selected
	// by DEPLOYMENT_MODE, not an agent driver. The key stays in the schema so
	// the stable YAML contract keeps accepting it and normalization can report
	// an actionable migration error instead of an unknown-field parse error.
	K8s *K8sDriverSpec `yaml:"k8s,omitempty" json:"k8s,omitempty"`
}

type BoxliteDriverSpec struct {
	Kernel string `yaml:"kernel,omitempty" json:"kernel,omitempty"`
	Rootfs string `yaml:"rootfs,omitempty" json:"rootfs,omitempty"`
}

type DockerDriverSpec struct {
	Host string `yaml:"host,omitempty" json:"host,omitempty"`
}

type MicrosandboxDriverSpec struct {
	Profile string `yaml:"profile,omitempty" json:"profile,omitempty"`
}

type FirecrackerDriverSpec struct {
	Kernel string `yaml:"kernel,omitempty" json:"kernel,omitempty"`
	Rootfs string `yaml:"rootfs,omitempty" json:"rootfs,omitempty"`
}

// K8sDriverSpec is a parse-only tombstone carried for the stable YAML contract
// and for reading historical persisted specs. Normalization rejects an agent's
// k8s driver; Kubernetes is a deployment mode. The fields are never read at
// runtime: the cluster and namespace come from the daemon's K8S_KUBECONFIG and
// K8S_NAMESPACE deployment configuration.
type K8sDriverSpec struct {
	Context   string `yaml:"context,omitempty" json:"context,omitempty"`
	Namespace string `yaml:"namespace,omitempty" json:"namespace,omitempty"`
}

type EnvVarSpec struct {
	Value  string `yaml:"value,omitempty" json:"value,omitempty"`
	Secret bool   `yaml:"secret,omitempty" json:"secret,omitempty"`
}

func (s *EnvVarSpec) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var raw string
		if err := value.Decode(&raw); err != nil {
			return err
		}
		s.Value = raw
		s.Secret = false
		return nil
	case yaml.MappingNode:
		type envVarSpec EnvVarSpec
		var decoded envVarSpec
		if err := value.Decode(&decoded); err != nil {
			return err
		}
		*s = EnvVarSpec(decoded)
		return nil
	default:
		return fmt.Errorf("expected scalar or mapping, got %s", nodeKindName(value.Kind))
	}
}

func (s *BuildSpec) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var contextDir string
		if err := value.Decode(&contextDir); err != nil {
			return err
		}
		s.Context = contextDir
		return nil
	case yaml.MappingNode:
		type buildSpec BuildSpec
		var decoded buildSpec
		if err := value.Decode(&decoded); err != nil {
			return err
		}
		*s = BuildSpec(decoded)
		return nil
	default:
		return fmt.Errorf("expected scalar or mapping, got %s", nodeKindName(value.Kind))
	}
}

func (s *VolumeMountSpec) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var raw string
		if err := value.Decode(&raw); err != nil {
			return err
		}
		parsed, err := parseVolumeMountShortSyntax(raw)
		if err != nil {
			return err
		}
		*s = parsed
		return nil
	case yaml.MappingNode:
		type volumeMountSpec VolumeMountSpec
		var decoded volumeMountSpec
		if err := value.Decode(&decoded); err != nil {
			return err
		}
		*s = VolumeMountSpec(decoded)
		return nil
	default:
		return fmt.Errorf("expected scalar or mapping, got %s", nodeKindName(value.Kind))
	}
}

func (s *TriggerSpec) UnmarshalYAML(value *yaml.Node) error {
	type triggerSpec TriggerSpec
	var decoded triggerSpec
	if err := value.Decode(&decoded); err != nil {
		return err
	}
	for i := 0; i < len(value.Content); i += 2 {
		switch value.Content[i].Value {
		case "cron":
			decoded.cronSet = true
		case "interval":
			decoded.intervalSet = true
		case "timeout":
			decoded.timeoutSet = true
		case "event":
			decoded.eventSet = true
		}
	}
	*s = TriggerSpec(decoded)
	return nil
}

func (s *AgentMCPEntrySpec) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var raw string
		if err := value.Decode(&raw); err != nil {
			return err
		}
		*s = AgentMCPEntrySpec{Ref: raw}
		return nil
	case yaml.MappingNode:
		type alias AgentMCPEntrySpec
		var decoded alias
		if err := value.Decode(&decoded); err != nil {
			return err
		}
		decoded.Ref = ""
		*s = AgentMCPEntrySpec(decoded)
		return nil
	default:
		return fmt.Errorf("expected scalar or mapping, got %s", nodeKindName(value.Kind))
	}
}

func (s *AgentMCPEntriesSpec) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode, yaml.MappingNode:
		var entry AgentMCPEntrySpec
		if err := value.Decode(&entry); err != nil {
			return err
		}
		*s = AgentMCPEntriesSpec{entry}
		return nil
	case yaml.SequenceNode:
		entries := make([]AgentMCPEntrySpec, 0, len(value.Content))
		for _, item := range value.Content {
			var entry AgentMCPEntrySpec
			if err := item.Decode(&entry); err != nil {
				return err
			}
			entries = append(entries, entry)
		}
		*s = AgentMCPEntriesSpec(entries)
		return nil
	default:
		return fmt.Errorf("expected scalar, mapping, or sequence, got %s", nodeKindName(value.Kind))
	}
}

type ParseError struct {
	Path    string
	Line    int
	Column  int
	Message string
}

func (e *ParseError) Error() string {
	var b strings.Builder
	b.WriteString("parse compose")
	if e.Path != "" {
		b.WriteString(" field ")
		b.WriteString(e.Path)
	}
	if e.Line > 0 {
		fmt.Fprintf(&b, " at line %d", e.Line)
		if e.Column > 0 {
			fmt.Fprintf(&b, ", column %d", e.Column)
		}
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	return b.String()
}

func Parse(data []byte) (*ProjectSpec, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, &ParseError{Message: err.Error()}
	}
	if len(document.Content) == 0 {
		return nil, &ParseError{Message: "empty document"}
	}

	root := document.Content[0]
	if err := validateProjectNode(root); err != nil {
		return nil, err
	}

	var spec ProjectSpec
	if err := root.Decode(&spec); err != nil {
		return nil, &ParseError{Message: err.Error()}
	}
	return &spec, nil
}

func ParseFile(path string) (*ProjectSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	spec, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return spec, nil
}

type nodeValidator func(node *yaml.Node, path string) error

func validateProjectNode(node *yaml.Node) error {
	return validateMapping(node, "", map[string]nodeValidator{
		"name":            validateScalar,
		"env_file":        validateScalarOrStringList,
		"variables":       validateEnvVarMap,
		"workspaces":      validateWorkspaceMap,
		"mcp_servers":     validateMCPMap,
		"octobus_servers": validateOctoBusMap,
		"volumes":         validateVolumeMap,
		"policies":        validatePolicyMap,
		"agents":          validateAgentMap,
	})
}

func validateOctoBusMap(node *yaml.Node, path string) error {
	return validateNamedMap(node, path, validateOctoBusServer)
}

func validateOctoBusServer(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"url":   validateScalar,
		"token": validateScalar,
	})
}

func validateScalarOrStringList(node *yaml.Node, path string) error {
	if node.Kind == yaml.ScalarNode {
		return validateScalar(node, path)
	}
	return validateStringList(node, path)
}

func validatePolicyMap(node *yaml.Node, path string) error {
	return validateNamedMap(node, path, validatePolicyDefinition)
}

// validatePolicyDefinition validates one entry of the project's `policies`
// library. A definition is always a block; only an agent may name one.
func validatePolicyDefinition(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"stopped_runtime_policy": validateScalar,
		"network":                validateSandboxNetwork,
		"resources":              validateSandboxResources,
	})
}

func validateSandboxResources(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"cpus":   validateScalar,
		"memory": validateScalar,
	})
}

// validatePolicyReferenceOrBlock validates an agent's policy declaration, which
// is either the name of a project policy or an inline block.
func validatePolicyReferenceOrBlock(node *yaml.Node, path string) error {
	if node.Kind != yaml.ScalarNode {
		return validatePolicyDefinition(node, path)
	}
	// A scalar is the name of a project policy. An empty one is a mistake rather
	// than "no policy": a project that declares the key means it, and silently
	// treating the name as absent would drop the declaration.
	if node.Tag == "!!null" || strings.TrimSpace(node.Value) == "" {
		return &ValidationError{Path: path, Message: "expected the name of a project policy or an inline mapping"}
	}
	return validateScalar(node, path)
}

func validateWorkspaceMap(node *yaml.Node, path string) error {
	return validateNamedMap(node, path, validateWorkspace)
}

func validateAgentMap(node *yaml.Node, path string) error {
	return validateNamedMap(node, path, validateAgent)
}

func validateAgent(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"enabled":       validateBool,
		"display_name":  validateScalar,
		"description":   validateScalar,
		"provider":      validateScalar,
		"model":         validateScalar,
		"effort":        validateScalar,
		"system_prompt": validateScalar,
		"image":         validateScalar,
		"build":         validateBuild,
		"driver":        validateDriver,
		"env":           validateEnvVarMap,
		"mcp_servers":   validateAgentMCPEntries,
		"capset_ids":    validateStringList,
		"skills":        validateSkillList,
		"volumes":       validateVolumeMountList,
		"workspace":     validateWorkspace,
		"policy":        validatePolicyReferenceOrBlock,
		"sandbox":       validatePolicyReferenceOrBlock,
		"scheduler":     validateScheduler,
		"jupyter":       validateJupyter,
	})
}

func validateSandboxNetwork(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"default": validateScalar,
		"allow":   validateSandboxNetworkAllowList,
		"deny":    validateSandboxNetworkDenyList,
	})
}

func validateSandboxNetworkAllowList(node *yaml.Node, path string) error {
	if err := requireKind(node, path, yaml.SequenceNode, "sequence"); err != nil {
		return err
	}
	for index, item := range node.Content {
		itemPath := fmt.Sprintf("%s[%d]", path, index)
		if err := validateMapping(item, itemPath, map[string]nodeValidator{
			"host":           validateScalar,
			"port":           validateInt,
			"ports":          validateIntSequence,
			"transport":      validateScalar,
			"allowed_ips":    validateStringList,
			"binaries":       validateStringList,
			"methods":        validateStringList,
			"paths":          validateStringList,
			"inject_headers": validateStringMap,
			"enforcement":    validateScalar,
		}); err != nil {
			return err
		}
	}
	return nil
}

func validateSandboxNetworkDenyList(node *yaml.Node, path string) error {
	if err := requireKind(node, path, yaml.SequenceNode, "sequence"); err != nil {
		return err
	}
	for index, item := range node.Content {
		itemPath := fmt.Sprintf("%s[%d]", path, index)
		if err := validateMapping(item, itemPath, map[string]nodeValidator{
			"host":      validateScalar,
			"port":      validateInt,
			"ports":     validateIntSequence,
			"transport": validateScalar,
			"binaries":  validateStringList,
		}); err != nil {
			return err
		}
	}
	return nil
}

func validateMCPMap(node *yaml.Node, path string) error {
	return validateNamedMap(node, path, validateMCPServer)
}

func validateMCPServer(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"type":      validateScalar,
		"transport": validateScalar,
		"command":   validateScalar,
		"args":      validateStringList,
		"env":       validateEnvVarMap,
		"url":       validateScalar,
		"headers":   validateEnvVarMap,
	})
}

func validateAgentMCPEntries(node *yaml.Node, path string) error {
	switch node.Kind {
	case yaml.ScalarNode:
		return validateScalar(node, path)
	case yaml.MappingNode:
		return validateAgentMCPEntry(node, path)
	case yaml.SequenceNode:
		for i, item := range node.Content {
			itemPath := fmt.Sprintf("%s[%d]", path, i)
			switch item.Kind {
			case yaml.ScalarNode:
				if err := validateScalar(item, itemPath); err != nil {
					return err
				}
			case yaml.MappingNode:
				if err := validateAgentMCPEntry(item, itemPath); err != nil {
					return err
				}
			default:
				return newParseError(item, itemPath, "expected scalar or mapping")
			}
		}
		return nil
	default:
		return newParseError(node, path, "expected scalar, mapping, or sequence")
	}
}

func validateAgentMCPEntry(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"name":      validateScalar,
		"type":      validateScalar,
		"transport": validateScalar,
		"command":   validateScalar,
		"args":      validateStringList,
		"env":       validateEnvVarMap,
		"url":       validateScalar,
		"headers":   validateEnvVarMap,
	})
}

func validateVolumeMap(node *yaml.Node, path string) error {
	return validateNamedMap(node, path, validateVolume)
}

func validateVolume(node *yaml.Node, path string) error {
	if node.Kind == yaml.ScalarNode && strings.TrimSpace(node.Value) == "" {
		return nil
	}
	return validateMapping(node, path, map[string]nodeValidator{
		"name":     validateScalar,
		"driver":   validateScalar,
		"external": validateBool,
		"labels":   validateStringMap,
		"options":  validateStringMap,
	})
}

func validateVolumeMountList(node *yaml.Node, path string) error {
	if err := requireKind(node, path, yaml.SequenceNode, "sequence"); err != nil {
		return err
	}
	for i, item := range node.Content {
		if err := validateVolumeMount(item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

// validateScalarOrMapping validates the shorthand-or-block shape several
// policy blocks share. validateShorthand checks the scalar form; fields the
// mapping form.
func validateScalarOrMapping(node *yaml.Node, path string, validateShorthand nodeValidator, fields map[string]nodeValidator) error {
	switch node.Kind {
	case yaml.ScalarNode:
		return validateShorthand(node, path)
	case yaml.MappingNode:
		return validateMapping(node, path, fields)
	default:
		return newParseError(node, path, "expected scalar or mapping")
	}
}

// validateAnyScalar accepts every scalar. It is the shorthand validator for
// blocks whose scalar form carries no content constraint.
func validateAnyScalar(*yaml.Node, string) error { return nil }

func validateVolumeMount(node *yaml.Node, path string) error {
	return validateScalarOrMapping(node, path, validateScalar, map[string]nodeValidator{
		"type":      validateScalar,
		"source":    validateScalar,
		"target":    validateScalar,
		"read_only": validateBool,
	})
}

func validateSkillList(node *yaml.Node, path string) error {
	if err := requireKind(node, path, yaml.SequenceNode, "sequence"); err != nil {
		return err
	}
	for i, item := range node.Content {
		if err := validateSkill(item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

func validateSkill(node *yaml.Node, path string) error {
	return validateMapping(node, path, sourceFieldValidators(map[string]nodeValidator{
		"name": validateScalar,
	}))
}

func validateBuild(node *yaml.Node, path string) error {
	return validateScalarOrMapping(node, path, validateScalar, map[string]nodeValidator{
		"context":    validateScalar,
		"dockerfile": validateScalar,
		"target":     validateScalar,
		"args":       validateBuildArgMap,
		"platforms":  validateStringList,
		"tags":       validateStringList,
		"no_cache":   validateBool,
		"pull":       validateBool,
	})
}

func validateBuildArgMap(node *yaml.Node, path string) error {
	return validateNamedMap(node, path, validateScalar)
}

func validateStringList(node *yaml.Node, path string) error {
	if err := requireKind(node, path, yaml.SequenceNode, "sequence"); err != nil {
		return err
	}
	for index, item := range node.Content {
		if err := validateScalar(item, fmt.Sprintf("%s[%d]", path, index)); err != nil {
			return err
		}
	}
	return nil
}

func validateScheduler(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"enabled":            validateBool,
		"sandbox_policy":     validateScalar,
		"concurrency_policy": validateScalar,
		"run_timeout":        validateScalar,
		"display_name":       validateScalar,
		"description":        validateScalar,
		"model":              validateScalar,
		"triggers":           validateTriggerList,
		"script":             validateScriptSource,
	})
}

func validateScriptSource(node *yaml.Node, path string) error {
	return validateScalarOrMapping(node, path, validateScalar, sourceFieldValidators(nil))
}

func validateJupyter(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"enabled":    validateBool,
		"guest_port": validateInt,
	})
}

func validateTriggerList(node *yaml.Node, path string) error {
	if err := requireKind(node, path, yaml.SequenceNode, "sequence"); err != nil {
		return err
	}
	for i, item := range node.Content {
		if err := validateTrigger(item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

func validateTrigger(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"name":           validateScalar,
		"cron":           validateScalar,
		"timezone":       validateScalar,
		"interval":       validateScalar,
		"timeout":        validateScalar,
		"event":          validateEventTrigger,
		"prompt":         validateScalar,
		"include_event":  validateBool,
		"sandbox_policy": validateScalar,
	})
}

func validateEventTrigger(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"topic": validateScalar,
	})
}

func validateWorkspace(node *yaml.Node, path string) error {
	return validateMapping(node, path, sourceFieldValidators(map[string]nodeValidator{
		"name":      validateScalar,
		"target":    validateScalar,
		"mode":      validateScalar,
		"read_only": validateBool,
	}))
}

func sourceFieldValidators(extra map[string]nodeValidator) map[string]nodeValidator {
	fields := map[string]nodeValidator{
		"provider": validateScalar,
		"url":      validateScalar,
		"ref":      validateScalar,
		"path":     validateScalar,
		"format":   validateScalar,
		"username": validateScalar,
		"password": validateScalar,
		"token":    validateScalar,
	}
	for name, validator := range extra {
		fields[name] = validator
	}
	return fields
}

func validateDriver(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"boxlite":      validateBoxliteDriver,
		"docker":       validateDockerDriver,
		"microsandbox": validateMicrosandboxDriver,
		"firecracker":  validateFirecrackerDriver,
		"k8s":          validateK8sDriver,
	})
}

func validateK8sDriver(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"context":   validateScalar,
		"namespace": validateScalar,
	})
}

func validateBoxliteDriver(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"kernel": validateScalar,
		"rootfs": validateScalar,
	})
}

func validateDockerDriver(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"host": validateScalar,
	})
}

func validateMicrosandboxDriver(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"profile": validateScalar,
	})
}

func validateFirecrackerDriver(node *yaml.Node, path string) error {
	return validateMapping(node, path, map[string]nodeValidator{
		"kernel": validateScalar,
		"rootfs": validateScalar,
	})
}

func validateEnvVarMap(node *yaml.Node, path string) error {
	return validateNamedMap(node, path, validateEnvVar)
}

func validateStringMap(node *yaml.Node, path string) error {
	return validateNamedMap(node, path, func(value *yaml.Node, valuePath string) error {
		return validateScalar(value, valuePath)
	})
}

func validateEnvVar(node *yaml.Node, path string) error {
	return validateScalarOrMapping(node, path, validateAnyScalar, map[string]nodeValidator{
		"value":  validateScalar,
		"secret": validateBool,
	})
}

func validateNamedMap(node *yaml.Node, path string, validateValue nodeValidator) error {
	if err := requireKind(node, path, yaml.MappingNode, "mapping"); err != nil {
		return err
	}
	seen := map[string]*yaml.Node{}
	for i := 0; i < len(node.Content); i += 2 {
		key := node.Content[i]
		value := node.Content[i+1]
		if err := validateScalar(key, path); err != nil {
			return err
		}
		if _, ok := seen[key.Value]; ok {
			return newParseError(key, joinPath(path, key.Value), "duplicate field")
		}
		seen[key.Value] = key
		if err := validateValue(value, joinPath(path, key.Value)); err != nil {
			return err
		}
	}
	return nil
}

func validateMapping(node *yaml.Node, path string, fields map[string]nodeValidator) error {
	if err := requireKind(node, path, yaml.MappingNode, "mapping"); err != nil {
		return err
	}
	seen := map[string]*yaml.Node{}
	for i := 0; i < len(node.Content); i += 2 {
		key := node.Content[i]
		value := node.Content[i+1]
		if err := validateScalar(key, path); err != nil {
			return err
		}
		fieldPath := joinPath(path, key.Value)
		if _, ok := seen[key.Value]; ok {
			return newParseError(key, fieldPath, "duplicate field")
		}
		seen[key.Value] = key
		validator, ok := fields[key.Value]
		if !ok {
			if key.Value == "protocol" && networkEntryPath(path) {
				return newParseError(key, fieldPath, `protocol was removed from network entries; remove this field and use transport to select tcp, udp, or any`)
			}
			return newParseError(key, fieldPath, "unknown field")
		}
		if err := validator(value, fieldPath); err != nil {
			return err
		}
	}
	return nil
}

func validateScalar(node *yaml.Node, path string) error {
	return requireKind(node, path, yaml.ScalarNode, "scalar")
}

func validateBool(node *yaml.Node, path string) error {
	if err := validateScalar(node, path); err != nil {
		return err
	}
	var value bool
	if err := node.Decode(&value); err != nil {
		return newParseError(node, path, "expected bool")
	}
	return nil
}

func validateInt(node *yaml.Node, path string) error {
	if err := validateScalar(node, path); err != nil {
		return err
	}
	var value int
	if err := node.Decode(&value); err != nil {
		return newParseError(node, path, "expected int")
	}
	return nil
}

func validateIntSequence(node *yaml.Node, path string) error {
	if err := requireKind(node, path, yaml.SequenceNode, "sequence"); err != nil {
		return err
	}
	for index, item := range node.Content {
		if err := validateInt(item, fmt.Sprintf("%s[%d]", path, index)); err != nil {
			return err
		}
	}
	return nil
}

func requireKind(node *yaml.Node, path string, want yaml.Kind, wantName string) error {
	if node.Kind != want {
		return newParseError(node, path, fmt.Sprintf("expected %s, got %s", wantName, nodeKindName(node.Kind)))
	}
	return nil
}

// networkEntryPath reports whether path is the parent of one allow or deny
// entry. It is intentionally narrow: only the removed protocol field gets the
// migration message, while every other unknown field keeps the strict generic
// error.
func networkEntryPath(path string) bool {
	return strings.Contains(path, ".network.allow[") || strings.Contains(path, ".network.deny[")
}

func newParseError(node *yaml.Node, path string, message string) error {
	return &ParseError{
		Path:    path,
		Line:    node.Line,
		Column:  node.Column,
		Message: message,
	}
}

func joinPath(parent string, child string) string {
	if parent == "" {
		return child
	}
	return parent + "." + child
}

func nodeKindName(kind yaml.Kind) string {
	switch kind {
	case yaml.DocumentNode:
		return "document"
	case yaml.SequenceNode:
		return "sequence"
	case yaml.MappingNode:
		return "mapping"
	case yaml.ScalarNode:
		return "scalar"
	case yaml.AliasNode:
		return "alias"
	default:
		return fmt.Sprintf("kind(%d)", kind)
	}
}
