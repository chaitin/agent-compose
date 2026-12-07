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
// attempt becomes a dead letter instead. The stored attempt count fences the
// update, so a claim another worker already reclaimed is left alone.
func (s *eventStore) releaseEventClaimForRetry(ctx context.Context, eventID, claimID, reason string) error {
	attempts, ok, err := s.claimedEventAttempts(ctx, eventID, claimID)
	if err != nil || !ok {
		return err
	}
	policy := s.eventRetryPolicy()
	now := time.Now().UTC()
	if policy.AttemptsExhausted(attempts) {
		return s.deadLetterClaimedEvent(ctx, eventID, claimID, attempts, reason)
	}
	nextAttemptAt := policy.NextAttemptAt(attempts, now)
	if _, err := s.client.Event.Update().
		Where(
			event.EventIDEQ(eventID),
			event.ClaimIDEQ(claimID),
			event.DispatchStatusEQ(domain.TopicEventDispatchPublishing),
			event.AttemptCountEQ(attempts),
		).
		SetDispatchStatus(domain.TopicEventDispatchRetrying).
		SetClaimID("").
		SetClaimUntil(0).
		SetNextAttemptAt(domain.NonZeroTimeUnixMilli(nextAttemptAt)).
		SetLastError(strings.TrimSpace(reason)).
		Save(ctx); err != nil {
		return fmt.Errorf("release event claim for retry: %w", err)
	}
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
	if _, err := s.client.Event.Update().
		Where(
			event.EventIDEQ(eventID),
			event.ClaimIDEQ(claimID),
			event.DispatchStatusEQ(domain.TopicEventDispatchPublishing),
			event.AttemptCountEQ(attempts),
		).
		SetDispatchStatus(domain.TopicEventDispatchDeadLetter).
		SetClaimID("").
		SetClaimUntil(0).
		SetNextAttemptAt(0).
		SetLastError(reason).
		SetDeadLetterAt(time.Now().UTC().UnixMilli()).
		Save(ctx); err != nil {
		return fmt.Errorf("dead-letter event claim: %w", err)
	}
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
	if _, err := s.client.Event.Update().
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
		Save(ctx); err != nil {
		return fmt.Errorf("dead-letter exhausted event: %w", err)
	}
	return nil
}
