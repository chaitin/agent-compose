package schedulers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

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

// commandSandboxConfigKey identifies the sandbox configuration a scheduler
// command asks for. Shell/exec steps of one run may share one command sandbox,
// so the host reuses that sandbox only while the next step asks for the same
// configuration; a step whose driver, image, workspace, environment, volumes,
// or Jupyter setting differ must get a sandbox of its own instead of silently
// running in the previous step's. The request is hashed whole, minus the fields
// that shape only how the command executes or is presented, so a sandbox option
// added to SchedulerAgentRequest later participates without editing this
// function. Scheduler- and agent-definition-level inputs are not part of the
// key: the host compares the requests of one run, and those inputs come from
// the run's scheduler and project agent rather than from the step.
func commandSandboxConfigKey(request domain.SchedulerAgentRequest) (string, error) {
	key := request
	// Title is presentation only: a command does not let it force a sandbox of
	// its own (Ensure is called with titleOverridesSession false). Timeout and
	// OutputSchema configure an agent run, not the sandbox.
	key.Title, key.Timeout, key.OutputSchema = "", 0, ""
	key.SandboxPolicy = NormalizeSandboxPolicy(key.SandboxPolicy)
	key.SandboxEnv = domain.NormalizeEnvItems(key.SandboxEnv)
	mounts, err := volumes.NormalizeMountSpecs(key.Volumes)
	if err != nil {
		return "", err
	}
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].Target < mounts[j].Target })
	key.Volumes = mounts
	payload, err := json.Marshal(key)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}
