package projects

import (
	"context"
	"errors"
	"fmt"
	"strings"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/projectdef"
)

// prepareProjectVolumes inspects or creates the volumes the spec declares and
// returns the mapping to commit. It deliberately does not write the mapping:
// CommitProjectApply replaces the project's links in the same transaction as
// the revision pointer, so a failed apply leaves the previous revision's
// volumes in place.
func (c *Controller) prepareProjectVolumes(ctx context.Context, project domain.ProjectRecord, spec *projectdef.NormalizedProjectSpec) (map[string]domain.ProjectVolumeLink, error) {
	if c.volumes == nil {
		return nil, fmt.Errorf("volume manager is required")
	}
	if spec == nil || len(spec.Volumes) == 0 {
		return nil, nil
	}
	existing, err := c.volumes.ListProjectVolumes(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list project volumes: %w", err)
	}
	links := make(map[string]domain.ProjectVolumeLink, len(spec.Volumes))
	for key, volumeSpec := range spec.Volumes {
		name := strings.TrimSpace(volumeSpec.Name)
		if name == "" {
			name = strings.TrimSpace(existing[key].Name)
			if name == "" {
				name = fmt.Sprintf("%s_%s", spec.Name, key)
			}
		}
		var record domain.VolumeRecord
		var err error
		if volumeSpec.External {
			record, err = c.volumes.Inspect(ctx, name)
			if err != nil {
				if errors.Is(err, domain.ErrNotFound) {
					return nil, fmt.Errorf("%w: external volume %s: %w", ErrVolumeNotFound, name, err)
				}
				return nil, fmt.Errorf("%w: external volume %s: %w", ErrVolumeUnavailable, name, err)
			}
		} else {
			record, _, err = c.volumes.Ensure(ctx, domain.VolumeRecord{
				Name:      name,
				Driver:    volumeSpec.Driver,
				Labels:    volumeSpec.Labels,
				Options:   volumeSpec.Options,
				ProjectID: project.ID,
			})
			if err != nil {
				return nil, fmt.Errorf("%w: ensure volume %s: %w", ErrVolumeUnavailable, name, err)
			}
		}
		links[key] = domain.ProjectVolumeLink{VolumeID: record.ID, External: volumeSpec.External}
	}
	return links, nil
}
