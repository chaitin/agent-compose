package projects

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/compose"
	"github.com/chaitin/agent-compose/pkg/deployment"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// projectVolumePlan is one declared project volume resolved to the volume name
// and storage driver that apply will use. Planning is read-only.
type projectVolumePlan struct {
	key  string
	name string
	spec compose.NormalizedVolumeSpec
}

// validateProjectVolumes checks declared volumes against existing volume
// records without creating or probing backend storage.
func (c *Controller) validateProjectVolumes(ctx context.Context, normalized NormalizedProject) ([]ValidationIssue, error) {
	if normalized.Spec == nil || len(normalized.Spec.Volumes) == 0 {
		return nil, nil
	}
	project := domain.ProjectRecord{Name: normalized.Spec.Name}
	if c.store != nil {
		existing, found, err := c.projectByNameIfExists(ctx, normalized.Spec.Name)
		if err != nil {
			return nil, fmt.Errorf("resolve project for volume validation: %w", err)
		}
		if found {
			project = existing
		}
	}
	if _, err := c.planProjectVolumes(ctx, project, normalized.Spec); err != nil {
		if issue, ok := projectVolumeValidationIssue(err); ok {
			return []ValidationIssue{issue}, nil
		}
		return nil, err
	}
	return nil, nil
}

// planProjectVolumes resolves storage drivers for the spec's volumes without
// creating or changing any volume. An omitted driver inherits the deployment
// default; an explicit driver must be allowed by the deployment mode. An
// existing volume whose stored driver differs from the planned driver is
// rejected here, before apply writes anything.
func (c *Controller) planProjectVolumes(ctx context.Context, project domain.ProjectRecord, spec *compose.NormalizedProjectSpec) ([]projectVolumePlan, error) {
	if spec == nil || len(spec.Volumes) == 0 {
		return nil, nil
	}
	if c.volumes == nil {
		return nil, fmt.Errorf("volume manager is required")
	}
	var linked map[string]domain.VolumeRecord
	if project.ID != "" {
		var err error
		linked, err = c.volumes.ListProjectVolumes(ctx, project.ID)
		if err != nil {
			return nil, fmt.Errorf("list project volumes: %w", err)
		}
	}
	mode := c.deploymentMode()
	keys := make([]string, 0, len(spec.Volumes))
	for key := range spec.Volumes {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	plans := make([]projectVolumePlan, 0, len(spec.Volumes))
	driversByName := make(map[string]string, len(spec.Volumes))
	for _, key := range keys {
		volumeSpec := spec.Volumes[key]
		name := strings.TrimSpace(volumeSpec.Name)
		if name == "" {
			name = strings.TrimSpace(linked[key].Name)
		}
		if name == "" {
			name = fmt.Sprintf("%s_%s", spec.Name, key)
		}
		driver, err := deployment.ResolveVolumeDriver(mode, volumeSpec.Driver)
		if err != nil {
			return nil, &compose.ValidationError{Path: "volumes." + key + ".driver", Message: err.Error()}
		}
		volumeSpec.Driver = driver
		if previous := driversByName[name]; previous != "" && previous != driver {
			return nil, &compose.ValidationError{
				Path:    "volumes." + key + ".driver",
				Message: fmt.Sprintf("volume %q is declared with conflicting drivers %q and %q", name, previous, driver),
			}
		}
		driversByName[name] = driver
		record, found, err := c.volumes.Lookup(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("look up volume %s: %w", name, err)
		}
		if found {
			if err := checkProjectVolumeDriver(mode, key, name, driver, record); err != nil {
				return nil, err
			}
		}
		plans = append(plans, projectVolumePlan{key: key, name: name, spec: volumeSpec})
	}
	return plans, nil
}

func projectVolumeValidationIssue(err error) (ValidationIssue, bool) {
	var invalid *compose.ValidationError
	if errors.As(err, &invalid) {
		return ValidationIssue{Path: invalid.Path, Message: invalid.Message, Reason: apierror.ReasonProjectSpecInvalid}, true
	}
	return ValidationIssue{}, false
}

func checkProjectVolumeDriver(mode deployment.Mode, key, name, plannedDriver string, record domain.VolumeRecord) error {
	actual := normalizedStoredVolumeDriver(mode, record.Driver)
	if actual == plannedDriver {
		return nil
	}
	return &compose.ValidationError{
		Path:    "volumes." + key + ".driver",
		Message: fmt.Sprintf("existing volume %q uses driver %q, not %q; use a different volume name or migrate its data first", name, actual, plannedDriver),
	}
}

func normalizedStoredVolumeDriver(mode deployment.Mode, driver string) string {
	driver = strings.ToLower(strings.TrimSpace(driver))
	if driver == "" {
		return deployment.DefaultVolumeDriver(mode)
	}
	return driver
}

// prepareProjectVolumes provisions the planned volumes and returns the mapping
// to commit. It deliberately does not write the mapping: CommitProjectApply
// replaces the project's links in the same transaction as the revision pointer,
// so a failed apply leaves the previous revision's volumes in place.
func (c *Controller) prepareProjectVolumes(ctx context.Context, projectID string, plans []projectVolumePlan) (map[string]domain.ProjectVolumeLink, error) {
	if len(plans) == 0 {
		return nil, nil
	}
	if c.volumes == nil {
		return nil, fmt.Errorf("volume manager is required")
	}
	mode := c.deploymentMode()
	links := make(map[string]domain.ProjectVolumeLink, len(plans))
	for _, plan := range plans {
		var record domain.VolumeRecord
		var err error
		if plan.spec.External {
			record, err = c.volumes.Inspect(ctx, plan.name)
			if err != nil {
				if errors.Is(err, domain.ErrNotFound) {
					return nil, fmt.Errorf("%w: external volume %s: %w", ErrVolumeNotFound, plan.name, err)
				}
				return nil, fmt.Errorf("%w: external volume %s: %w", ErrVolumeUnavailable, plan.name, err)
			}
		} else {
			record, _, err = c.volumes.Ensure(ctx, domain.VolumeRecord{
				Name:      plan.name,
				Driver:    plan.spec.Driver,
				Labels:    plan.spec.Labels,
				Options:   plan.spec.Options,
				ProjectID: projectID,
			})
			if err != nil {
				return nil, fmt.Errorf("%w: ensure volume %s: %w", ErrVolumeUnavailable, plan.name, err)
			}
		}
		if err := checkProjectVolumeDriver(mode, plan.key, plan.name, plan.spec.Driver, record); err != nil {
			return nil, err
		}
		links[plan.key] = domain.ProjectVolumeLink{VolumeID: record.ID, External: plan.spec.External}
	}
	return links, nil
}
