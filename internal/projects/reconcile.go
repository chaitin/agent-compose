package projects

import (
	"context"
	"errors"
	"fmt"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

const (
	ChangeActionCreated   = "created"
	ChangeActionUpdated   = "updated"
	ChangeActionRemoved   = "removed"
	ChangeActionUnchanged = "unchanged"
)

type Change struct {
	Action       string
	ResourceType string
	ResourceID   string
	Name         string
	Message      string
}

// ReconcileSchedulerStore is the read surface the scheduler plan needs. The
// apply commits the plan's writes atomically with the project revision, so
// planning never mutates a scheduler.
type ReconcileSchedulerStore interface {
	GetProjectScheduler(ctx context.Context, projectID, schedulerID string) (domain.ProjectSchedulerRecord, error)
	ListProjectSchedulers(ctx context.Context, projectID string) ([]domain.ProjectSchedulerRecord, error)
	GetScheduler(ctx context.Context, schedulerID string) (domain.Scheduler, error)
}

// ReconcileSchedulersRequest describes the project schedulers to reconcile
// against their scheduler definitions.
type ReconcileSchedulersRequest struct {
	Project     domain.ProjectRecord
	Schedulers  []domain.ProjectSchedulerRecord
	Definitions []domain.Scheduler
}

// SchedulerReconcileWrite is one scheduler the apply must write. Record carries
// the desired enabled state, so the commit never stages a disabled row.
type SchedulerReconcileWrite struct {
	Record   domain.ProjectSchedulerRecord
	Triggers []domain.SchedulerTrigger
	// Reschedule recomputes the trigger next-fire times from the commit instant.
	// A scheduler resuming from disabled skips the ticks it missed while paused;
	// one that was already enabled keeps the times trigger replacement chose.
	Reschedule bool
}

// SchedulerReconcilePlan is the read-only result of reconciling a project's
// schedulers against the spec. The apply commits Writes in the same transaction
// as the project revision, so a crash can never leave a scheduler disabled while
// the spec asked for it enabled. A scheduler that dropped out of the spec is
// reported in Changes; the commit disables it through the SchedulerIDs sweep
// rather than through a separate removal write.
type SchedulerReconcilePlan struct {
	Changes   []Change
	Unchanged bool
	Writes    []SchedulerReconcileWrite
}

// ProjectApplyCommit is the single write transaction of a project apply. The
// revision row is appended before it, but every child row (agents, volume links,
// schedulers) and the current_revision pointer commit here together, so a crash
// can never expose a revision whose children were only partly written.
type ProjectApplyCommit struct {
	Project  domain.ProjectRecord
	Revision int64
	Agents   []domain.ProjectAgentRecord
	// VolumeLinks is the complete spec-key-to-volume mapping this apply commits.
	// The volume records are created before the transaction, but the mapping is
	// replaced inside it: a failed apply must leave the previous revision's
	// volumes in place. A nil map clears every link, matching a spec without
	// volumes.
	VolumeLinks map[string]domain.ProjectVolumeLink
	// Schedulers is the set of scheduler rows this apply changes. It is not the
	// full spec set: PlanSchedulerReconcile leaves unchanged schedulers out.
	Schedulers []SchedulerReconcileWrite
	// SchedulerIDs is every scheduler the spec declares, changed or not. The
	// commit disables enabled rows outside this set, so the committed enabled
	// set is authoritative even when the plan raced another apply; a scheduler
	// that dropped out of the spec is simply outside this set.
	SchedulerIDs []string
}

// ProjectApplyResult is the committed state of a project apply.
type ProjectApplyResult struct {
	Project    domain.ProjectRecord
	Agents     []domain.ProjectAgentRecord
	Schedulers []domain.ProjectSchedulerRecord
}

// PlanSchedulerReconcile reads the current scheduler state and returns the
// writes an apply must commit. It performs no writes and no scheduler refresh:
// the caller commits the plan and refreshes the scheduler controller afterwards.
func PlanSchedulerReconcile(ctx context.Context, store ReconcileSchedulerStore, req ReconcileSchedulersRequest) (SchedulerReconcilePlan, error) {
	if store == nil {
		return SchedulerReconcilePlan{}, fmt.Errorf("config store is required")
	}
	plan, currentByID, err := planCurrentSchedulers(ctx, store, req)
	if err != nil {
		return plan, err
	}
	removedChanges, removedUnchanged, err := planRemovedSchedulers(ctx, store, req, currentByID)
	if err != nil {
		return plan, err
	}
	plan.Changes = append(plan.Changes, removedChanges...)
	if !removedUnchanged {
		plan.Unchanged = false
	}
	return plan, nil
}

// planCurrentSchedulers plans each scheduler present in req.Schedulers and
// returns the schedulers seen so planRemovedSchedulers can identify the ones
// that dropped out of the spec.
func planCurrentSchedulers(ctx context.Context, store ReconcileSchedulerStore, req ReconcileSchedulersRequest) (SchedulerReconcilePlan, map[string]domain.ProjectSchedulerRecord, error) {
	schedulers := req.Schedulers
	currentByID := make(map[string]domain.ProjectSchedulerRecord, len(schedulers))
	definitionsByID := make(map[string]domain.Scheduler, len(req.Definitions))
	for _, definition := range req.Definitions {
		definitionsByID[definition.Summary.ID] = definition
	}
	plan := SchedulerReconcilePlan{Unchanged: true}
	for _, scheduler := range schedulers {
		currentByID[scheduler.SchedulerID] = scheduler
		existing, found, err := projectSchedulerIfExists(ctx, store, scheduler.ProjectID, scheduler.SchedulerID)
		if err != nil {
			return plan, currentByID, fmt.Errorf("load project scheduler %s/%s: %w", scheduler.ProjectID, scheduler.SchedulerID, err)
		}
		definition, ok := definitionsByID[scheduler.ID]
		if !ok {
			return plan, currentByID, fmt.Errorf("scheduler definition %s for scheduler %s is missing", scheduler.ID, scheduler.SchedulerID)
		}
		var existingScheduler domain.Scheduler
		if found {
			existingScheduler, err = store.GetScheduler(ctx, definition.Summary.ID)
			if err != nil {
				return plan, currentByID, fmt.Errorf("load scheduler %s: %w", definition.Summary.ID, err)
			}
		}
		if found && SchedulerRecordUnchanged(existing, scheduler) && SchedulerDefinitionUnchanged(existingScheduler, definition) {
			plan.Changes = append(plan.Changes, Change{
				Action:       ChangeActionUnchanged,
				ResourceType: "scheduler",
				ResourceID:   scheduler.ID,
				Name:         scheduler.AgentName,
			})
			continue
		}
		plan.Writes = append(plan.Writes, SchedulerReconcileWrite{
			Record:     scheduler,
			Triggers:   definition.Triggers,
			Reschedule: found && !existing.Enabled && scheduler.Enabled,
		})
		action := SchedulerChangeAction(existing, found, scheduler)
		schedulerAction := SchedulerDefinitionChangeAction(existingScheduler, found, definition)
		if schedulerAction != ChangeActionUnchanged {
			action = schedulerAction
		}
		if action != ChangeActionUnchanged {
			plan.Unchanged = false
		}
		plan.Changes = append(plan.Changes, Change{
			Action:       action,
			ResourceType: "scheduler",
			ResourceID:   scheduler.ID,
			Name:         scheduler.AgentName,
		})
	}
	return plan, currentByID, nil
}

// planRemovedSchedulers reports every project scheduler that is no longer
// present in currentByID (i.e. dropped from the project spec). The commit
// disables those rows through its authoritative SchedulerIDs sweep; this
// function only produces the change report.
func planRemovedSchedulers(ctx context.Context, store ReconcileSchedulerStore, req ReconcileSchedulersRequest, currentByID map[string]domain.ProjectSchedulerRecord) ([]Change, bool, error) {
	existingSchedulers, err := store.ListProjectSchedulers(ctx, req.Project.ID)
	if err != nil {
		return nil, false, fmt.Errorf("list project schedulers: %w", err)
	}
	changes := make([]Change, 0, len(existingSchedulers))
	unchanged := true
	for _, existing := range existingSchedulers {
		if _, ok := currentByID[existing.SchedulerID]; ok {
			continue
		}
		if !existing.Enabled {
			continue
		}
		unchanged = false
		changes = append(changes, Change{
			Action:       ChangeActionRemoved,
			ResourceType: "scheduler",
			ResourceID:   existing.ID,
			Name:         existing.AgentName,
			Message:      "disabled because the scheduler is no longer present in the project spec",
		})
	}
	return changes, unchanged, nil
}

func projectSchedulerIfExists(ctx context.Context, store ReconcileSchedulerStore, projectID, schedulerID string) (domain.ProjectSchedulerRecord, bool, error) {
	scheduler, err := store.GetProjectScheduler(ctx, projectID, schedulerID)
	if err == nil {
		return scheduler, true, nil
	}
	if errors.Is(err, domain.ErrNotFound) {
		return domain.ProjectSchedulerRecord{}, false, nil
	}
	return domain.ProjectSchedulerRecord{}, false, err
}

func SchedulerChangeAction(existing domain.ProjectSchedulerRecord, found bool, current domain.ProjectSchedulerRecord) string {
	if !found {
		return ChangeActionCreated
	}
	if SchedulerRecordUnchanged(existing, current) {
		return ChangeActionUnchanged
	}
	return ChangeActionUpdated
}

func SchedulerDefinitionChangeAction(existing domain.Scheduler, found bool, current domain.Scheduler) string {
	if !found {
		return ChangeActionCreated
	}
	if SchedulerDefinitionUnchanged(existing, current) {
		return ChangeActionUnchanged
	}
	return ChangeActionUpdated
}

func ProjectAgentChangeAction(existing domain.ProjectAgentRecord, found bool, current domain.ProjectAgentRecord) string {
	if !found {
		return ChangeActionCreated
	}
	if ProjectAgentRecordUnchanged(existing, current) {
		return ChangeActionUnchanged
	}
	return ChangeActionUpdated
}
