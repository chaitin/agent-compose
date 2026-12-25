package configstore

import (
	"context"
	"fmt"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/chaitin/agent-compose/ent/dao"
	"github.com/chaitin/agent-compose/ent/dao/event"
	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// exhaustedEventDeliveryReason is the terminal reason recorded for an event
// whose attempt budget was spent without a more specific delivery error.
const exhaustedEventDeliveryReason = "event delivery attempts exhausted"

// SetEventRetryPolicy overrides the topic-event delivery attempt budget and
// backoff. Composition sets it once from the daemon configuration; a zero
// field keeps the events package default.
func (s *ConfigStore) SetEventRetryPolicy(policy events.EventRetryPolicy) {
	if s == nil || s.eventStore == nil {
		return
	}
	s.retry = policy
}

// eventRetryPolicy returns the policy in effect. A store built without
// composition configuration (tests, FromDB callers) uses the defaults.
func (s *eventStore) eventRetryPolicy() events.EventRetryPolicy {
	if s == nil {
		return events.DefaultEventRetryPolicy().Normalized()
	}
	return s.retry.Normalized()
}

// claimedEventAttempts reports the attempt count stored for the claim this
// caller still holds. ok is false when the claim was lost to a cancel or
// another dispatcher, so the release must leave the row alone.
func (s *eventStore) claimedEventAttempts(ctx context.Context, eventID, claimID string) (attempts int, ok bool, err error) {
	entity, err := s.client.Event.Query().
		Where(
			event.EventIDEQ(eventID),
			event.ClaimIDEQ(claimID),
			event.DispatchStatusEQ(domain.TopicEventDispatchPublishing),
		).
		Select(event.FieldAttemptCount).
		Only(ctx)
	if err != nil {
		if dao.IsNotFound(err) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("query claimed event attempt count: %w", err)
	}
	return entity.AttemptCount, true, nil
}

// releaseEventClaimForRetry records a failed attempt. While the budget allows,
// it schedules the next claim with exponential backoff; the final failed
// attempt becomes a dead letter instead. A claim that is already gone (canceled
// or reclaimed by another dispatcher) is left alone and reported as lost, so a
// caller that prepared work for it does not treat its copy as settled.
//
// capacity marks a release the dispatcher could not attempt at all (a full
// bus, a scheduler still running): that is not a delivery failure, so the
// attempt the claim just spent is refunded instead of debited.
func (s *eventStore) releaseEventClaimForRetry(ctx context.Context, req events.ReleaseEventClaimRequest) error {
	attempts, ok, err := s.claimedEventAttempts(ctx, req.EventID, req.ClaimID)
	if err != nil {
		return err
	}
	if !ok {
		return s.lostClaim(ctx, "release event claim for retry", req.EventID)
	}
	policy := s.eventRetryPolicy()
	now := time.Now().UTC()
	if req.Capacity {
		return s.releaseClaimForCapacity(ctx, req, attempts)
	}
	if policy.AttemptsExhausted(attempts) {
		return s.deadLetterClaimedEvent(ctx, req.EventID, req.ClaimID, attempts, req.LastError)
	}
	nextAttemptAt := policy.NextAttemptAt(attempts, now)
	affected, err := s.client.Event.Update().
		Where(
			event.EventIDEQ(req.EventID),
			event.ClaimIDEQ(req.ClaimID),
			event.DispatchStatusEQ(domain.TopicEventDispatchPublishing),
			event.AttemptCountEQ(attempts),
		).
		SetDispatchStatus(domain.TopicEventDispatchRetrying).
		SetDispatchReason(req.DispatchReason).
		SetClaimID("").
		SetClaimUntil(0).
		SetNextAttemptAt(domain.NonZeroTimeUnixMilli(nextAttemptAt)).
		SetLastError(strings.TrimSpace(req.LastError)).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("release event claim for retry: %w", err)
	}
	if affected == 0 {
		return s.lostClaim(ctx, "release event claim for retry", req.EventID)
	}
	s.notifyTopicEventsChanged(ctx, domain.TopicEventDispatchRetrying, req.EventID)
	return nil
}

// releaseClaimForCapacity gives the claim back after a release the dispatcher
// could not attempt. It rewrites the stored attempt count one lower, so a
// saturated bus or a long-running scheduler cannot dead-letter an event that
// was never delivered, while the policy backoff still spaces the attempts out.
func (s *eventStore) releaseClaimForCapacity(ctx context.Context, req events.ReleaseEventClaimRequest, attempts int) error {
	policy := s.eventRetryPolicy()
	update := s.client.Event.Update().
		Where(
			event.EventIDEQ(req.EventID),
			event.ClaimIDEQ(req.ClaimID),
			event.DispatchStatusEQ(domain.TopicEventDispatchPublishing),
			event.AttemptCountEQ(attempts),
		).
		SetDispatchStatus(domain.TopicEventDispatchRetrying).
		SetDispatchReason(req.DispatchReason).
		SetClaimID("").
		SetClaimUntil(0).
		SetNextAttemptAt(domain.NonZeroTimeUnixMilli(policy.NextAttemptAt(attempts, time.Now().UTC()))).
		SetLastError(strings.TrimSpace(req.LastError))
	if attempts > 0 {
		update = update.SetAttemptCount(attempts - 1)
	}
	affected, err := update.Save(ctx)
	if err != nil {
		return fmt.Errorf("release event claim for capacity: %w", err)
	}
	if affected == 0 {
		return s.lostClaim(ctx, "release event claim for capacity", req.EventID)
	}
	s.notifyTopicEventsChanged(ctx, domain.TopicEventDispatchRetrying, req.EventID)
	return nil
}

// deadLetterClaimedEvent is the terminal transition for the last allowed
// attempt: it stamps dead_letter_at together with the failure that ended the
// budget and clears the claim so the event is never offered again.
func (s *eventStore) deadLetterClaimedEvent(ctx context.Context, eventID, claimID string, attempts int, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = exhaustedEventDeliveryReason
	}
	affected, err := s.client.Event.Update().
		Where(
			event.EventIDEQ(eventID),
			event.ClaimIDEQ(claimID),
			event.DispatchStatusEQ(domain.TopicEventDispatchPublishing),
			event.AttemptCountEQ(attempts),
		).
		SetDispatchStatus(domain.TopicEventDispatchDeadLetter).
		SetDispatchReason(domain.EventDispatchReasonAttemptsExhausted).
		SetClaimID("").
		SetClaimUntil(0).
		SetNextAttemptAt(0).
		SetLastError(reason).
		SetDeadLetterAt(time.Now().UTC().UnixMilli()).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("dead-letter event claim: %w", err)
	}
	if affected == 0 {
		return s.lostClaim(ctx, "dead-letter event claim", eventID)
	}
	s.notifyTopicEventsChanged(ctx, domain.TopicEventDispatchDeadLetter, eventID)
	return nil
}

// deadLetterExhaustedEvent moves an event whose attempt budget is already
// spent to dead_letter. ClaimEvent calls it when the budget guard refuses a
// claim, which also converges rows that exhausted their budget before the
// guard existed: they would otherwise stay dispatchable forever. The update is
// fenced by attempt_count and an expired claim, so a worker still delivering
// the final attempt is left to finish and dead-letter its own claim.
func (s *eventStore) deadLetterExhaustedEvent(ctx context.Context, eventID string, now time.Time) error {
	nowMillis := now.UTC().UnixMilli()
	affected, err := s.client.Event.Update().
		Where(
			event.EventIDEQ(eventID),
			event.DispatchStatusIn(
				domain.TopicEventDispatchPending,
				domain.TopicEventDispatchRetrying,
				domain.TopicEventDispatchPublishing,
			),
			event.AttemptCountGTE(s.eventRetryPolicy().MaxAttempts),
			event.Or(event.ClaimUntilEQ(0), event.ClaimUntilLTE(nowMillis)),
		).
		SetDispatchStatus(domain.TopicEventDispatchDeadLetter).
		SetDispatchReason(domain.EventDispatchReasonAttemptsExhausted).
		SetClaimID("").
		SetClaimUntil(0).
		SetNextAttemptAt(0).
		SetDeadLetterAt(nowMillis).
		Modify(func(u *entsql.UpdateBuilder) {
			// Kept as SQL: the terminal transition keeps the delivery error the
			// final attempt recorded and only falls back to the budget reason
			// when no error was stored; ent setters take a literal value only.
			u.Set(event.FieldLastError, entsql.Expr(
				"CASE WHEN TRIM(COALESCE(last_error, '')) = '' THEN ? ELSE last_error END",
				exhaustedEventDeliveryReason,
			))
		}).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("dead-letter exhausted event: %w", err)
	}
	if affected > 0 {
		s.notifyTopicEventsChanged(ctx, domain.TopicEventDispatchDeadLetter, eventID)
	}
	return nil
}
