// Package runlog records the complete history of one run as an append-only
// JSON-lines file: what the user sent, what the agent did and answered, what
// the processes printed, and where each turn ended. The database keeps only
// state and a conversation index; everything else lives here.
//
// A log belongs to what it records, not to the sandbox that ran it: a project
// run's log lives in the run's own directory under the daemon data root, and
// a scheduler shell/exec step's in its scheduler run's directory. Removing a
// sandbox leaves both, and the guest cannot reach either.
package runlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// FileName is the run log inside a run directory.
const FileName = "run.log.jsonl"

// FormatJSONL marks a run whose logs_path points at a run log rather than a
// legacy text transcript.
const FormatJSONL = "jsonl"

type EntryType string

const (
	EntryUser       EntryType = "user"
	EntryText       EntryType = "text"
	EntryReasoning  EntryType = "reasoning"
	EntryToolCall   EntryType = "tool_call"
	EntryToolResult EntryType = "tool_result"
	EntryUsage      EntryType = "usage"
	EntryError      EntryType = "error"
	EntryOutput     EntryType = "output"
	EntryTurnEnd    EntryType = "turn_end"
	EntryTruncated  EntryType = "truncated"
	EntryTodo       EntryType = "todo"
	EntryRetry      EntryType = "retry"
	EntryCompaction EntryType = "compaction"
	EntryRawEvent   EntryType = "raw_event"
)

// Control records are log lines without a sequence number. Every reader
// decodes lines through decodeEntry, which requires one, so they never reach
// the text view, the structured API or a summary. They bypass the size cap,
// which bounds what a run shows, not what its recovery needs.
const (
	// EntryCommit makes a journaled log durable up to and including it; see
	// Writer.Commit.
	EntryCommit EntryType = "commit"
	// EntryRecord keeps a fact the log's consumer needs after a restart and
	// cannot derive from entries, such as a process exit; see AppendRecord.
	EntryRecord EntryType = "record"
)

// Entry is one line of a run log. Only the fields of its Type are set.
type Entry struct {
	// InvocationID scopes SDK agent activity inside a command cell.
	InvocationID string    `json:"invocation_id,omitempty"`
	Seq          uint64    `json:"seq"`
	Time         time.Time `json:"ts"`
	Turn         uint32    `json:"turn,omitempty"`
	Step         *int      `json:"step,omitempty"`
	TextOffset   uint64    `json:"text_offset"`
	Type         EntryType `json:"type"`
	// SourceOffset is the end of the guest journal record that produced this
	// entry; on a commit, where its consumer resumes reading the journal. It
	// is internal recovery metadata, omitted from transport responses.
	SourceOffset uint64 `json:"src_offset,omitempty"`
	// SourceGap distinguishes journal retention loss from the host log cap.
	SourceGap bool `json:"src_gap,omitempty"`

	// user, text and reasoning carry Text; error carries its message in Text.
	Text string `json:"text,omitempty"`
	// Initial marks the run's opening prompt, which the text view omits as
	// the legacy transcript did. Later user input is shown, after a newline
	// when Newline says the text before it did not end with one.
	Initial bool `json:"initial,omitempty"`
	Newline bool `json:"nl,omitempty"`

	// output
	Stream string `json:"stream,omitempty"`
	Data   string `json:"data,omitempty"`

	// tool_call and tool_result
	Tool *Tool `json:"tool,omitempty"`

	Usage *Usage `json:"usage,omitempty"`

	// error
	Severity  string `json:"severity,omitempty"`
	Code      string `json:"code,omitempty"`
	Retryable *bool  `json:"retryable,omitempty"`

	// todo, retry, compaction, raw_event
	Todo       *Todo       `json:"todo,omitempty"`
	Retry      *Retry      `json:"retry,omitempty"`
	Compaction *Compaction `json:"compaction,omitempty"`
	RawEvent   *RawEvent   `json:"raw_event,omitempty"`

	// turn_end
	StopReason string `json:"stop_reason,omitempty"`
	FinalText  string `json:"final_text,omitempty"`

	// truncated: how much is missing here. For a marker the size cap wrote,
	// the bytes of the text view dropped since the previous marker, which is
	// not the on-disk size the cap counts; for a journal gap (SourceGap), the
	// guest journal bytes lost.
	DroppedBytes uint64 `json:"dropped_bytes,omitempty"`
	// Reasoning marks the marker reasoning's own budget wrote: from here on
	// only reasoning is missing, and the text view does not show it.
	Reasoning bool `json:"reasoning,omitempty"`

	// commit: the size cap had been reached, so later entries keep being
	// dropped after a restart.
	Capped bool `json:"capped,omitempty"`
	// record: which fact it keeps.
	Name string `json:"name,omitempty"`
	// commit, record and turn_end: consumer data runlog keeps without
	// interpreting it. It is internal, omitted from transport responses.
	Control json.RawMessage `json:"control,omitempty"`
}

// Tool describes a tool call (when it was issued) or its outcome.
type Tool struct {
	ID       string          `json:"id"`
	ParentID string          `json:"parent_id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Kind     string          `json:"kind,omitempty"`
	Command  string          `json:"command,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
	Changes  []FileChange    `json:"changes,omitempty"`

	OK          *bool  `json:"ok,omitempty"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	Output      string `json:"output,omitempty"`
	OutputBytes int    `json:"output_bytes,omitempty"`
	Error       string `json:"error,omitempty"`
}

// FileChange identifies a file affected by a tool call.
type FileChange struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

// Todo records the agent's current plan.
type Todo struct {
	Items []TodoItem `json:"items,omitempty"`
}

// TodoItem is one entry of an agent's plan.
type TodoItem struct {
	Text      string `json:"text"`
	Completed bool   `json:"completed"`
}

// Retry records a provider request retry.
type Retry struct {
	Reason      string `json:"reason,omitempty"`
	Attempt     int    `json:"attempt,omitempty"`
	MaxAttempts *int   `json:"max_attempts,omitempty"`
	Message     string `json:"message,omitempty"`
}

// Compaction records a context compaction boundary.
type Compaction struct {
	Phase string `json:"phase,omitempty"`
}

// RawEvent preserves an unrecognized provider-defined agent event verbatim.
type RawEvent struct {
	Name        string `json:"name,omitempty"`
	Text        string `json:"text,omitempty"`
	PayloadJSON string `json:"payload_json,omitempty"`
}

type Usage struct {
	Scope string `json:"scope,omitempty"`
	Model string `json:"model,omitempty"`
	LegacyTokenUsage
	// The nested field distinguishes normalized measurements from old Guest logs.
	Normalized *TokenUsage `json:"token_usage,omitempty"`
}

// LegacyTokenUsage preserves deprecated v2 counters as reported by the Guest.
// Prefer TokenUsage; never derive either representation from the other.
type LegacyTokenUsage struct {
	InputTokens      *int64   `json:"input_tokens,omitempty"`
	OutputTokens     *int64   `json:"output_tokens,omitempty"`
	ReasoningTokens  *int64   `json:"reasoning_tokens,omitempty"`
	CachedTokens     *int64   `json:"cached_tokens,omitempty"`
	CacheWriteTokens *int64   `json:"cache_write_tokens,omitempty"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
}

// TokenUsage preserves omitted OTel counters independently from reported zeroes.
type TokenUsage struct {
	InputTokens              *int64   `json:"input_tokens,omitempty"`
	OutputTokens             *int64   `json:"output_tokens,omitempty"`
	ReasoningOutputTokens    *int64   `json:"reasoning_output_tokens,omitempty"`
	CacheReadInputTokens     *int64   `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens *int64   `json:"cache_creation_input_tokens,omitempty"`
	CostUSD                  *float64 `json:"cost_usd,omitempty"`
}

func (u *TokenUsage) Reported() bool {
	return u != nil && (u.InputTokens != nil || u.OutputTokens != nil || u.ReasoningOutputTokens != nil || u.CacheReadInputTokens != nil || u.CacheCreationInputTokens != nil || u.CostUSD != nil)
}

func (u TokenUsage) TotalTokens() *int64 {
	if u.InputTokens == nil || u.OutputTokens == nil {
		return nil
	}
	total := *u.InputTokens + *u.OutputTokens
	return &total
}

func (u *TokenUsage) add(v TokenUsage) {
	addCounter(&u.InputTokens, v.InputTokens)
	addCounter(&u.OutputTokens, v.OutputTokens)
	addCounter(&u.ReasoningOutputTokens, v.ReasoningOutputTokens)
	addCounter(&u.CacheReadInputTokens, v.CacheReadInputTokens)
	addCounter(&u.CacheCreationInputTokens, v.CacheCreationInputTokens)
	addCounter(&u.CostUSD, v.CostUSD)
}

func (u *LegacyTokenUsage) add(v LegacyTokenUsage) {
	addCounter(&u.InputTokens, v.InputTokens)
	addCounter(&u.OutputTokens, v.OutputTokens)
	addCounter(&u.ReasoningTokens, v.ReasoningTokens)
	addCounter(&u.CachedTokens, v.CachedTokens)
	addCounter(&u.CacheWriteTokens, v.CacheWriteTokens)
	addCounter(&u.CostUSD, v.CostUSD)
}

func addCounter[T int64 | float64](sum **T, value *T) {
	if value != nil {
		n := *value
		if *sum != nil {
			n += **sum
		}
		*sum = &n
	}
}

func countOrZero[T int64 | float64](value *T) T {
	if value != nil {
		return *value
	}
	return 0
}

// IsLogPath reports whether path names a run log (a run's run.log.jsonl or a
// scheduler step's <cell>.log.jsonl) rather than a legacy text transcript,
// which is always a .txt file.
func IsLogPath(path string) bool {
	return strings.HasSuffix(path, ".jsonl")
}

// RunPath is where a project run's log lives under the daemon data root.
// The directory belongs to the run, not to its sandbox, so removing the
// sandbox does not remove the history.
func RunPath(dataRoot, runID string) (string, error) {
	dir, err := RunDir(dataRoot, runID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, FileName), nil
}

// RunDir is the directory a project run owns under the daemon data root.
func RunDir(dataRoot, runID string) (string, error) {
	if err := checkDataRoot(dataRoot); err != nil {
		return "", err
	}
	runID, err := pathSegment("run id", runID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dataRoot, "runs", runID), nil
}

// SchedulerCellPath is where one shell/exec step of a scheduler run logs
// its output, inside the directory the scheduler run already owns.
func SchedulerCellPath(dataRoot, schedulerID, schedulerRunID, cellID string) (string, error) {
	if err := checkDataRoot(dataRoot); err != nil {
		return "", err
	}
	segments := []struct{ name, value string }{
		{"scheduler id", schedulerID}, {"scheduler run id", schedulerRunID}, {"cell id", cellID},
	}
	clean := make([]string, len(segments))
	for i, segment := range segments {
		value, err := pathSegment(segment.name, segment.value)
		if err != nil {
			return "", err
		}
		clean[i] = value
	}
	return filepath.Join(dataRoot, "schedulers", clean[0], "runs", clean[1], "cells", clean[2]+".log.jsonl"), nil
}

func checkDataRoot(dataRoot string) error {
	if strings.TrimSpace(dataRoot) == "" {
		return errors.New("run log data root is empty")
	}
	return nil
}

// pathSegment checks that an ID names exactly one directory entry, so a log
// path built from it cannot leave the data root. IDs are generated by the
// daemon, but a log path must not depend on every caller having checked.
func pathSegment(name, id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\\x00") {
		return "", fmt.Errorf("invalid %s %q for a run log path", name, id)
	}
	return id, nil
}

// decodeEntry decodes one run log line. Every reader goes through it, so they
// agree on which lines are entries: a line that is valid JSON but not one the
// writer produced (no type, or no sequence number) is skipped like an
// unparsable one, rather than resetting a reader's position to zero.
func decodeEntry(line []byte) (Entry, bool) {
	return decodeLogEntry(line, false)
}

func decodeLogEntry(line []byte, includeRecords bool) (Entry, bool) {
	var entry Entry
	if line == nil || json.Unmarshal(line, &entry) != nil {
		return Entry{}, false
	}
	return entry, isEntry(entry.Type, entry.Seq) || (includeRecords && entry.Type == EntryRecord && entry.Seq == 0)
}

// entryHead is the part of an entry a reader needs to locate text without
// decoding a whole line; decodeHead applies decodeEntry's rule to it.
type entryHead struct {
	Seq        uint64    `json:"seq"`
	Type       EntryType `json:"type"`
	TextOffset uint64    `json:"text_offset"`
}

func decodeHead(line []byte) (entryHead, bool) {
	var head entryHead
	if line == nil || json.Unmarshal(line, &head) != nil || !isEntry(head.Type, head.Seq) {
		return entryHead{}, false
	}
	return head, true
}

// isEntry is the rule both decoders share: the writer gives every entry a
// type and a sequence number starting at 1.
func isEntry(typ EntryType, seq uint64) bool {
	return typ != "" && seq != 0
}

// Render is the entry's contribution to the run's text view. It keeps the
// shape of the legacy transcript: prose as-is, tool calls as a [tool:name]
// header with the command or arguments, then the tool's output.
//
// Render is part of the on-disk format. Each entry stores the text offset its
// rendering starts at, and readers re-render stored entries to serve the text
// view, so changing what Render returns for an existing entry shifts the text
// view of logs already written. testdata/render.golden pins it.
func Render(e Entry) string {
	switch e.Type {
	case EntryUser:
		if e.Initial || strings.TrimSpace(e.Text) == "" {
			return ""
		}
		text := e.Text
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		if e.Newline {
			text = "\n" + text
		}
		return text
	case EntryText:
		return e.Text
	case EntryReasoning:
		// Reasoning was never part of the transcript the text view keeps.
		return ""
	case EntryOutput:
		return e.Data
	case EntryToolCall:
		if e.Tool == nil {
			return ""
		}
		return toolCallText(e.Tool)
	case EntryToolResult:
		if e.Tool == nil {
			return ""
		}
		return toolResultText(e.Tool.Output, e.Tool.Error)
	case EntryError:
		if strings.TrimSpace(e.Text) == "" {
			return ""
		}
		return "\n[error] " + strings.TrimSpace(e.Text) + "\n"
	case EntryTruncated:
		if e.Reasoning {
			return ""
		}
		return "\n[log truncated]\n"
	default:
		return ""
	}
}

func toolCallText(tool *Tool) string {
	name := strings.TrimSpace(tool.Name)
	if name == "" {
		return ""
	}
	header := "\n[tool:" + name + "]\n"
	if command := strings.TrimSpace(tool.Command); command != "" {
		return header + "$ " + command + "\n"
	}
	if arguments := toolInputText(tool.Input); arguments != "" {
		return header + arguments + "\n"
	}
	if len(tool.Changes) > 0 {
		var text strings.Builder
		text.WriteString(header)
		for _, change := range tool.Changes {
			text.WriteString(change.Kind + " " + change.Path + "\n")
		}
		return text.String()
	}
	return header
}

func toolInputText(input json.RawMessage) string {
	switch trimmed := strings.TrimSpace(string(input)); trimmed {
	case "", "null", "{}", `""`:
		return ""
	default:
		return trimmed
	}
}

func toolResultText(output, failure string) string {
	if failure = strings.TrimSpace(failure); failure == "" {
		return output
	}
	if output != "" && !strings.HasSuffix(output, "\n") {
		output += "\n"
	}
	return output + "[tool error] " + failure + "\n"
}
