package configstore

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/chaitin/agent-compose/ent/dao/event"
	"github.com/chaitin/agent-compose/pkg/events"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// TopicEventChange describes a committed persistent topic event creation or
// dispatch state/reason transition. ProjectIDs is the sorted, deduplicated set
// of confirmed project IDs eligible to receive the notification.
type TopicEventChange struct {
	EventID            string
	PublisherType      string
	PublisherProjectID string
	PublisherRunID     string
	DispatchStatus     string
	DispatchReason     string
	ProjectIDs         []string
}

// SetTopicEventObserver installs the daemon's post-commit topic event change
// observer and an optional activity probe. When active returns false (for
// example while no WatchEvents clients are subscribed), post-commit routing
// lookups are skipped completely.
func (s *ConfigStore) SetTopicEventObserver(observer func(TopicEventChange), active func() bool) {
	if s == nil || s.eventStore == nil {
		return
	}
	s.topicEventObserverMu.Lock()
	defer s.topicEventObserverMu.Unlock()
	s.topicEventObserver = observer
	s.topicEventObserverActive = active
}

func (s *eventStore) activeTopicEventObserver() func(TopicEventChange) {
	if s == nil {
		return nil
	}
	s.topicEventObserverMu.RLock()
	observer := s.topicEventObserver
	active := s.topicEventObserverActive
	s.topicEventObserverMu.RUnlock()
	if observer == nil {
		return nil
	}
	if active != nil && !active() {
		return nil
	}
	return observer
}

// notifyTopicEventCreated emits a post-commit notification for a newly stored
// event. New rows have no deliveries yet, so routing checks only the confirmed
// publisher project without querying event_delivery.
func (s *eventStore) notifyTopicEventCreated(item domain.TopicEventRecord) {
	observer := s.activeTopicEventObserver()
	if observer == nil {
		return
	}
	publisherProjectID := strings.TrimSpace(item.PublisherProjectID)
	if publisherProjectID == "" {
		return
	}
	observer(TopicEventChange{
		EventID:            item.ID,
		PublisherType:      item.PublisherType,
		PublisherProjectID: publisherProjectID,
		PublisherRunID:     item.PublisherRunID,
		DispatchStatus:     item.DispatchStatus,
		DispatchReason:     events.EffectiveDispatchReason(item.DispatchStatus, item.DispatchReason),
		ProjectIDs:         []string{publisherProjectID},
	})
}

func (s *eventStore) notifyTopicEventChanged(ctx context.Context, eventID string) {
	observer := s.activeTopicEventObserver()
	if observer == nil {
		return
	}
	eventID = strings.TrimSpace(eventID)
	if eventID == "" {
		return
	}
	entity, err := s.client.Event.Query().
		Select(
			event.FieldEventID,
			event.FieldPublisherType,
			event.FieldPublisherProjectID,
			event.FieldPublisherRunID,
			event.FieldDispatchStatus,
			event.FieldDispatchReason,
		).
		Where(event.EventIDEQ(eventID)).
		Only(ctx)
	if err != nil {
		slog.WarnContext(ctx, "load topic event metadata for observer", "event_id", eventID, "error", err)
		return
	}
	deliveryProjects, err := s.listEventDeliveryProjectIDs(ctx, eventID)
	if err != nil {
		slog.WarnContext(ctx, "load topic event delivery projects for observer", "event_id", eventID, "error", err)
		return
	}
	projectIDs := mergeConfirmedProjectIDs(entity.PublisherProjectID, deliveryProjects)
	if len(projectIDs) == 0 {
		return
	}
	observer(TopicEventChange{
		EventID:            entity.EventID,
		PublisherType:      entity.PublisherType,
		PublisherProjectID: strings.TrimSpace(entity.PublisherProjectID),
		PublisherRunID:     entity.PublisherRunID,
		DispatchStatus:     entity.DispatchStatus,
		DispatchReason:     events.EffectiveDispatchReason(entity.DispatchStatus, entity.DispatchReason),
		ProjectIDs:         projectIDs,
	})
}

func (s *eventStore) notifyTopicEventsChanged(ctx context.Context, eventIDs []string) {
	observer := s.activeTopicEventObserver()
	if observer == nil {
		return
	}
	ids := dedupedEventIDs(eventIDs)
	if len(ids) == 0 {
		return
	}
	entities, err := s.client.Event.Query().
		Select(
			event.FieldEventID,
			event.FieldPublisherType,
			event.FieldPublisherProjectID,
			event.FieldPublisherRunID,
			event.FieldDispatchStatus,
			event.FieldDispatchReason,
		).
		Where(event.EventIDIn(ids...)).
		Order(event.ByID()).
		All(ctx)
	if err != nil {
		slog.WarnContext(ctx, "load canceled topic events for observer", "count", len(ids), "error", err)
		return
	}
	if len(entities) == 0 {
		return
	}
	deliveryProjectsByEvent, err := s.listEventDeliveryProjectIDsBatch(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "load canceled topic event delivery projects for observer", "count", len(ids), "error", err)
		return
	}
	for _, entity := range entities {
		projectIDs := mergeConfirmedProjectIDs(entity.PublisherProjectID, deliveryProjectsByEvent[entity.EventID])
		if len(projectIDs) == 0 {
			continue
		}
		observer(TopicEventChange{
			EventID:            entity.EventID,
			PublisherType:      entity.PublisherType,
			PublisherProjectID: strings.TrimSpace(entity.PublisherProjectID),
			PublisherRunID:     entity.PublisherRunID,
			DispatchStatus:     entity.DispatchStatus,
			DispatchReason:     events.EffectiveDispatchReason(entity.DispatchStatus, entity.DispatchReason),
			ProjectIDs:         projectIDs,
		})
	}
}

func (s *eventStore) listEventDeliveryProjectIDs(ctx context.Context, eventID string) ([]string, error) {
	// Kept as SQL: DISTINCT join between event_delivery and project_scheduler.
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT s.project_id
		FROM event_delivery d
		JOIN project_scheduler s ON s.id = d.scheduler_id
		WHERE d.event_id = ? AND d.scheduler_run_id <> '' AND s.project_id <> ''
		ORDER BY s.project_id ASC`, eventID)
	if err != nil {
		return nil, fmt.Errorf("query event delivery projects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var projects []string
	for rows.Next() {
		var projectID string
		if err := rows.Scan(&projectID); err != nil {
			return nil, fmt.Errorf("scan event delivery project: %w", err)
		}
		projects = append(projects, projectID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate event delivery projects: %w", err)
	}
	return projects, nil
}

func (s *eventStore) listEventDeliveryProjectIDsBatch(ctx context.Context, eventIDs []string) (map[string][]string, error) {
	result := make(map[string][]string)
	if len(eventIDs) == 0 {
		return result, nil
	}
	args := make([]any, len(eventIDs))
	for i, id := range eventIDs {
		args[i] = id
	}
	// Kept as SQL: DISTINCT join between event_delivery and project_scheduler for batched event ids.
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT d.event_id, s.project_id
		FROM event_delivery d
		JOIN project_scheduler s ON s.id = d.scheduler_id
		WHERE d.event_id IN (`+placeholders(len(eventIDs))+`) AND d.scheduler_run_id <> '' AND s.project_id <> ''
		ORDER BY d.event_id ASC, s.project_id ASC`, args...)
	if err != nil {
		return nil, fmt.Errorf("query batched event delivery projects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var eventID, projectID string
		if err := rows.Scan(&eventID, &projectID); err != nil {
			return nil, fmt.Errorf("scan batched event delivery project: %w", err)
		}
		result[eventID] = append(result[eventID], projectID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate batched event delivery projects: %w", err)
	}
	return result, nil
}

func mergeConfirmedProjectIDs(publisherProjectID string, deliveryProjects []string) []string {
	seen := make(map[string]struct{}, len(deliveryProjects)+1)
	projects := make([]string, 0, len(deliveryProjects)+1)
	if trimmed := strings.TrimSpace(publisherProjectID); trimmed != "" {
		seen[trimmed] = struct{}{}
		projects = append(projects, trimmed)
	}
	for _, projectID := range deliveryProjects {
		trimmed := strings.TrimSpace(projectID)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		projects = append(projects, trimmed)
	}
	slices.Sort(projects)
	return projects
}
