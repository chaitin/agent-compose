package runs

import (
	"context"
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
	if len(events) != 1 || events[0].EntryType != string(runlog.EntryUser) || events[0].Data != "" || events[0].Seq != 1 {
		t.Fatalf("initial prompt event = %+v", events)
	}
	if err := w.AppendOutput("stdout", "output\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.EndTurn("end_turn", "", nil); err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 || events[1].EntryType != string(runlog.EntryOutput) || events[2].EntryType != string(runlog.EntryTurnEnd) || events[2].Data != "" {
		t.Fatalf("structured events = %+v", events)
	}

	if err := appendRunOutput(t.Context(), hub, legacy, legacy.LogsPath, domain.ExecChunk{Stream: domain.StdioStdout, Text: "legacy\n"}); err != nil {
		t.Fatal(err)
	}
	last := events[len(events)-1]
	if last.EntryType != string(runlog.EntryOutput) || last.Seq != 0 || last.Data != "legacy\n" {
		t.Fatalf("legacy output event = %+v", last)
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
	hub.SetObserver(func(event RunLogEvent) { order = append(order, "log:"+event.EntryType) })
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
}
