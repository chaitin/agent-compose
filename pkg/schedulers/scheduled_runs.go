package schedulers

import (
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

type ScheduledRun struct {
	Scheduler domain.Scheduler
	Trigger   domain.SchedulerTrigger
	// PreviousNextFireAt is the stored next_fire_at the collector read. The
	// fire mark compares against it so a concurrent collector cannot dispatch
	// the same due time twice.
	PreviousNextFireAt time.Time
	PayloadJSON        string
	Source             string
}

type ScheduleError struct {
	SchedulerID string
	TriggerID   string
	TriggerKind string
	Err         error
}

func CollectDueScheduledRuns(items map[string]domain.Scheduler, now time.Time) ([]ScheduledRun, map[string]domain.Scheduler, []ScheduleError) {
	jobs := make([]ScheduledRun, 0)
	updatedSchedulers := make(map[string]domain.Scheduler)
	var errs []ScheduleError
	for id, scheduler := range items {
		if !scheduler.Summary.Enabled {
			continue
		}
		updated := false
		for index := range scheduler.Triggers {
			trigger := &scheduler.Triggers[index]
			if !trigger.Enabled || !TriggerUsesSchedule(trigger.Kind) || trigger.NextFireAt.IsZero() || trigger.NextFireAt.After(now) {
				continue
			}
			fireAt := trigger.NextFireAt
			nextFireAt, err := SchedulerTriggerNextFireAt(now, *trigger, true)
			if err != nil {
				errs = append(errs, ScheduleError{
					SchedulerID: scheduler.Summary.ID,
					TriggerID:   trigger.ID,
					TriggerKind: trigger.Kind,
					Err:         err,
				})
				continue
			}
			trigger.LastFiredAt = now
			trigger.NextFireAt = nextFireAt
			jobs = append(jobs, ScheduledRun{
				Scheduler:          CloneScheduler(scheduler),
				Trigger:            *trigger,
				PreviousNextFireAt: fireAt,
				PayloadJSON:        "",
				Source:             SchedulerTriggerSource(*trigger),
			})
			updated = true
		}
		if updated {
			updatedSchedulers[id] = CloneScheduler(scheduler)
		}
	}
	return jobs, updatedSchedulers, errs
}

func CloneScheduler(item domain.Scheduler) domain.Scheduler {
	cloned := item
	if item.Triggers != nil {
		cloned.Triggers = append([]domain.SchedulerTrigger(nil), item.Triggers...)
	}
	if item.EnvItems != nil {
		cloned.EnvItems = append([]domain.SandboxEnvVar(nil), item.EnvItems...)
	}
	return cloned
}
