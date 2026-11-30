package configstore

import (
	"context"
	"fmt"
	"strings"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// ListProjectRunMessagesPage seeks after a persisted position. Sandbox pages
// group messages by run instead of re-sorting all messages by their timestamps.
func (s *projectStore) ListProjectRunMessagesPage(ctx context.Context, runID, sandboxID string, after domain.RunMessagePosition, limit int) ([]domain.RunMessageRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	where, order := `r.sandbox_id = ?`, `r.created_at, r.run_id, e.seq`
	args := []any{strings.TrimSpace(sandboxID)}
	if runID = strings.TrimSpace(runID); runID != "" {
		where, order, args = `r.run_id = ?`, `e.seq`, []any{runID}
		if after.RunID != "" {
			where += ` AND e.seq > ?`
			args = append(args, after.Sequence)
		}
	} else if after.RunID != "" {
		// Seek inside the boundary run separately. A cross-run OR would stop
		// the event index from seeking directly past its previous messages.
		current, err := s.queryRunMessages(ctx, `r.sandbox_id = ? AND r.run_id = ? AND r.created_at = ? AND e.seq > ?`,
			`e.seq`, []any{strings.TrimSpace(sandboxID), after.RunID, after.RunCreatedAt.Unix(), after.Sequence}, limit)
		if err != nil || len(current) == limit {
			return current, err
		}
		where += ` AND (r.created_at, r.run_id) > (?, ?)`
		args = append(args, after.RunCreatedAt.Unix(), after.RunID)
		next, err := s.queryRunMessages(ctx, where, order, args, limit-len(current))
		if err != nil {
			return nil, err
		}
		return append(current, next...), nil
	}
	return s.queryRunMessages(ctx, where, order, args, limit)
}

func (s *projectStore) queryRunMessages(ctx context.Context, where, order string, args []any, limit int) ([]domain.RunMessageRecord, error) {
	args = append(args, limit)
	// Kept as SQL: join the sandbox's run index to its per-run event sequences.
	rows, err := s.db.QueryContext(ctx, `SELECT e.id, e.run_id, e.seq, e.kind, e.text, e.agent, e.name, e.payload_json, e.success, e.exit_code, e.stop_reason, e.created_at, e.log_seq, r.created_at
		FROM project_run r JOIN project_run_event e ON e.run_id = r.run_id
		WHERE `+where+` AND e.kind IN ('user_message', 'agent_message')
		ORDER BY `+order+` LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("list run messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var messages []domain.RunMessageRecord
	for rows.Next() {
		var createdAt int64
		event, err := scanRunEvent(func(dest ...any) error {
			return rows.Scan(append(dest, &createdAt)...)
		})
		if err != nil {
			return nil, err
		}
		messages = append(messages, domain.RunMessageRecord{ProjectRunEventRecord: event, RunCreatedAt: time.Unix(createdAt, 0).UTC()})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate run messages: %w", err)
	}
	return messages, nil
}
