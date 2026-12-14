package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// schedulerRunChangeCursorVersion is bumped when the encoded fields change
// meaning; an unknown version is rejected rather than guessed.
const schedulerRunChangeCursorVersion = 1

// schedulerRunChangeCursor is the opaque changed_after/change_cursor value of
// StreamSchedulerRuns. It binds the change position to the project, the run
// selection, and a fingerprint of the active scheduler/trigger definitions so
// that definition changes force a full rescan instead of silently diverging.
type schedulerRunChangeCursor struct {
	Version   int    `json:"v"`
	ProjectID string `json:"project_id"`
	AgentName string `json:"agent_name,omitempty"`
	TriggerID string `json:"trigger_id,omitempty"`
	ScopeHash string `json:"scope_hash"`
	ChangeSeq int64  `json:"change_seq"`
}

// schedulerRunChangeScopeHash fingerprints the resolved scheduler records that
// determine both which scheduler_run rows belong to the scan and the derived
// proto fields (agent_name, scheduler_id, trigger_name) populated from them.
// Runtime-only toggles such as enabled are excluded so pausing or resuming a
// scheduler does not invalidate incremental cursors.
func schedulerRunChangeScopeHash(records []domain.ProjectSchedulerRecord) string {
	sorted := append([]domain.ProjectSchedulerRecord(nil), records...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].ID != sorted[j].ID {
			return sorted[i].ID < sorted[j].ID
		}
		if sorted[i].SchedulerID != sorted[j].SchedulerID {
			return sorted[i].SchedulerID < sorted[j].SchedulerID
		}
		return sorted[i].AgentName < sorted[j].AgentName
	})
	hasher := sha256.New()
	writeField := func(value string) {
		_, _ = fmt.Fprintf(hasher, "%d:%s|", len(value), value)
	}
	for _, record := range sorted {
		writeField(strings.TrimSpace(record.ID))
		writeField(strings.TrimSpace(record.ProjectID))
		writeField(strings.TrimSpace(record.AgentName))
		writeField(strings.TrimSpace(record.SchedulerID))
		writeField(strings.TrimSpace(record.SpecJSON))
		_, _ = hasher.Write([]byte{'\n'})
	}
	sum := hasher.Sum(nil)
	return hex.EncodeToString(sum[:16])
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
	if cursor.Version != schedulerRunChangeCursorVersion ||
		strings.TrimSpace(cursor.ProjectID) == "" ||
		strings.TrimSpace(cursor.ScopeHash) == "" ||
		cursor.ChangeSeq < 0 {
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

// validateSchedulerRunChangeCursorState checks that cursor matches the resolved
// project and active scheduler definitions and is still within the daemon's
// change history. Call validateSchedulerRunChangeCursorSelection beforehand.
func validateSchedulerRunChangeCursorState(cursor, selection schedulerRunChangeCursor, currentChangeSeq int64) error {
	if cursor.ProjectID != selection.ProjectID {
		return domain.ClassifyError(domain.ErrFailedPrecondition, "changed_after belongs to another project; rescan without changed_after", nil)
	}
	if cursor.ScopeHash != selection.ScopeHash {
		return domain.ClassifyError(domain.ErrFailedPrecondition, "project scheduler definitions changed since changed_after was issued; rescan without changed_after", nil)
	}
	if cursor.ChangeSeq > currentChangeSeq {
		return domain.ClassifyError(domain.ErrFailedPrecondition, "changed_after is beyond the scheduler run change history; rescan without changed_after", nil)
	}
	return nil
}

func invalidSchedulerRunChangeCursor(cause error) error {
	return domain.ClassifyError(domain.ErrInvalidArgument, "changed_after is not a valid change cursor", cause)
}
