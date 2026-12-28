package configstore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/chaitin/agent-compose/ent/dao/event"
	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// lostClaim is the error a settlement reports when its update matched no row.
// A terminal settlement keeps the claim id that recorded it, so every
// acknowledgement of that same dispatch can be recognized as idempotent without
// rewriting the outcome: one dispatch can be acknowledged by several runs (every
// subscriber of the event). Reaching this function therefore means the row
// belongs to another claim generation, or a stop request cleared the claim. The
// caller must not act on its own copy in that case, even when the stored
// outcome happens to look like the one it wanted to record.
func (s *eventStore) lostClaim(ctx context.Context, verb, eventID string) error {
	if _, err := s.GetEvent(ctx, eventID); err != nil {
		return fmt.Errorf("%s: %w: %w", verb, err, events.ErrEventClaimLost)
	}
	return fmt.Errorf("%s: event %s claim lost: %w", verb, eventID, events.ErrEventClaimLost)
}

func (s *eventStore) eventSettledForClaim(ctx context.Context, eventID, claimID, status, dispatchReason string) (bool, error) {
	return s.client.Event.Query().
		Where(
			event.EventIDEQ(eventID),
			event.ClaimIDEQ(claimID),
			event.DispatchStatusEQ(status),
			event.DispatchReasonEQ(dispatchReason),
		).
		Exist(ctx)
}

type eventClaimSettlement struct {
	verb            string
	eventID         string
	claimID         string
	status          string
	dispatchReason  string
	checkIdempotent bool
}

// finishEventClaimSettlement completes a CAS settlement out of publishing_to_bus.
// When affected > 0 it emits the post-commit change hint; otherwise, if
// checkIdempotent is true, it accepts an already-settled identical outcome for
// the same claim without re-emitting, and reports ErrEventClaimLost otherwise.
func (s *eventStore) finishEventClaimSettlement(ctx context.Context, settled eventClaimSettlement, affected int) error {
	if affected > 0 {
		s.notifyTopicEventsChanged(ctx, settled.status, settled.eventID)
		return nil
	}
	if settled.checkIdempotent {
		alreadySettled, err := s.eventSettledForClaim(ctx, settled.eventID, settled.claimID, settled.status, settled.dispatchReason)
		if err != nil {
			return fmt.Errorf("%s: %w", settled.verb, err)
		}
		if alreadySettled {
			return nil
		}
	}
	return s.lostClaim(ctx, settled.verb, settled.eventID)
}

func (s *eventStore) MarkEventPublished(ctx context.Context, eventID, claimID string, dispatchedAt time.Time) error {
	eventID = strings.TrimSpace(eventID)
	claimID = strings.TrimSpace(claimID)
	if eventID == "" || claimID == "" {
		return fmt.Errorf("event id and claim id are required")
	}
	if dispatchedAt.IsZero() {
		dispatchedAt = time.Now().UTC()
	}
	affected, err := s.client.Event.Update().
		Where(
			event.EventIDEQ(eventID),
			event.ClaimIDEQ(claimID),
			event.DispatchStatusEQ(domain.TopicEventDispatchPublishing),
		).
		SetDispatchStatus(domain.TopicEventDispatchPublishedToBus).
		SetDispatchReason("").
		SetDispatchedAt(dispatchedAt.UTC().UnixMilli()).
		SetClaimUntil(0).
		SetLastError("").
		Save(ctx)
	if err != nil {
		return fmt.Errorf("mark event published: %w", err)
	}
	return s.finishEventClaimSettlement(ctx, eventClaimSettlement{
		verb:            "mark event published",
		eventID:         eventID,
		claimID:         claimID,
		status:          domain.TopicEventDispatchPublishedToBus,
		checkIdempotent: true,
	}, affected)
}

func (s *eventStore) ListDispatchableEvents(ctx context.Context, now time.Time, limit int) ([]domain.TopicEventRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	nowMillis := now.UTC().UnixMilli()
	entities, err := s.client.Event.Query().
		Where(
			event.DispatchStatusIn(
				domain.TopicEventDispatchPending,
				domain.TopicEventDispatchRetrying,
				domain.TopicEventDispatchPublishing,
			),
			event.Or(event.NextAttemptAtEQ(0), event.NextAttemptAtLTE(nowMillis)),
			event.Or(event.ClaimUntilEQ(0), event.ClaimUntilLTE(nowMillis)),
		).
		Order(event.ByID()).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query dispatchable events: %w", err)
	}
	return topicEventsFromEntities(entities), nil
}

func (s *eventStore) ClaimEvent(ctx context.Context, eventID, claimID string, now, until time.Time) (bool, error) {
	eventID = strings.TrimSpace(eventID)
	claimID = strings.TrimSpace(claimID)
	if eventID == "" || claimID == "" {
		return false, fmt.Errorf("event claim id is required")
	}
	nowMillis := now.UTC().UnixMilli()
	untilMillis := until.UTC().UnixMilli()
	policy := s.eventRetryPolicy()
	// Hot path: transition pending/retrying -> publishing_to_bus. This is a real
	// status change, so affected > 0 emits a post-commit observer notification.
	affected, err := s.client.Event.Update().
		Where(
			event.EventIDEQ(eventID),
			event.DispatchStatusIn(
				domain.TopicEventDispatchPending,
				domain.TopicEventDispatchRetrying,
			),
			event.Or(event.NextAttemptAtEQ(0), event.NextAttemptAtLTE(nowMillis)),
			event.Or(event.ClaimUntilEQ(0), event.ClaimUntilLTE(nowMillis)),
			// The attempt budget bounds claims, so an event whose budget is
			// spent is never delivered again.
			event.AttemptCountLT(policy.MaxAttempts),
		).
		SetDispatchStatus(domain.TopicEventDispatchPublishing).
		SetDispatchReason("").
		SetClaimID(claimID).
		SetClaimUntil(untilMillis).
		AddAttemptCount(1).
		SetLastError("").
		Save(ctx)
	if err != nil {
		return false, fmt.Errorf("claim event: %w", err)
	}
	if affected > 0 {
		s.notifyTopicEventsChanged(ctx, domain.TopicEventDispatchPublishing, eventID)
		return true, nil
	}
	// Stale publishing_to_bus reclaim: the visible status and reason do not
	// change, so this path deliberately does not emit a duplicate notification.
	affected, err = s.client.Event.Update().
		Where(
			event.EventIDEQ(eventID),
			event.DispatchStatusEQ(domain.TopicEventDispatchPublishing),
			event.Or(event.NextAttemptAtEQ(0), event.NextAttemptAtLTE(nowMillis)),
			event.Or(event.ClaimUntilEQ(0), event.ClaimUntilLTE(nowMillis)),
			event.AttemptCountLT(policy.MaxAttempts),
		).
		SetDispatchStatus(domain.TopicEventDispatchPublishing).
		SetDispatchReason("").
		SetClaimID(claimID).
		SetClaimUntil(untilMillis).
		AddAttemptCount(1).
		SetLastError("").
		Save(ctx)
	if err != nil {
		return false, fmt.Errorf("reclaim stale event: %w", err)
	}
	if affected > 0 {
		return true, nil
	}
	// The guard refused the claim. If the budget is what refused it, make the
	// refusal a terminal transition instead of leaving the event dispatchable
	// forever; rows that exhausted their budget before the guard existed are
	// converged here too.
	if err := s.deadLetterExhaustedEvent(ctx, eventID, now); err != nil {
		return false, err
	}
	return false, nil
}

func (s *eventStore) ReleaseEventClaim(ctx context.Context, req events.ReleaseEventClaimRequest) error {
	eventID := strings.TrimSpace(req.EventID)
	claimID := strings.TrimSpace(req.ClaimID)
	status := events.NormalizeDispatchStatus(req.Status)
	if eventID == "" || claimID == "" || status == "" || status == domain.TopicEventDispatchPublishing {
		return fmt.Errorf("event claim release requires event, claim, and status")
	}
	reason := strings.TrimSpace(req.LastError)
	dispatchReason := events.NormalizeDispatchReason(req.DispatchReason)
	if status == domain.TopicEventDispatchRetrying {
		// Retry timing is derived from the stored attempt count, so the
		// dispatcher cannot pick a fixed delay.
		return s.releaseEventClaimForRetry(ctx, events.ReleaseEventClaimRequest{
			EventID:        eventID,
			ClaimID:        claimID,
			Status:         status,
			DispatchReason: dispatchReason,
			LastError:      reason,
			Capacity:       req.Capacity,
		})
	}
	// A terminal release keeps its claim id so a replay of the same release
	// still matches the row. A pending release hands the claim back and clears
	// it, so the next dispatch pass starts from an unclaimed row.
	settledClaimID := ""
	if status != domain.TopicEventDispatchPending {
		settledClaimID = claimID
	}
	switch status {
	case domain.TopicEventDispatchPending, domain.TopicEventDispatchPublishedToBus:
		dispatchReason = ""
	case domain.TopicEventDispatchNoSubscriber:
		if dispatchReason == "" {
			dispatchReason = domain.EventDispatchReasonNoSubscriber
		}
	case domain.TopicEventDispatchCanceled:
		if dispatchReason == "" {
			dispatchReason = domain.EventDispatchReasonCanceledByCaller
		}
	}
	nowMillis := time.Now().UTC().UnixMilli()
	update := s.client.Event.Update().
		Where(
			event.EventIDEQ(eventID),
			event.ClaimIDEQ(claimID),
			event.DispatchStatusEQ(domain.TopicEventDispatchPublishing),
		).
		SetDispatchStatus(status).
		SetDispatchReason(dispatchReason).
		SetClaimID(settledClaimID).
		SetClaimUntil(0).
		SetNextAttemptAt(0).
		SetLastError(reason)
	if status == domain.TopicEventDispatchDeadLetter {
		// Terminal failures keep when they left the queue; permanently failed
		// events (invalid payload, deleted target) arrive here directly.
		update = update.SetDeadLetterAt(nowMillis)
	}
	affected, err := update.Save(ctx)
	if err != nil {
		return fmt.Errorf("release event claim: %w", err)
	}
	return s.finishEventClaimSettlement(ctx, eventClaimSettlement{
		verb:            "release event claim",
		eventID:         eventID,
		claimID:         claimID,
		status:          status,
		dispatchReason:  dispatchReason,
		checkIdempotent: settledClaimID != "",
	}, affected)
}

func (s *eventStore) MarkEventNoSubscriber(ctx context.Context, eventID, claimID string, dispatchedAt time.Time) error {
	eventID = strings.TrimSpace(eventID)
	claimID = strings.TrimSpace(claimID)
	if eventID == "" || claimID == "" {
		return fmt.Errorf("event id and claim id are required")
	}
	if dispatchedAt.IsZero() {
		dispatchedAt = time.Now().UTC()
	}
	affected, err := s.client.Event.Update().
		Where(
			event.EventIDEQ(eventID),
			event.ClaimIDEQ(claimID),
			event.DispatchStatusEQ(domain.TopicEventDispatchPublishing),
		).
		SetDispatchStatus(domain.TopicEventDispatchNoSubscriber).
		SetDispatchReason(domain.EventDispatchReasonNoSubscriber).
		SetDispatchedAt(dispatchedAt.UTC().UnixMilli()).
		SetClaimUntil(0).
		SetLastError("").
		Save(ctx)
	if err != nil {
		return fmt.Errorf("mark event no subscriber: %w", err)
	}
	return s.finishEventClaimSettlement(ctx, eventClaimSettlement{
		verb:            "mark event no subscriber",
		eventID:         eventID,
		claimID:         claimID,
		status:          domain.TopicEventDispatchNoSubscriber,
		dispatchReason:  domain.EventDispatchReasonNoSubscriber,
		checkIdempotent: true,
	}, affected)
}

// CancelEventDispatch withdraws events in eventIDs that have not finished
// dispatching so the dispatcher will not claim them or start new runs.
//
// Pending and retrying rows, and publishing_to_bus rows whose claim has already
// expired, transition to canceled with their claim cleared. A publishing_to_bus
// row with an active claim (claim_until > now) is left untouched and counted in
// flight. Its worker may be creating a delivery at this moment, and clearing an
// active claim would not recall a bus message a subscriber already has; the
// caller repeats the request after the claim expires, when the event either
// reached a final status or is stale and cancelable.
//
// An expired claim is claim_until <= now, the same boundary ListDispatchableEvents
// and ClaimEvent use, so the cancel withdraws exactly the rows the dispatcher
// could otherwise reclaim. Ack, NoSubscriber, and Retry are keyed by claim_id,
// so once the cancel clears it a late worker cannot move the canceled row on.
func (s *eventStore) CancelEventDispatch(ctx context.Context, eventIDs []string, reason string) (domain.EventDispatchCancellation, error) {
	ids := dedupedEventIDs(eventIDs)
	if len(ids) == 0 {
		return domain.EventDispatchCancellation{}, nil
	}
	idList := placeholders(len(ids))
	nowMillis := time.Now().UTC().UnixMilli()
	reason = strings.TrimSpace(reason)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.EventDispatchCancellation{}, fmt.Errorf("begin cancel event dispatch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	waitingArgs := make([]any, 0, len(ids)+5)
	waitingArgs = append(waitingArgs, domain.TopicEventDispatchCanceled, domain.EventDispatchReasonCanceledByCaller, reason)
	for _, id := range ids {
		waitingArgs = append(waitingArgs, id)
	}
	waitingArgs = append(waitingArgs, domain.TopicEventDispatchPending, domain.TopicEventDispatchRetrying)
	// Kept as SQL: the IN list is built dynamically and RETURNING id collects
	// the exact transitioned rows for post-commit observer emission.
	waitingIDs, err := cancelEventRows(ctx, tx, `UPDATE event
		SET dispatch_status = ?, dispatch_reason = ?, last_error = ?, claim_id = '', claim_until = 0, next_attempt_at = 0
		WHERE id IN (`+idList+`) AND dispatch_status IN (?, ?)
		RETURNING id`, waitingArgs...)
	if err != nil {
		return domain.EventDispatchCancellation{}, fmt.Errorf("cancel event dispatch: %w", err)
	}

	// The stale claim is the same row shape, but the CAS must also fence off a
	// dispatcher that reclaimed the event between ListDispatchableEvents and
	// this update: ClaimEvent moves claim_until past now, so the row survives
	// and the count below reports it in flight.
	staleArgs := make([]any, 0, len(ids)+5)
	staleArgs = append(staleArgs, domain.TopicEventDispatchCanceled, domain.EventDispatchReasonCanceledByCaller, reason)
	for _, id := range ids {
		staleArgs = append(staleArgs, id)
	}
	staleArgs = append(staleArgs, domain.TopicEventDispatchPublishing, nowMillis)
	// Kept as SQL: same dynamic IN list and RETURNING id requirement as above.
	staleIDs, err := cancelEventRows(ctx, tx, `UPDATE event
		SET dispatch_status = ?, dispatch_reason = ?, last_error = ?, claim_id = '', claim_until = 0, next_attempt_at = 0
		WHERE id IN (`+idList+`) AND dispatch_status = ? AND claim_until <= ?
		RETURNING id`, staleArgs...)
	if err != nil {
		return domain.EventDispatchCancellation{}, fmt.Errorf("cancel stale event dispatch: %w", err)
	}

	// A claim_until of 0 counts as stale: ListDispatchableEvents admits it, so
	// the event is queued for another loop rather than held by a live worker.
	// After the stale CAS above, a leftover stale row means a dispatch loop
	// reclaimed it concurrently and the caller must retry.
	countArgs := make([]any, 0, len(ids)+3)
	countArgs = append(countArgs, nowMillis, nowMillis)
	for _, id := range ids {
		countArgs = append(countArgs, id)
	}
	countArgs = append(countArgs, domain.TopicEventDispatchPublishing)
	var inFlight, stale int
	// Kept as SQL: the CASE aggregate splits publishing claims by claim_until.
	if err := tx.QueryRowContext(ctx, `SELECT
			COALESCE(SUM(CASE WHEN claim_until >  ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN claim_until <= ? THEN 1 ELSE 0 END), 0)
		FROM event WHERE id IN (`+idList+`) AND dispatch_status = ?`,
		countArgs...).Scan(&inFlight, &stale); err != nil {
		return domain.EventDispatchCancellation{}, fmt.Errorf("count in-flight events: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return domain.EventDispatchCancellation{}, fmt.Errorf("commit cancel event dispatch: %w", err)
	}

	transitioned := make([]string, 0, len(waitingIDs)+len(staleIDs))
	transitioned = append(transitioned, waitingIDs...)
	transitioned = append(transitioned, staleIDs...)
	if len(transitioned) > 0 {
		s.notifyTopicEventsChanged(ctx, domain.TopicEventDispatchCanceled, transitioned...)
	}
	return domain.EventDispatchCancellation{Canceled: len(transitioned), InFlight: inFlight, Stale: stale}, nil
}

// cancelEventRows executes one RETURNING id update on tx and fully drains and
// closes rows before returning, keeping the pinned transaction connection idle
// for the next statement on PostgreSQL (pgx).
func cancelEventRows(ctx context.Context, tx *sql.Tx, query string, args ...any) (ids []string, err error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			return nil, scanErr
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}
