package schedulers

import (
	"context"
	"log/slog"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

type SchedulerStore interface {
	// MarkSchedulerTriggerFired advances a trigger's fire state only when its
	// stored next_fire_at still equals the mark's expected value. It reports
	// whether this caller won, so a collector that lost the race can drop the
	// tick instead of dispatching the same due time twice.
	MarkSchedulerTriggerFired(ctx context.Context, mark SchedulerFireMark) (bool, error)
	GetScheduler(ctx context.Context, schedulerID string) (domain.Scheduler, error)
}

// SchedulerFireMark is one due-time transition for a scheduler trigger. The
// expected next_fire_at is the compare-and-swap value the collector read; the
// stored trigger advances to next_fire_at only when it still matches.
type SchedulerFireMark struct {
	SchedulerID        string
	TriggerID          string
	ExpectedNextFireAt time.Time
	LastFiredAt        time.Time
	NextFireAt         time.Time
}

type SchedulerDependencies struct {
	RootCtx       context.Context
	Wake          <-chan struct{}
	Store         SchedulerStore
	Snapshot      func() map[string]domain.Scheduler
	ReplaceCached func(map[string]domain.Scheduler)
	Run           func(ctx context.Context, req RunTriggerRequest, triggerEventAck ...func(context.Context) error) (domain.SchedulerRunSummary, error)
	RunTimeout    func(time.Duration) time.Duration
}

type Scheduler struct {
	deps SchedulerDependencies
}

func NewScheduler(deps SchedulerDependencies) *Scheduler {
	if deps.RootCtx == nil {
		deps.RootCtx = context.Background()
	}
	return &Scheduler{deps: deps}
}

func (s *Scheduler) Loop() {
	for {
		jobs := s.CollectDue(time.Now().UTC())
		if len(jobs) > 0 {
			s.Dispatch(jobs)
			continue
		}

		nextFireAt, ok := s.NextFireAt()
		if !ok {
			select {
			case <-s.rootCtx().Done():
				return
			case <-s.deps.Wake:
				continue
			}
		}

		wait := time.Until(nextFireAt)
		if wait < 0 {
			wait = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-s.rootCtx().Done():
			StopTimer(timer)
			return
		case <-s.deps.Wake:
			StopTimer(timer)
			continue
		case <-timer.C:
		}
	}
}

func (s *Scheduler) Dispatch(jobs []ScheduledRun) {
	for _, job := range jobs {
		runCtx, cancel := context.WithTimeout(s.rootCtx(), s.runTimeoutFor(job.Scheduler, 0))
		go func(job ScheduledRun) {
			defer cancel()
			if _, err := s.deps.Run(runCtx, RunTriggerRequest{Scheduler: job.Scheduler, Trigger: &job.Trigger, PayloadJSON: job.PayloadJSON, Source: job.Source}); err != nil {
				slog.Warn("scheduler run failed", "scheduler_id", job.Scheduler.Summary.ID, "trigger_id", job.Trigger.ID, "trigger_kind", job.Trigger.Kind, "error", err)
			}
		}(job)
	}
}

func (s *Scheduler) NextFireAt() (time.Time, bool) {
	var nextFireAt time.Time
	for _, scheduler := range s.snapshot() {
		if !scheduler.Summary.Enabled {
			continue
		}
		for _, trigger := range scheduler.Triggers {
			if !trigger.Enabled || !TriggerUsesSchedule(trigger.Kind) || trigger.NextFireAt.IsZero() {
				continue
			}
			if nextFireAt.IsZero() || trigger.NextFireAt.Before(nextFireAt) {
				nextFireAt = trigger.NextFireAt
			}
		}
	}
	if nextFireAt.IsZero() {
		return time.Time{}, false
	}
	return nextFireAt, true
}

func (s *Scheduler) CollectDue(now time.Time) []ScheduledRun {
	scheduled, updatedSchedulers, scheduleErrs := CollectDueScheduledRuns(s.snapshot(), now)
	for _, item := range scheduleErrs {
		slog.Warn("failed to compute next scheduler fire time", "scheduler_id", item.SchedulerID, "trigger_id", item.TriggerID, "trigger_kind", item.TriggerKind, "error", item.Err)
	}
	if len(scheduled) == 0 {
		return scheduled
	}
	if s.deps.Store == nil {
		// Without a store there is no fire mark to persist, but the in-memory
		// schedule still advances: otherwise the loop re-dispatches the same
		// due tick forever.
		if s.deps.ReplaceCached != nil && len(updatedSchedulers) > 0 {
			s.deps.ReplaceCached(updatedSchedulers)
		}
		return scheduled
	}
	ctx := s.rootCtx()
	confirmed := make([]ScheduledRun, 0, len(scheduled))
	cached := make(map[string]domain.Scheduler, len(scheduled))
	for _, job := range scheduled {
		schedulerID := job.Scheduler.Summary.ID
		fired, err := s.deps.Store.MarkSchedulerTriggerFired(ctx, SchedulerFireMark{
			SchedulerID:        schedulerID,
			TriggerID:          job.Trigger.ID,
			ExpectedNextFireAt: job.PreviousNextFireAt,
			LastFiredAt:        job.Trigger.LastFiredAt,
			NextFireAt:         job.Trigger.NextFireAt,
		})
		switch {
		case err != nil:
			// The fire state could not be persisted. Keep the tick: no other
			// path retries it, and dropping it here would lose the schedule.
			// A restart may replay the tick, which is the released tradeoff.
			slog.Warn("failed to persist scheduler fire state", "scheduler_id", schedulerID, "trigger_id", job.Trigger.ID, "trigger_kind", job.Trigger.Kind, "error", err)
			confirmed = append(confirmed, job)
			cached[schedulerID] = job.Scheduler
		case !fired:
			// Another collector, or a Refresh that raced us, already advanced
			// this trigger. Drop the duplicate tick and reload the schedule.
			if latest, loadErr := s.deps.Store.GetScheduler(ctx, schedulerID); loadErr == nil {
				cached[schedulerID] = latest
			} else {
				cached[schedulerID] = job.Scheduler
			}
		default:
			confirmed = append(confirmed, job)
			cached[schedulerID] = job.Scheduler
		}
	}
	if s.deps.ReplaceCached != nil && len(cached) > 0 {
		s.deps.ReplaceCached(cached)
	}
	return confirmed
}

func (s *Scheduler) snapshot() map[string]domain.Scheduler {
	if s.deps.Snapshot == nil {
		return nil
	}
	return s.deps.Snapshot()
}

func (s *Scheduler) rootCtx() context.Context {
	if s.deps.RootCtx == nil {
		return context.Background()
	}
	return s.deps.RootCtx
}

func (s *Scheduler) runTimeoutFor(scheduler domain.Scheduler, override time.Duration) time.Duration {
	return effectiveSchedulerRunTimeout(scheduler, override, s.deps.RunTimeout)
}

func StopTimer(timer *time.Timer) {
	if timer == nil {
		return
	}
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}
