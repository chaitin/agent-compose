package api

import (
	"encoding/base64"
	"encoding/json"
	"strings"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// schedulerRunChangeCursorVersion is bumped when the encoded fields change
// meaning; an unknown version is rejected rather than guessed.
const schedulerRunChangeCursorVersion = 1

// schedulerRunChangeCursor is the opaque changed_after/change_cursor value of
// StreamSchedulerRuns. It binds the change position to the project instance
// (not the project revision, so routine applies do not invalidate it) and the
// run selection it was produced for, so it cannot be replayed against a
// different selection.
type schedulerRunChangeCursor struct {
	Version   int    `json:"v"`
	ProjectID string `json:"project_id"`
	AgentName string `json:"agent_name,omitempty"`
	TriggerID string `json:"trigger_id,omitempty"`
	ChangeSeq int64  `json:"change_seq"`
}

func encodeSchedulerRunChangeCursor(cursor schedulerRunChangeCursor) string {
	cursor.Version = schedulerRunChangeCursorVersion
	payload, err := json.Marshal(cursor)
	if err != nil {
		// The cursor holds only strings and integers; marshaling cannot fail.
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(payload)
}

func decodeSchedulerRunChangeCursor(raw string) (schedulerRunChangeCursor, error) {
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return schedulerRunChangeCursor{}, invalidSchedulerRunChangeCursor(err)
	}
	var cursor schedulerRunChangeCursor
	if err := json.Unmarshal(payload, &cursor); err != nil {
		return schedulerRunChangeCursor{}, invalidSchedulerRunChangeCursor(err)
	}
	if cursor.Version != schedulerRunChangeCursorVersion || strings.TrimSpace(cursor.ProjectID) == "" || cursor.ChangeSeq < 0 {
		return schedulerRunChangeCursor{}, invalidSchedulerRunChangeCursor(nil)
	}
	return cursor, nil
}

func validateSchedulerRunChangeCursorSelection(cursor schedulerRunChangeCursor, agentName, triggerID string) error {
	if cursor.AgentName != agentName || cursor.TriggerID != triggerID {
		return domain.ClassifyError(domain.ErrInvalidArgument, "changed_after was produced for a different agent_name or trigger_id", nil)
	}
	return nil
}

// validateSchedulerRunChangeCursor checks that cursor was produced for the
// same run selection and is still within the daemon's change history.
func validateSchedulerRunChangeCursor(cursor, selection schedulerRunChangeCursor, currentChangeSeq int64) error {
	if err := validateSchedulerRunChangeCursorSelection(cursor, selection.AgentName, selection.TriggerID); err != nil {
		return err
	}
	if cursor.ProjectID != selection.ProjectID {
		return domain.ClassifyError(domain.ErrFailedPrecondition, "changed_after belongs to another project instance; rescan without changed_after", nil)
	}
	if cursor.ChangeSeq > currentChangeSeq {
		return domain.ClassifyError(domain.ErrFailedPrecondition, "changed_after is beyond the scheduler run change history; rescan without changed_after", nil)
	}
	return nil
}

func invalidSchedulerRunChangeCursor(cause error) error {
	return domain.ClassifyError(domain.ErrInvalidArgument, "changed_after is not a valid change cursor", cause)
}
