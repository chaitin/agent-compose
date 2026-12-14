package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/chaitin/agent-compose/internal/projects"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// schedulerRunChangeCursorVersion is bumped when the encoded fields change
// meaning; an unknown version is rejected rather than guessed.
const schedulerRunChangeCursorVersion = 1

// schedulerRunChangeCursor is the opaque changed_after/change_cursor value of
// StreamSchedulerRuns. It binds the change position to the project, the run
// selection, and a fingerprint of the active scheduler/trigger metadata so
// that changes affecting returned run identity or derived names force a full
// rescan instead of silently diverging.
type schedulerRunChangeCursor struct {
	Version   int    `json:"v"`
	ProjectID string `json:"project_id"`
	AgentName string `json:"agent_name,omitempty"`
	TriggerID string `json:"trigger_id,omitempty"`
	ScopeHash string `json:"scope_hash"`
	ChangeSeq int64  `json:"change_seq"`
}

// schedulerRunChangeScopeHash fingerprints only the scheduler metadata that
// affects StreamSchedulerRuns output: which scheduler IDs are selected and the
// derived (agent_name, scheduler_id, trigger_id -> trigger_name) fields.
// Edits to script, run_timeout, sandbox_policy, concurrency_policy, enabled, or
// trigger schedules/topics do not change this fingerprint and keep incremental
// cursors valid.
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
		writeSchedulerTriggerNameScope(writeField, record)
		_, _ = hasher.Write([]byte{'\n'})
	}
	sum := hasher.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

func writeSchedulerTriggerNameScope(writeField func(string), record domain.ProjectSchedulerRecord) {
	spec, err := decodeProjectSchedulerSpec(record.SpecJSON)
	if err != nil {
		// Fallback for empty or unparseable legacy snapshots.
		writeField("raw")
		writeField(strings.TrimSpace(record.SpecJSON))
		return
	}
	type triggerNameEntry struct {
		id   string
		name string
	}
	entries := make([]triggerNameEntry, 0, len(spec.GetTriggers()))
	for index, trigger := range spec.GetTriggers() {
		name := strings.TrimSpace(trigger.GetName())
		if name == "" {
			continue
		}
		id, idErr := projects.StableSchedulerTriggerID(record.ProjectID, record.AgentName, "", name, index)
		if idErr != nil {
			continue
		}
		entries = append(entries, triggerNameEntry{id: id, name: name})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].id != entries[j].id {
			return entries[i].id < entries[j].id
		}
		return entries[i].name < entries[j].name
	})
	writeField("triggers")
	for _, entry := range entries {
		writeField(entry.id)
		writeField(entry.name)
	}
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
