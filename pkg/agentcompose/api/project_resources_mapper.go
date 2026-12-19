package api

import (
	"fmt"

	"github.com/chaitin/agent-compose/pkg/compose"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

// SandboxResourcesSpecToProto carries a normalized policy.resources block over
// the API in the form the compose file authors it. The daemon renders it back
// to YAML and normalizes it again, so the wire form must reproduce exactly the
// normalized value the client hashed: millicores become a decimal core count
// and MiB become a Mi or Gi quantity, both of which normalize back losslessly.
// An undeclared block, or one that constrains nothing, is nil.
func SandboxResourcesSpecToProto(resources *compose.NormalizedSandboxResourcesSpec) *agentcomposev2.SandboxResourcesSpec {
	if resources == nil || (resources.CPUMillis <= 0 && resources.MemoryMiB == 0) {
		return nil
	}
	spec := &agentcomposev2.SandboxResourcesSpec{}
	if resources.CPUMillis > 0 {
		cpus := float64(resources.CPUMillis) / 1000
		spec.Cpus = &cpus
	}
	if resources.MemoryMiB > 0 {
		spec.Memory = sandboxMemoryQuantity(resources.MemoryMiB)
	}
	return spec
}

func sandboxMemoryQuantity(mib uint32) string {
	if mib%1024 == 0 {
		return fmt.Sprintf("%dGi", mib/1024)
	}
	return fmt.Sprintf("%dMi", mib)
}

// sandboxResourcesSpecFromProto decodes the wire block directly into the
// compose policy.resources spec. A nil block stays nil so undeclared behavior
// is preserved, while an empty non-nil block is kept so normalization reports
// the same "declare cpus, memory, or both" error a compose file would.
func sandboxResourcesSpecFromProto(resources *agentcomposev2.SandboxResourcesSpec) *compose.SandboxResourcesSpec {
	if resources == nil {
		return nil
	}
	out := &compose.SandboxResourcesSpec{Memory: resources.GetMemory()}
	if resources.Cpus != nil {
		cpus := resources.GetCpus()
		out.CPUs = &cpus
	}
	return out
}
