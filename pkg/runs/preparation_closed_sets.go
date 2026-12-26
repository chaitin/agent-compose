package runs

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/chaitin/agent-compose/pkg/compose"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

func normalizeRevisionClosedSetsJSON(data []byte) ([]byte, error) {
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	if err := normalizeRevisionWorkspaceModes(root); err != nil {
		return nil, err
	}
	agents, _ := root["agents"].([]any)
	for index, value := range agents {
		agent, _ := value.(map[string]any)
		restorePolicyBlockKey(agent)
		restoreRevisionResources(agent["sandbox"])
		if err := normalizeRevisionVolumes(agent["volumes"]); err != nil {
			return nil, fmt.Errorf("agents[%d].volumes: %w", index, err)
		}
		scheduler, _ := agent["scheduler"].(map[string]any)
		if scheduler == nil {
			continue
		}
		defaultClosedSetString(scheduler, "sandbox_policy", "new")
		if err := replaceClosedSetString(scheduler, "sandbox_policy", map[string]int32{"sticky": int32(agentcomposev2.SchedulerSandboxPolicy_SCHEDULER_SANDBOX_POLICY_STICKY), "new": int32(agentcomposev2.SchedulerSandboxPolicy_SCHEDULER_SANDBOX_POLICY_NEW)}); err != nil {
			return nil, fmt.Errorf("agents[%d].scheduler.sandbox_policy: %w", index, err)
		}
		defaultClosedSetString(scheduler, "concurrency_policy", "skip")
		if err := replaceClosedSetString(scheduler, "concurrency_policy", map[string]int32{"skip": int32(agentcomposev2.SchedulerConcurrencyPolicy_SCHEDULER_CONCURRENCY_POLICY_SKIP), "parallel": int32(agentcomposev2.SchedulerConcurrencyPolicy_SCHEDULER_CONCURRENCY_POLICY_PARALLEL)}); err != nil {
			return nil, fmt.Errorf("agents[%d].scheduler.concurrency_policy: %w", index, err)
		}
		triggers, _ := scheduler["triggers"].([]any)
		for triggerIndex, triggerValue := range triggers {
			trigger, _ := triggerValue.(map[string]any)
			if err := replaceClosedSetString(trigger, "kind", map[string]int32{"cron": int32(agentcomposev2.TriggerKind_TRIGGER_KIND_CRON), "interval": int32(agentcomposev2.TriggerKind_TRIGGER_KIND_INTERVAL), "timeout": int32(agentcomposev2.TriggerKind_TRIGGER_KIND_TIMEOUT), "event": int32(agentcomposev2.TriggerKind_TRIGGER_KIND_EVENT)}); err != nil {
				return nil, fmt.Errorf("agents[%d].scheduler.triggers[%d].kind: %w", index, triggerIndex, err)
			}
			if err := replaceClosedSetString(trigger, "sandbox_policy", map[string]int32{"sticky": int32(agentcomposev2.SchedulerSandboxPolicy_SCHEDULER_SANDBOX_POLICY_STICKY), "new": int32(agentcomposev2.SchedulerSandboxPolicy_SCHEDULER_SANDBOX_POLICY_NEW)}); err != nil {
				return nil, fmt.Errorf("agents[%d].scheduler.triggers[%d].sandbox_policy: %w", index, triggerIndex, err)
			}
		}
	}
	return json.Marshal(root)
}

// restorePolicyBlockKey moves the agent policy block to the proto field the
// revision spec is decoded into. The stored revision keeps the compose spelling
// (`policy`), while the generated message carries the original name (`sandbox`,
// which is also the deprecated compose spelling). The decoder discards unknown
// fields, so leaving `policy` in place dropped the whole block: the
// stopped-runtime policy that decides whether a stopped sandbox keeps its
// runtime never reached sandbox creation. `policy` wins when both keys are
// present, matching how the block is read elsewhere.
func restorePolicyBlockKey(agent map[string]any) {
	if agent == nil {
		return
	}
	policy, declared := agent["policy"]
	if !declared {
		return
	}
	delete(agent, "policy")
	agent["sandbox"] = policy
}

// Canonical revisions store millicores and MiB. Restore the wire names and
// units before protojson discards the normalized fields. API-shaped snapshots
// already carry cpus and memory and need no conversion.
func restoreRevisionResources(value any) {
	sandbox, _ := value.(map[string]any)
	resources, _ := sandbox["resources"].(map[string]any)
	if len(resources) == 0 {
		return
	}
	var normalized compose.NormalizedSandboxResourcesSpec
	if millis, ok := resources["cpu_millis"].(float64); ok && millis > 0 && millis == math.Trunc(millis) && millis < float64(math.MaxInt64) {
		normalized.CPUMillis = int64(millis)
	}
	if mib, ok := resources["memory_mib"].(float64); ok && mib > 0 && mib == math.Trunc(mib) && mib <= math.MaxUint32 {
		normalized.MemoryMiB = uint32(mib)
	}
	delete(resources, "cpu_millis")
	delete(resources, "memory_mib")
	authored := normalized.AuthoringSpec()
	if authored == nil {
		return
	}
	if authored.CPUs != nil {
		resources["cpus"] = *authored.CPUs
	}
	if authored.Memory != "" {
		resources["memory"] = authored.Memory
	}
}

func defaultClosedSetString(object map[string]any, field, fallback string) {
	if object == nil {
		return
	}
	raw, exists := object[field]
	if !exists || raw == nil {
		object[field] = fallback
		return
	}
	if text, ok := raw.(string); ok && strings.TrimSpace(text) == "" {
		object[field] = fallback
	}
}

func normalizeRevisionVolumes(value any) error {
	volumes, _ := value.([]any)
	for index, volumeValue := range volumes {
		volume, _ := volumeValue.(map[string]any)
		if err := replaceClosedSetString(volume, "type", map[string]int32{"volume": int32(agentcomposev2.VolumeMountType_VOLUME_MOUNT_TYPE_VOLUME), "bind": int32(agentcomposev2.VolumeMountType_VOLUME_MOUNT_TYPE_BIND)}); err != nil {
			return fmt.Errorf("[%d].type: %w", index, err)
		}
	}
	return nil
}

func replaceClosedSetString(object map[string]any, field string, values map[string]int32) error {
	if object == nil {
		return nil
	}
	raw, exists := object[field]
	if !exists || raw == nil {
		return nil
	}
	text, ok := raw.(string)
	if !ok {
		return nil
	}
	value, ok := values[text]
	if !ok {
		return fmt.Errorf("unknown value %q", text)
	}
	object[field] = value
	return nil
}
