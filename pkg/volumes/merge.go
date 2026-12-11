package volumes

import domain "github.com/chaitin/agent-compose/pkg/model"

// MergeMountSpecs normalizes each group of declared mounts and overlays later
// groups on earlier ones: a mount replaces the mount with the same target.
// Callers use it to combine the agent, scheduler, and per-call mounts that end
// up in one sandbox.
func MergeMountSpecs(groups ...[]domain.VolumeMountSpec) ([]domain.VolumeMountSpec, error) {
	var merged []domain.VolumeMountSpec
	byTarget := make(map[string]int)
	for _, group := range groups {
		normalized, err := NormalizeMountSpecs(group)
		if err != nil {
			return nil, err
		}
		for _, spec := range normalized {
			if index, ok := byTarget[spec.Target]; ok {
				merged[index] = spec
				continue
			}
			byTarget[spec.Target] = len(merged)
			merged = append(merged, spec)
		}
	}
	return merged, nil
}
