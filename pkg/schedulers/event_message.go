package schedulers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runlog"
)

// SandboxDirResolver resolves a sandbox ID to its host-side state directory.
// *sandboxstore.Store satisfies this via its existing SandboxDir method; it is
// declared narrowly here so ResolveEventMessage can be exercised in tests
// without a full sandbox store.
type SandboxDirResolver interface {
	SandboxDir(id string) string
}

// CellLogResolver locates the log a shell/exec cell of a scheduler run wrote
// under the daemon data root. A SandboxDirResolver that also implements it is
// asked first: the cell log outlives the sandbox, the cell artifact does not.
type CellLogResolver interface {
	SchedulerCellLogPath(schedulerID, schedulerRunID, cellID string) string
}

// ArtifactDirs resolves both sandbox cell artifacts and scheduler cell logs.
type ArtifactDirs struct {
	Sandboxes SandboxDirResolver
	DataRoot  string
}

func (d ArtifactDirs) SandboxDir(id string) string {
	if d.Sandboxes == nil {
		return ""
	}
	return d.Sandboxes.SandboxDir(id)
}

func (d ArtifactDirs) SchedulerCellLogPath(schedulerID, schedulerRunID, cellID string) string {
	if strings.TrimSpace(d.DataRoot) == "" {
		return ""
	}
	path, err := runlog.SchedulerCellPath(d.DataRoot, schedulerID, schedulerRunID, cellID)
	if err != nil {
		return ""
	}
	return path
}

// schedulerEventMessageReplacement replaces each run of bytes in an event
// message that is not valid UTF-8. A message travels in a protobuf string
// field, which protobuf rejects while encoding, so one raw byte would otherwise
// fail the whole list/stream response instead of degrading to a replacement
// character. Command output is captured as raw subprocess bytes (the guest
// runtime writes output.txt/stdout.txt/stderr.txt verbatim) and the message
// column stores a plain string, so the sanitizing belongs on the read path that
// produces the display text.
const schedulerEventMessageReplacement = "\uFFFD"

// Command events are list items. Full output is read through FollowRunLogs.
const commandMessagePreviewBytes = 16 << 10
const commandMessagePreviewMarker = "[output truncated; read the full log with FollowRunLogs]\n"

// ResolveEventMessage returns the display text for a scheduler_event and
// whether that text came from a live artifact read. The returned text is always
// valid UTF-8: invalid byte runs are replaced with U+FFFD (see
// schedulerEventMessageReplacement), because the text is sent in a protobuf
// string field that cannot carry arbitrary bytes.
//
// For (loader|scheduler).command.completed events, event.Message is the
// discriminator between old and new rows: rows written before this event
// type started clearing its message still carry the full text
// there, so a non-empty message is previewed with no I/O — the DB and
// the sandbox cell artifact were written from the same in-memory result at
// the same time, so there is nothing for a fresh artifact read to correct.
// Only a genuinely empty message triggers an
// artifact read; if that also fails (sandbox archived, artifact never
// written, or the event has no linked sandbox/cell) it synthesizes a
// "content unavailable" placeholder from the payload's outputBytes.
//
// Every other event type returns event.Message as-is with no I/O.
func ResolveEventMessage(ctx context.Context, event domain.SchedulerEvent, sandboxDirs SandboxDirResolver) (text string, artifactAvailable bool) {
	if !EventMessageNeedsArtifactRead(event) {
		if isCommandCompletedEventType(event.Type) {
			return commandMessagePreview(event.Message, false), true
		}
		return strings.ToValidUTF8(event.Message, schedulerEventMessageReplacement), true
	}
	if text, ok := readCommandCompletedArtifact(ctx, event, sandboxDirs); ok {
		return commandMessagePreview(text, false), true
	}
	return commandArtifactUnavailableMessage(event), false
}

// EventMessageNeedsArtifactRead reports whether ResolveEventMessage would
// need to read the sandbox cell artifact for this event, i.e. whether it's
// worth scheduling onto a bounded worker pool rather than resolving inline.
// Every non-command.completed event and every command.completed event with
// a non-empty message is an I/O-free lookup; only a command.completed row
// with an empty message needs the read.
func EventMessageNeedsArtifactRead(event domain.SchedulerEvent) bool {
	return isCommandCompletedEventType(event.Type) && event.Message == ""
}

func isCommandCompletedEventType(eventType string) bool {
	switch eventType {
	case "scheduler.command.completed", "loader.command.completed":
		return true
	default:
		return false
	}
}

func readCommandCompletedArtifact(ctx context.Context, event domain.SchedulerEvent, sandboxDirs SandboxDirResolver) (string, bool) {
	if sandboxDirs == nil || ctx.Err() != nil {
		return "", false
	}
	if text, ok := readCommandCellLog(event, sandboxDirs); ok {
		return text, true
	}
	sandboxID := strings.TrimSpace(event.LinkedSandboxID)
	cellID := strings.TrimSpace(event.LinkedCellID)
	if sandboxID == "" || cellID == "" {
		return "", false
	}
	cellDir := filepath.Join(sandboxDirs.SandboxDir(sandboxID), "state", "cells", cellID)

	// output.txt already holds the write path's chosen content in the common
	// case (firstHostNonEmpty below picks it first too, so a non-empty read
	// here always wins regardless of what stdout.txt/stderr.txt contain).
	// Check it before paying for two more reads whose result would just be
	// discarded.
	output, outputErr := readCommandArtifactPreview(filepath.Join(cellDir, "output.txt"))
	if outputErr == nil && strings.TrimSpace(string(output)) != "" {
		return string(output), true
	}

	stdout, stdoutErr := readCommandArtifactPreview(filepath.Join(cellDir, "stdout.txt"))
	stderr, stderrErr := readCommandArtifactPreview(filepath.Join(cellDir, "stderr.txt"))
	if outputErr != nil && stdoutErr != nil && stderrErr != nil {
		return "", false
	}
	return firstHostNonEmpty(string(output), string(stdout), string(stderr), "scheduler command completed"), true
}

func commandArtifactUnavailableMessage(event domain.SchedulerEvent) string {
	return fmt.Sprintf("content unavailable (artifact not accessible, %d bytes)", commandEventOutputBytes(event))
}

func commandEventOutputBytes(event domain.SchedulerEvent) int {
	if event.PayloadJSON == "" {
		return 0
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(event.PayloadJSON), &payload); err != nil {
		return 0
	}
	value, ok := payload["outputBytes"].(float64)
	if !ok {
		return 0
	}
	return int(value)
}

// readCommandCellLog reads only the tail of the rendered cell log. TextView
// seeks to that offset without decoding the whole log.
func readCommandCellLog(event domain.SchedulerEvent, dirs SandboxDirResolver) (string, bool) {
	resolver, ok := dirs.(CellLogResolver)
	cellID := strings.TrimSpace(event.LinkedCellID)
	if !ok || cellID == "" || strings.TrimSpace(event.SchedulerID) == "" || strings.TrimSpace(event.RunID) == "" {
		return "", false
	}
	path := resolver.SchedulerCellLogPath(event.SchedulerID, event.RunID, cellID)
	if path == "" {
		return "", false
	}
	view, err := runlog.OpenTextView(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = view.Close() }()
	start := max(int64(0), int64(view.Size())-commandMessagePreviewBytes)
	data := make([]byte, int64(view.Size())-start)
	n, err := view.ReadAt(data, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", false
	}
	text := commandMessagePreview(string(data[:n]), start > 0)
	return firstHostNonEmpty(text, "scheduler command completed"), true
}

func readCommandArtifactPreview(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	start := max(int64(0), info.Size()-commandMessagePreviewBytes)
	data := make([]byte, info.Size()-start)
	n, err := file.ReadAt(data, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return commandMessagePreview(string(data[:n]), start > 0), nil
}

func commandMessagePreview(text string, truncated bool) string {
	// Bound before UTF-8 repair as well as after: invalid bytes can expand.
	if len(text) > commandMessagePreviewBytes {
		text, truncated = text[len(text)-commandMessagePreviewBytes:], true
	}
	text = strings.ToValidUTF8(text, schedulerEventMessageReplacement)
	if !truncated && len(text) <= commandMessagePreviewBytes {
		return text
	}
	keep := commandMessagePreviewBytes - len(commandMessagePreviewMarker)
	if len(text) > keep {
		text = text[len(text)-keep:]
		// The byte boundary can split a rune; omit that fragment.
		text = strings.ToValidUTF8(text, "")
	}
	return commandMessagePreviewMarker + text
}
