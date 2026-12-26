package configstore

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// TopicEventChange describes a committed persistent topic event creation or
// dispatch state/reason transition. ProjectIDs is the sorted, deduplicated set
// of nonempty confirmed recipients, including the publisher when known.
type TopicEventChange struct {
	EventID            string
	PublisherType      string
	PublisherProjectID string
	PublisherRunID     string
	DispatchStatus     string
	ProjectIDs         []string
}

// SetTopicEventObserver installs the daemon's post-commit topic event change
// observer and an optional activity probe. When active returns false (for
// example before the first matching subscription in an epoch), post-commit routing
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
		ProjectIDs:         []string{publisherProjectID},
	})
}

// Read the publisher and confirmed recipients together after commit. The
// status belongs to this transition, not to a potentially newer database row.
func (s *eventStore) notifyTopicEventsChanged(ctx context.Context, status string, eventIDs ...string) {
	observer := s.activeTopicEventObserver()
	if observer == nil || len(eventIDs) == 0 {
		return
	}
	changes, err := s.topicEventRoutes(ctx, eventIDs)
	if err != nil {
		slog.WarnContext(ctx, "load topic event notification routes", "count", len(eventIDs), "error", err)
		return
	}
	for _, change := range changes {
		if len(change.ProjectIDs) == 0 {
			continue
		}
		change.DispatchStatus = status
		slices.Sort(change.ProjectIDs)
		change.ProjectIDs = slices.Compact(change.ProjectIDs)
		observer(change)
	}
}

func (s *eventStore) topicEventRoutes(ctx context.Context, ids []string) ([]TopicEventChange, error) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	// Kept as SQL: one consistent read of publisher and distinct delivery projects,
	// including events that have not yet been delivered to any scheduler.
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT e.sequence, e.id, e.publisher_type,
  e.publisher_project_id, e.publisher_run_id, COALESCE(s.project_id, '')
  FROM event e
  LEFT JOIN event_delivery d ON d.event_id = e.id AND d.scheduler_run_id <> ''
  LEFT JOIN project_scheduler s ON s.id = d.scheduler_id
  WHERE e.id IN (`+placeholders(len(ids))+`) ORDER BY e.sequence`, args...)
	if err != nil {
		return nil, fmt.Errorf("query event routing: %w", err)
	}
	defer func() { _ = rows.Close() }()
	changes := make([]TopicEventChange, 0, len(ids))
	for rows.Next() {
		var sequence int64
		var change TopicEventChange
		var recipient string
		if err := rows.Scan(&sequence, &change.EventID, &change.PublisherType, &change.PublisherProjectID, &change.PublisherRunID, &recipient); err != nil {
			return nil, fmt.Errorf("scan event routing: %w", err)
		}
		if len(changes) == 0 || changes[len(changes)-1].EventID != change.EventID {
			change.PublisherProjectID = strings.TrimSpace(change.PublisherProjectID)
			if change.PublisherProjectID != "" {
				change.ProjectIDs = []string{change.PublisherProjectID}
			}
			changes = append(changes, change)
		}
		if projectID := strings.TrimSpace(recipient); projectID != "" {
			current := &changes[len(changes)-1]
			current.ProjectIDs = append(current.ProjectIDs, projectID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate event routing: %w", err)
	}
	return changes, nil
}
