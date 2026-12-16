package runs

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runlog"
)

func TestIntegrationRunOutputPreservesEventStreamAttribution(t *testing.T) {
	for _, format := range []string{runlog.FormatJSONL, "text"} {
		t.Run(format, func(t *testing.T) {
			name := runlog.FileName
			if format == "text" {
				name = "transcript.txt"
			}
			run := domain.ProjectRunRecord{
				RunID: "run-1", ProjectID: "project-1", SandboxID: "sandbox-1",
				LogFormat: format, LogsPath: filepath.Join(t.TempDir(), name),
			}
			t.Cleanup(func() {
				if err := closeRunLog(context.Background(), run.LogsPath); err != nil {
					t.Error(err)
				}
			})
			hub := NewRunLogHub()
			var events []RunLogEvent
			hub.SetObserver(func(event RunLogEvent) { events = append(events, event) })
			chunks := []domain.ExecChunk{
				{Stream: domain.StdioStdout, Text: "output\n"},
				{Stream: domain.StdioStderr, Text: "diagnostic\n"},
			}
			for _, chunk := range chunks {
				if err := appendRunOutput(t.Context(), hub, run, run.LogsPath, chunk); err != nil {
					t.Fatal(err)
				}
			}
			if err := closeRunLog(t.Context(), run.LogsPath); err != nil {
				t.Fatal(err)
			}
			if len(events) != len(chunks) {
				t.Fatalf("observed events = %+v, want one per output chunk", events)
			}
			var offset uint64
			for i, event := range events {
				chunk := chunks[i]
				offset += uint64(len(chunk.Text))
				if event.RunID != run.RunID || event.ProjectID != run.ProjectID || event.SandboxID != run.SandboxID {
					t.Fatalf("output lost event attribution: %+v", event)
				}
				if event.Stream != string(chunk.Stream) || event.Data != chunk.Text || event.Offset != offset || event.CreatedAt.IsZero() {
					t.Fatalf("output event = %+v, want chunk %+v at offset %d", event, chunk, offset)
				}
				if event.EntryType != string(runlog.EntryOutput) {
					t.Fatalf("output entry type = %q, want %q", event.EntryType, runlog.EntryOutput)
				}
				if format == runlog.FormatJSONL && event.Seq != uint64(i+1) {
					t.Fatalf("output sequence = %d, want %d", event.Seq, i+1)
				}
			}
			text, err := readRunLogText(run.LogsPath)
			if err != nil || text != "output\ndiagnostic\n" {
				t.Fatalf("persisted output = %q, error = %v", text, err)
			}
		})
	}
}

func TestIntegrationRunLogEventsCarryEntryType(t *testing.T) {
	structured := domain.ProjectRunRecord{
		RunID: "run-jsonl", ProjectID: "project-1", SandboxID: "sandbox-1",
		LogFormat: runlog.FormatJSONL, LogsPath: filepath.Join(t.TempDir(), runlog.FileName),
		Prompt: "hello",
	}
	legacy := domain.ProjectRunRecord{
		RunID: "run-text", ProjectID: "project-1", SandboxID: "sandbox-1",
		LogsPath: filepath.Join(t.TempDir(), "transcript.txt"),
	}
	t.Cleanup(func() {
		for _, path := range []string{structured.LogsPath, legacy.LogsPath} {
			if err := closeRunLog(context.Background(), path); err != nil {
				t.Error(err)
			}
		}
	})
	hub := NewRunLogHub()
	var events []RunLogEvent
	hub.SetObserver(func(event RunLogEvent) { events = append(events, event) })

	// Opening the log records the initial prompt even though it renders no
	// text, so a subscriber must receive an empty entry carrying its type.
	w, err := runLogWriter(t.Context(), structured, hub)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].EntryType != string(runlog.EntryUser) || events[0].Data != "" || events[0].Seq != 1 ||
		events[0].Entry == nil || events[0].Entry.Type != runlog.EntryUser || !events[0].Entry.Initial {
		t.Fatalf("initial prompt event = %+v", events)
	}
	if err := w.AppendOutput("stdout", "output\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.EndTurn("end_turn", "", nil); err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 || events[1].EntryType != string(runlog.EntryOutput) || events[2].EntryType != string(runlog.EntryTurnEnd) || events[2].Data != "" ||
		events[1].Entry == nil || events[1].Entry.Type != runlog.EntryOutput || events[2].Entry == nil || events[2].Entry.Type != runlog.EntryTurnEnd {
		t.Fatalf("structured events = %+v", events)
	}

	if err := appendRunOutput(t.Context(), hub, legacy, legacy.LogsPath, domain.ExecChunk{Stream: domain.StdioStdout, Text: "legacy\n"}); err != nil {
		t.Fatal(err)
	}
	last := events[len(events)-1]
	if last.EntryType != string(runlog.EntryOutput) || last.Seq != 0 || last.Data != "legacy\n" || last.Entry != nil {
		t.Fatalf("legacy output event = %+v", last)
	}
}

func TestIntegrationRunLogEventsCarryStructuredEntry(t *testing.T) {
	run := domain.ProjectRunRecord{
		RunID: "run-1", ProjectID: "project-1", SandboxID: "sandbox-1",
		LogFormat: runlog.FormatJSONL, LogsPath: filepath.Join(t.TempDir(), runlog.FileName),
	}
	t.Cleanup(func() {
		if err := closeRunLog(context.Background(), run.LogsPath); err != nil {
			t.Error(err)
		}
	})
	hub := NewRunLogHub()
	var events []RunLogEvent
	hub.SetObserver(func(event RunLogEvent) { events = append(events, event) })

	w, err := runLogWriter(t.Context(), run, hub)
	if err != nil {
		t.Fatal(err)
	}
	appendAgentEvent := func(event map[string]any) {
		t.Helper()
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.AppendAgentEvent(raw); err != nil {
			t.Fatal(err)
		}
	}
	appendAgentEvent(map[string]any{"kind": "tool_call", "id": "t1", "name": "bash", "toolKind": "execute", "command": "ls"})
	appendAgentEvent(map[string]any{"kind": "tool_result", "id": "t1", "name": "bash", "ok": true, "exitCode": 0, "output": "a.txt\n"})
	appendAgentEvent(map[string]any{"kind": "usage", "scope": "turn", "model": "m", "inputTokens": 10, "outputTokens": 5})
	if _, err := w.EndTurn("end_turn", "done", nil); err != nil {
		t.Fatal(err)
	}

	if len(events) != 4 {
		t.Fatalf("observed %d events, want 4: %+v", len(events), events)
	}
	call := events[0].Entry
	if call == nil || call.Type != runlog.EntryToolCall || call.Tool == nil ||
		call.Tool.ID != "t1" || call.Tool.Name != "bash" || call.Tool.Command != "ls" {
		t.Fatalf("tool call entry = %+v", call)
	}
	result := events[1].Entry
	if result == nil || result.Type != runlog.EntryToolResult || result.Tool == nil ||
		result.Tool.ID != "t1" || result.Tool.Output != "a.txt\n" || result.Tool.ExitCode == nil || *result.Tool.ExitCode != 0 {
		t.Fatalf("tool result entry = %+v", result)
	}
	usage := events[2].Entry
	if usage == nil || usage.Type != runlog.EntryUsage || usage.Usage == nil ||
		usage.Usage.InputTokens == nil || *usage.Usage.InputTokens != 10 || usage.Usage.OutputTokens == nil || *usage.Usage.OutputTokens != 5 {
		t.Fatalf("usage entry = %+v", usage)
	}
	end := events[3].Entry
	if end == nil || end.Type != runlog.EntryTurnEnd || end.StopReason != "end_turn" || end.FinalText != "done" {
		t.Fatalf("turn end entry = %+v", end)
	}
}

func TestIntegrationRunLogOutputEntryCarriesData(t *testing.T) {
	run := domain.ProjectRunRecord{
		RunID: "run-1", ProjectID: "project-1", SandboxID: "sandbox-1",
		LogFormat: runlog.FormatJSONL, LogsPath: filepath.Join(t.TempDir(), runlog.FileName),
	}
	t.Cleanup(func() {
		if err := closeRunLog(context.Background(), run.LogsPath); err != nil {
			t.Error(err)
		}
	})
	hub := NewRunLogHub()
	var events []RunLogEvent
	hub.SetObserver(func(event RunLogEvent) { events = append(events, event) })

	w, err := runLogWriter(t.Context(), run, hub)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AppendOutput("stdout", "output\n"); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("observed %d events, want 1: %+v", len(events), events)
	}
	// The rendered text is not duplicated into Data for structured entries;
	// it must reach the subscriber through Entry.
	entry := events[0].Entry
	if entry == nil || entry.Type != runlog.EntryOutput || entry.Stream != "stdout" || entry.Data != "output\n" {
		t.Fatalf("output entry = %+v", entry)
	}
}

// orderingRunObserver records status notifications in the same sequence as the
// run log observer, so a test can assert what a live subscriber observes.
type orderingRunObserver struct {
	order *[]string
}

func (o orderingRunObserver) RunStatusChanged(context.Context, domain.ProjectRunRecord, domain.ProjectRunRecord) {
	*o.order = append(*o.order, "status")
}

func TestIntegrationTerminalStatusObservedAfterFinalRunLogChunk(t *testing.T) {
	run := domain.ProjectRunRecord{
		RunID: "run-1", ProjectID: "project-1", Status: domain.ProjectRunStatusRunning,
		LogFormat: runlog.FormatJSONL, LogsPath: filepath.Join(t.TempDir(), runlog.FileName),
	}
	store := &fakeRunStore{runs: map[string]domain.ProjectRunRecord{run.RunID: run}}
	hub := NewRunLogHub()
	var order []string
	var entries []*runlog.Entry
	hub.SetObserver(func(event RunLogEvent) {
		order = append(order, "log:"+event.EntryType)
		entries = append(entries, event.Entry)
	})
	t.Cleanup(func() {
		hub.SetObserver(nil)
		if err := closeRunLog(context.Background(), run.LogsPath); err != nil {
			t.Error(err)
		}
	})
	w, err := runLogWriter(t.Context(), run, hub)
	if err != nil {
		t.Fatal(err)
	}
	// Commit first so the writer defers later notifications to finalization;
	// that is the case where the order is not incidental.
	if _, err := w.Commit(0, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.AppendOutput("stdout", "final output\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.EndTurn("end_turn", "", nil); err != nil {
		t.Fatal(err)
	}
	if len(order) != 0 {
		t.Fatalf("run log chunks observed before finalization: %v", order)
	}

	coordinator := NewCoordinator(store, nil).WithObserver(orderingRunObserver{order: &order})
	if _, err := coordinator.TransitionRun(t.Context(), TransitionRequest{
		RunID: run.RunID, Status: domain.ProjectRunStatusSucceeded,
	}); err != nil {
		t.Fatalf("TransitionRun: %v", err)
	}
	want := []string{"log:" + string(runlog.EntryOutput), "log:" + string(runlog.EntryTurnEnd), "status"}
	if !slices.Equal(order, want) {
		t.Fatalf("observed order = %v, want %v", order, want)
	}
	// The commit path replays deferred notifications from a slice; each event
	// must own its entry rather than alias the loop variable.
	if len(entries) != 2 || entries[0] == nil || entries[0].Type != runlog.EntryOutput ||
		entries[1] == nil || entries[1].Type != runlog.EntryTurnEnd || entries[0] == entries[1] {
		t.Fatalf("deferred entries = %+v", entries)
	}
}
