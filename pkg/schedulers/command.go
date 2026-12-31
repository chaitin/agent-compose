package schedulers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/volumes"
)

func ValidateCommandRequest(request domain.SchedulerCommandRequest) error {
	switch strings.ToLower(strings.TrimSpace(request.Mode)) {
	case "exec":
		if strings.TrimSpace(request.Command) == "" {
			return fmt.Errorf("command is required")
		}
	case "shell":
		if strings.TrimSpace(request.Script) == "" {
			return fmt.Errorf("script is required")
		}
	default:
		return fmt.Errorf("scheduler command mode must be exec or shell")
	}
	return nil
}

func CommandCellSource(request domain.SchedulerCommandRequest) string {
	if strings.EqualFold(strings.TrimSpace(request.Mode), "shell") {
		return request.Script
	}
	items := append([]string{request.Command}, request.Args...)
	return strings.Join(items, " ")
}

func CommandRequestRequiresCleanup(scheduler domain.Scheduler, request domain.SchedulerCommandRequest) bool {
	effectivePolicy := NormalizeSandboxPolicy(scheduler.Summary.SandboxPolicy)
	if strings.TrimSpace(CommandSandboxPolicy(request)) != "" {
		effectivePolicy = NormalizeSandboxPolicy(CommandSandboxPolicy(request))
	}
	return effectivePolicy == domain.SchedulerSandboxPolicyNew || CommandRequestOverridesSandbox(request)
}

func CommandRequestOverridesSandbox(request domain.SchedulerCommandRequest) bool {
	return strings.TrimSpace(request.Driver) != "" ||
		strings.TrimSpace(request.GuestImage) != "" ||
		strings.TrimSpace(request.WorkspaceID) != "" ||
		len(domain.NormalizeEnvItems(CommandSandboxEnv(request))) > 0 ||
		len(request.Volumes) > 0
}

type commandSandboxConfig struct {
	Request domain.SchedulerAgentRequest
	// WorkspaceExplicit distinguishes a workspace the step declared from one it
	// inherited. The sandbox runner resolves an omitted workspace from the
	// agent definition's inline workspace first, and only then falls back to the
	// scheduler's workspace ID, so the two sources can identify different
	// workspaces even when they name the same ID.
	WorkspaceExplicit bool
}

// commandSandboxConfigKey identifies the effective sandbox configuration a
// scheduler command asks for. Shell/exec steps of one run may share one command
// sandbox, so the host reuses that sandbox only while the next step asks for the
// same configuration; a step whose driver, image, workspace, environment,
// volumes, or Jupyter setting differ must get a sandbox of its own instead of
// silently running in the previous step's. Omitted options are resolved against
// the scheduler the same way the sandbox runner resolves them, so omitting an
// option and repeating the value it inherits ask for the same sandbox. The
// exception is the workspace: an omitted workspace can resolve to the agent
// definition's inline workspace, which takes precedence over the scheduler's
// workspace ID, so an inherited workspace and an explicit one are never
// equated.
//
// The sandbox policy is not part of the key: this key is only consulted for
// commands that already asked for a sandbox of their own (a new policy or a
// sandbox override), and that sandbox is never bound as sticky, so the policy
// does not change the sandbox the step gets. Title is presentation only (the
// command path passes titleOverridesSession=false), and Timeout plus
// OutputSchema configure an agent run, not the sandbox.
//
// The request is hashed whole after those adjustments, so a sandbox option
// added to SchedulerAgentRequest later participates without editing this
// function. defaultDriver is the daemon's effective runtime driver, so a step
// that omits the driver and one that repeats the inherited effective driver
// share a sandbox. Defaults the host cannot see (the daemon default guest image
// or an agent-definition-only fallback) are run-level: an explicit value equal
// to such a default can still split the cache, which costs one extra sandbox
// and never reuses a different configuration.
func commandSandboxConfigKey(scheduler domain.Scheduler, request domain.SchedulerAgentRequest, defaultDriver string) (string, error) {
	key := request
	workspaceExplicit := strings.TrimSpace(request.WorkspaceID) != ""
	key.Title, key.Timeout, key.OutputSchema = "", 0, ""
	key.SandboxPolicy = ""
	key.Agent = domain.NormalizeAgentKind(key.Agent)
	key.PullPolicy = strings.TrimSpace(key.PullPolicy)
	key.Driver = firstNonEmpty(strings.TrimSpace(request.Driver), strings.TrimSpace(scheduler.Summary.Driver))
	driver, err := driverpkg.ResolveSandboxRuntimeDriver(key.Driver, defaultDriver)
	if err != nil {
		return "", err
	}
	key.Driver = driver
	key.GuestImage = firstNonEmpty(strings.TrimSpace(request.GuestImage), strings.TrimSpace(scheduler.Summary.GuestImage))
	key.WorkspaceID = firstNonEmpty(strings.TrimSpace(request.WorkspaceID), strings.TrimSpace(scheduler.Summary.WorkspaceID))
	key.SandboxEnv = domain.MergeEnvItems(scheduler.EnvItems, request.SandboxEnv)
	mounts, err := volumes.MergeMountSpecs(scheduler.Volumes, request.Volumes)
	if err != nil {
		return "", err
	}
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].Target < mounts[j].Target })
	key.Volumes = mounts
	payload, err := json.Marshal(commandSandboxConfig{Request: key, WorkspaceExplicit: workspaceExplicit})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}
