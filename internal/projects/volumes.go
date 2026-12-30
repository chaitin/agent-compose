package projects

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/compose"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/volumes"
)

type projectVolumePlan struct {
	key, name string
	spec      compose.NormalizedVolumeSpec
}

func (c *Controller) validateProjectVolumes(ctx context.Context, normalized NormalizedProject) error {
	if len(normalized.Spec.Volumes) == 0 {
		return nil
	}
	project, found, err := c.projectByNameIfExists(ctx, normalized.Spec.Name)
	if err != nil {
		return fmt.Errorf("resolve project for volume validation: %w", err)
	}
	if !found {
		project.Name = normalized.Spec.Name
	}
	_, err = c.planProjectVolumes(ctx, project, normalized.Spec)
	return err
}

// planProjectVolumes resolves storage drivers without creating or changing any
// volumes. The actual driver is stored with the volume, not the project spec.
func (c *Controller) planProjectVolumes(ctx context.Context, project domain.ProjectRecord, spec *compose.NormalizedProjectSpec) ([]projectVolumePlan, error) {
	if len(spec.Volumes) == 0 {
		return nil, nil
	}
	if c.volumes == nil {
		return nil, fmt.Errorf("volume manager is required")
	}
	required, err := projectVolumeDriverRequirements(spec, c.defaultDR)
	if err != nil {
		return nil, err
	}
	var linked map[string]domain.VolumeRecord
	if project.ID != "" {
		linked, err = c.volumes.ListProjectVolumes(ctx, project.ID)
		if err != nil {
			return nil, fmt.Errorf("list project volumes: %w", err)
		}
	}
	plans := make([]projectVolumePlan, 0, len(spec.Volumes))
	driversByName := make(map[string]string, len(spec.Volumes))
	for _, key := range slices.Sorted(maps.Keys(spec.Volumes)) {
		plan, err := c.planProjectVolume(ctx, spec.Name, key, spec.Volumes[key], linked[key].Name, required[key])
		if err != nil {
			return nil, err
		}
		if previous := driversByName[plan.name]; previous != "" && previous != plan.spec.Driver {
			return nil, &compose.ValidationError{Path: "volumes." + key + ".driver", Message: fmt.Sprintf("volume %q is declared with conflicting drivers %q and %q", plan.name, previous, plan.spec.Driver)}
		}
		driversByName[plan.name] = plan.spec.Driver
		plans = append(plans, plan)
	}
	return plans, nil
}

func projectVolumeDriverRequirements(spec *compose.NormalizedProjectSpec, defaultRuntime string) (map[string]string, error) {
	required := make(map[string]string, len(spec.Volumes))
	for _, agent := range spec.Agents {
		var declared string
		if agent.Driver != nil {
			declared = agent.Driver.Name
		}
		runtime, err := driverpkg.ResolveSandboxRuntimeDriver(declared, defaultRuntime)
		if err != nil {
			return nil, err
		}
		want := volumeDriverForRuntime(runtime)
		for _, mount := range agent.Volumes {
			volume, ok := spec.Volumes[mount.Source]
			if mount.Type != domain.VolumeMountTypeVolume || !ok {
				continue
			}
			path := "volumes." + mount.Source + ".driver"
			if previous := required[mount.Source]; previous != "" && previous != want {
				return nil, &compose.ValidationError{Path: path, Message: "cannot share a volume between Kubernetes and non-Kubernetes agents; declare separate volumes"}
			}
			if volume.Driver != "" && volume.Driver != want {
				return nil, &compose.ValidationError{Path: path, Message: fmt.Sprintf("agent %q using %s requires volume driver %q, not %q", agent.Name, runtime, want, volume.Driver)}
			}
			required[mount.Source] = want
		}
	}
	return required, nil
}

func volumeDriverForRuntime(runtime string) string {
	if driverpkg.ResolveRuntimeDriver(runtime) == driverpkg.RuntimeDriverK8s {
		return domain.VolumeDriverK8s
	}
	return domain.VolumeDriverLocal
}

func (c *Controller) planProjectVolume(ctx context.Context, projectName, key string, spec compose.NormalizedVolumeSpec, linkedName, requiredDriver string) (projectVolumePlan, error) {
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = linkedName
		if name == "" {
			name = projectName + "_" + key
		}
	}
	record, found, err := c.volumes.Lookup(ctx, name)
	if err != nil {
		return projectVolumePlan{}, fmt.Errorf("look up volume %q: %w", name, err)
	}
	if spec.Driver == "" {
		spec.Driver = requiredDriver
		if spec.Driver == "" {
			if found {
				spec.Driver = volumes.NormalizeDriver(record.Driver)
			} else {
				spec.Driver = volumeDriverForRuntime(c.defaultDR)
			}
		}
	}
	plan := projectVolumePlan{key: key, name: name, spec: spec}
	if found {
		if err := plan.checkDriver(record); err != nil {
			return projectVolumePlan{}, err
		}
	}
	return plan, nil
}

func (p projectVolumePlan) checkDriver(record domain.VolumeRecord) error {
	if actual := volumes.NormalizeDriver(record.Driver); actual != p.spec.Driver {
		return &compose.ValidationError{
			Path:    "volumes." + p.key + ".driver",
			Message: fmt.Sprintf("existing volume %q uses driver %q, not %q; use a different volume or migrate the data first", p.name, actual, p.spec.Driver),
		}
	}
	return nil
}

func projectVolumeValidationIssues(err error) []ValidationIssue {
	var invalid *compose.ValidationError
	if errors.As(err, &invalid) {
		return []ValidationIssue{{Path: invalid.Path, Message: invalid.Message, Reason: apierror.ReasonProjectSpecInvalid}}
	}
	return nil
}

// prepareProjectVolumes provisions the plans. CommitProjectApply replaces the
// project's volume links together with its revision pointer.
func (c *Controller) prepareProjectVolumes(ctx context.Context, projectID string, plans []projectVolumePlan) (map[string]domain.ProjectVolumeLink, error) {
	if len(plans) == 0 {
		return nil, nil
	}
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
		if err := plan.checkDriver(record); err != nil {
			return nil, err
		}
		links[plan.key] = domain.ProjectVolumeLink{VolumeID: record.ID, External: plan.spec.External}
	}
	return links, nil
}
