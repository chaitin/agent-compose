package deployment

import (
	"fmt"
	"slices"
	"strings"

	"github.com/chaitin/agent-compose/pkg/compose"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sources"
)

// Problem describes one deployment-policy finding for a project spec. An
// empty Path refers to the whole project. Warning distinguishes advisory
// findings from refusals.
type Problem struct {
	Path    string
	Message string
	Warning bool
}

const (
	volumeDriverLocal = domain.VolumeDriverLocal
	volumeDriverK8s   = domain.VolumeDriverK8s
)

// volumeDriversByMode lists the volume drivers each deployment mode may
// manage. Kubernetes Pods could support additional volume types later, so the
// allowed set is explicit per mode rather than derived from the mode name.
var volumeDriversByMode = map[Mode][]string{
	ModeDocker: {volumeDriverLocal},
	ModeK8s:    {volumeDriverK8s},
}

// defaultVolumeDrivers selects the driver for a volume that declares none.
var defaultVolumeDrivers = map[Mode]string{
	ModeDocker: volumeDriverLocal,
	ModeK8s:    volumeDriverK8s,
}

// DefaultVolumeDriver returns the volume driver a volume inherits when it does
// not declare one: local for a Docker deployment and k8s for a Kubernetes
// deployment.
func DefaultVolumeDriver(mode Mode) string {
	if driver, ok := defaultVolumeDrivers[mode.Effective()]; ok {
		return driver
	}
	return volumeDriverLocal
}

// AllowedVolumeDrivers returns the volume drivers the deployment mode can
// manage, in deterministic order. The returned slice is a copy.
func AllowedVolumeDrivers(mode Mode) []string {
	drivers := volumeDriversByMode[mode.Effective()]
	return append([]string(nil), drivers...)
}

// VolumeDriverAllowed reports whether an explicit volume driver may be managed
// in the deployment mode. An empty driver is inheritance, not a driver name.
func VolumeDriverAllowed(mode Mode, driver string) bool {
	driver = strings.ToLower(strings.TrimSpace(driver))
	if driver == "" {
		return false
	}
	return slices.Contains(AllowedVolumeDrivers(mode), driver)
}

// ResolveVolumeDriver returns the effective volume driver for a declaration.
// An empty declaration inherits the deployment default; any explicit driver
// must be allowed in that deployment mode.
func ResolveVolumeDriver(mode Mode, declared string) (string, error) {
	effective := mode.Effective()
	driver := strings.ToLower(strings.TrimSpace(declared))
	if driver == "" {
		return DefaultVolumeDriver(effective), nil
	}
	if !VolumeDriverAllowed(effective, driver) {
		return "", fmt.Errorf("volume driver %q is not available in %s deployment mode; allowed volume drivers: %s", declared, effective, strings.Join(AllowedVolumeDrivers(effective), ", "))
	}
	return driver, nil
}

// ValidateProject checks a normalized project spec against the deployment
// policy for mode. Kubernetes deployment mode rejects configuration that
// depends on the daemon host or daemon-local runtime: explicit per-agent
// drivers, build contexts, bind mounts and local file sources, local git
// URLs, local file skills, retained runtimes, and local volume drivers. Local
// top-level workspace definitions that no agent uses only produce a warning;
// referencing one is an error. Docker deployment mode only enforces the
// volume-driver allowlist. The function is pure: it performs no I/O.
func ValidateProject(mode Mode, spec *compose.NormalizedProjectSpec) []Problem {
	if spec == nil {
		return nil
	}
	effective := mode.Effective()
	var problems []Problem
	problems = append(problems, validateDeploymentVolumes(effective, spec)...)
	if !effective.IsKubernetes() {
		return problems
	}

	localWorkspaces := localTopLevelWorkspaces(spec.Workspaces)
	referencedLocalWorkspaces := map[string]bool{}
	for _, agent := range spec.Agents {
		agentProblems, referenced := validateKubernetesAgent(agent, localWorkspaces)
		if referenced != "" {
			referencedLocalWorkspaces[referenced] = true
		}
		problems = append(problems, agentProblems...)
	}
	problems = append(problems, validateTopLevelWorkspaces(spec.Workspaces, localWorkspaces, referencedLocalWorkspaces)...)
	return problems
}

func validateDeploymentVolumes(mode Mode, spec *compose.NormalizedProjectSpec) []Problem {
	if len(spec.Volumes) == 0 {
		return nil
	}
	keys := make([]string, 0, len(spec.Volumes))
	for key := range spec.Volumes {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var problems []Problem
	for _, key := range keys {
		volume := spec.Volumes[key]
		if strings.TrimSpace(volume.Driver) == "" {
			continue
		}
		if _, err := ResolveVolumeDriver(mode, volume.Driver); err != nil {
			problems = append(problems, Problem{Path: "volumes." + key + ".driver", Message: err.Error()})
		}
	}
	return problems
}

func validateKubernetesAgent(agent compose.NormalizedAgentSpec, localWorkspaces map[string]compose.WorkspaceSpec) ([]Problem, string) {
	path := "agents." + agent.Name
	var problems []Problem
	if agent.Driver != nil {
		problems = append(problems, Problem{
			Path:    path + ".driver",
			Message: "runtime driver configuration is not supported in k8s deployment mode; remove agents." + agent.Name + ".driver (the sandbox runtime is fixed to Kubernetes)",
		})
	}
	if agent.Build != nil {
		problems = append(problems, Problem{
			Path:    path + ".build",
			Message: "local image builds are not supported in k8s deployment mode; build the image separately and reference it with image",
		})
	}
	policy := agent.PolicyBlock()
	if policy != nil && policy.StoppedRuntimePolicy == domain.StoppedRuntimePolicyRetain {
		policyKey := "policy"
		if agent.Policy == nil && agent.Sandbox != nil {
			policyKey = "sandbox"
		}
		problems = append(problems, Problem{
			Path:    path + "." + policyKey + ".stopped_runtime_policy",
			Message: "stopped_runtime_policy retain is not supported in k8s deployment mode because stopping a Pod deletes it; use remove instead",
		})
	}
	for index, mount := range agent.Volumes {
		if strings.ToLower(strings.TrimSpace(mount.Type)) != domain.VolumeMountTypeBind {
			continue
		}
		problems = append(problems, Problem{
			Path:    fmt.Sprintf("%s.volumes[%d].source", path, index),
			Message: "bind mounts read local daemon paths and are not available in k8s deployment mode; use a named volume instead",
		})
	}
	referenced := ""
	if agent.Workspace != nil {
		if workspaceName := matchingLocalWorkspace(*agent.Workspace, localWorkspaces); workspaceName != "" {
			// The top-level definition reports whether the local workspace is
			// effectively referenced (error) or unused (warning).
			referenced = workspaceName
		} else if problem, ok := localWorkspaceProblem(path+".workspace", agent.Workspace); ok {
			problems = append(problems, problem)
		}
	}
	for index, skill := range agent.Skills {
		skillPath := fmt.Sprintf("%s.skills[%d]", path, index)
		if problem, ok := localSkillProblem(skillPath, skill); ok {
			problems = append(problems, problem)
		}
	}
	return problems, referenced
}

func validateTopLevelWorkspaces(workspaces map[string]compose.WorkspaceSpec, local map[string]compose.WorkspaceSpec, referenced map[string]bool) []Problem {
	if len(local) == 0 {
		return nil
	}
	keys := make([]string, 0, len(local))
	for key := range local {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var problems []Problem
	for _, key := range keys {
		workspace := local[key]
		definitionPath := "workspaces." + key
		if !referenced[key] {
			problems = append(problems, Problem{
				Path:    definitionPath,
				Message: fmt.Sprintf("local workspace %q is not used by any agent and cannot be used in k8s deployment mode; remove it or replace it with a git or http workspace", key),
				Warning: true,
			})
			continue
		}
		if problem, ok := localWorkspaceProblem(definitionPath, &workspace); ok {
			problems = append(problems, problem)
		}
	}
	return problems
}

// localTopLevelWorkspaces returns the top-level workspace definitions that
// reference daemon-local content.
func localTopLevelWorkspaces(workspaces map[string]compose.WorkspaceSpec) map[string]compose.WorkspaceSpec {
	if len(workspaces) == 0 {
		return nil
	}
	local := make(map[string]compose.WorkspaceSpec)
	for key, workspace := range workspaces {
		if _, ok := localWorkspaceProblem("workspaces."+key, &workspace); ok {
			local[key] = workspace
		}
	}
	return local
}

// matchingLocalWorkspace finds the top-level local workspace an agent's
// resolved workspace came from. Normalization resolves a named workspace
// reference to a copy of the definition without its name, so the match
// compares the remaining fields.
func matchingLocalWorkspace(agentWorkspace compose.WorkspaceSpec, local map[string]compose.WorkspaceSpec) string {
	if len(local) == 0 {
		return ""
	}
	keys := make([]string, 0, len(local))
	for key := range local {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		definition := local[key]
		definition.Name = ""
		agentWorkspace.Name = ""
		if agentWorkspace == definition {
			return key
		}
	}
	return ""
}

func localWorkspaceProblem(path string, workspace *compose.WorkspaceSpec) (Problem, bool) {
	if workspace == nil {
		return Problem{}, false
	}
	provider := strings.ToLower(strings.TrimSpace(workspace.Provider))
	if provider == sources.ProviderFile {
		return Problem{
			Path:    path + ".provider",
			Message: "file workspaces read local daemon paths and are not available in k8s deployment mode; use a git or http workspace",
		}, true
	}
	if urlValue := strings.TrimSpace(workspace.URL); sources.IsLocalGitURL(urlValue) {
		return Problem{
			Path:    path + ".url",
			Message: fmt.Sprintf("source URL %q references local content and is not available in k8s deployment mode; use a remote git or http URL", urlValue),
		}, true
	}
	return Problem{}, false
}

func localSkillProblem(path string, skill compose.NormalizedSkillSpec) (Problem, bool) {
	provider := strings.ToLower(strings.TrimSpace(skill.Provider))
	if provider == sources.ProviderFile {
		return Problem{
			Path:    path + ".provider",
			Message: "file skills read local daemon paths and are not available in k8s deployment mode; use a git or http skill",
		}, true
	}
	if urlValue := strings.TrimSpace(skill.URL); sources.IsLocalGitURL(urlValue) {
		return Problem{
			Path:    path + ".url",
			Message: fmt.Sprintf("source URL %q references local content and is not available in k8s deployment mode; use a remote git or http URL", urlValue),
		}, true
	}
	return Problem{}, false
}
