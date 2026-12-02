package runlog

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestReasoningIsRecordedInOrderOutsideTheTextView(t *testing.T) {
	w, path := openTest(t, Options{})
	if _, err := w.AppendInitialPrompt("list files"); err != nil {
		t.Fatal(err)
	}
	// claude: a thinking block, then prose, a tool call, and more thinking.
	mustEvent(t, w, `{"kind":"reasoning_delta","text":"The user wants "}`)
	mustEvent(t, w, `{"kind":"reasoning_delta","text":"a listing."}`)
	mustEvent(t, w, `{"kind":"text_delta","text":"Let me look."}`)
	mustEvent(t, w, `{"kind":"tool_call","id":"t1","name":"Bash","toolKind":"execute","status":"completed","command":"ls"}`)
	mustEvent(t, w, `{"kind":"tool_result","id":"t1","ok":true,"output":"a\n"}`)
	mustEvent(t, w, `{"kind":"reasoning_delta","text":"One file.\nDone."}`)
	mustEvent(t, w, `{"kind":"text_delta","text":"One file."}`)
	if _, err := w.EndTurn("stop", "One file.", nil); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := ReadEntries(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := "user,reasoning,text,tool_call,tool_result,reasoning,reasoning,text,turn_end"
	if got := types(entries); got != want {
		t.Fatalf("entries = %s, want %s", got, want)
	}
	var reasoning []string
	for _, e := range entries {
		if e.Type == EntryReasoning {
			reasoning = append(reasoning, e.Text)
		}
	}
	if got := strings.Join(reasoning, "|"); got != "The user wants a listing.|One file.\n|Done." {
		t.Fatalf("reasoning = %q", got)
	}
	// The text view reads as it did before reasoning was recorded, and a
	// reasoning entry sits at the offset of the text after it.
	if got := RenderText(entries); strings.Contains(got, "listing") || strings.Contains(got, "Done.") {
		t.Fatalf("text view shows reasoning: %q", got)
	}
	if entries[1].TextOffset != entries[2].TextOffset {
		t.Fatalf("reasoning offset %d, next %d", entries[1].TextOffset, entries[2].TextOffset)
	}
}

func TestHeldReasoningKeepsTheMergerBusy(t *testing.T) {
	m := NewMerger(0)
	if out, _ := m.Event([]byte(`{"kind":"reasoning_delta","text":"thinking"}`)); len(out) != 0 {
		t.Fatalf("an open line was emitted: %#v", out)
	}
	if m.Quiescent() {
		t.Fatal("merger is quiescent while reasoning is held")
	}
	out := m.FlushText()
	if len(out) != 1 || out[0].Entry.Type != EntryReasoning || out[0].Entry.Text != "thinking" || out[0].Essential {
		t.Fatalf("flushed = %#v", out)
	}
	if !m.Quiescent() {
		t.Fatal("merger is busy after a flush")
	}
}

func TestReasoningStopsAtItsOwnBudget(t *testing.T) {
	w, path := openTest(t, Options{MaxReasoningBytes: 600})
	_, _ = w.AppendUser("go")
	for i := 0; i < 10; i++ {
		mustEvent(t, w, `{"kind":"reasoning_delta","text":"`+strings.Repeat("r", 100)+`\n"}`)
		mustEvent(t, w, `{"kind":"text_delta","text":"step\n"}`)
	}
	if _, err := w.EndTurn("stop", "", nil); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	entries, _ := ReadEntries(path, 0)
	var reasoning, prose, markers int
	for _, e := range entries {
		switch e.Type {
		case EntryReasoning:
			reasoning++
		case EntryText:
			prose++
		case EntryTruncated:
			markers++
			if !e.Reasoning {
				t.Fatalf("prose marker %#v", e)
			}
		}
	}
	// Reasoning stops once with one marker; prose goes on, and the text view
	// shows no truncation.
	if reasoning == 0 || reasoning >= 10 || markers != 1 || prose != 10 {
		t.Fatalf("reasoning %d, prose %d, markers %d: %s", reasoning, prose, markers, types(entries))
	}
	if got := RenderText(entries); strings.Contains(got, "truncated") {
		t.Fatalf("text view = %q", got)
	}
	if Summarize(entries).Truncated {
		t.Fatal("summary reports the log truncated though only reasoning stopped")
	}
}

func TestReasoningDoesNotCrowdOutOutput(t *testing.T) {
	w, path := openTest(t, Options{MaxBytes: 2 << 10, MaxReasoningBytes: 64 << 10})
	_, _ = w.AppendUser("go")
	for i := 0; i < 20; i++ {
		mustEvent(t, w, `{"kind":"reasoning_delta","text":"`+strings.Repeat("r", 1000)+`\n"}`)
	}
	_ = w.AppendOutput("stdout", strings.Repeat("x", 1000))
	_ = w.Close()
	entries, _ := ReadEntries(path, 0)
	if got := types(entries); got != "user"+strings.Repeat(",reasoning", 20)+",output" {
		t.Fatalf("entries = %s", got)
	}
}

func TestReopenKeepsTheReasoningBudget(t *testing.T) {
	w, path := openTest(t, Options{MaxReasoningBytes: 400})
	_, _ = w.AppendUser("go")
	mustEvent(t, w, `{"kind":"reasoning_delta","text":"`+strings.Repeat("r", 200)+`\n"}`)
	_ = w.Close()

	// The first entry's bytes still count: the next one no longer fits.
	reopened, err := Open(path, Options{MaxReasoningBytes: 400})
	if err != nil {
		t.Fatal(err)
	}
	mustEvent(t, reopened, `{"kind":"reasoning_delta","text":"`+strings.Repeat("s", 200)+`\n"}`)
	_ = reopened.Close()

	// Once capped, a reopened writer stays capped.
	again, err := Open(path, Options{MaxReasoningBytes: 400})
	if err != nil {
		t.Fatal(err)
	}
	mustEvent(t, again, `{"kind":"reasoning_delta","text":"t\n"}`)
	_ = again.Close()

	entries, _ := ReadEntries(path, 0)
	if got := types(entries); got != "user,reasoning,truncated" {
		t.Fatalf("entries = %s", got)
	}
}

func TestReasoningBudgetDefaultsToAQuarterOfTheCap(t *testing.T) {
	for _, tc := range []struct{ max, want int64 }{
		{0, DefaultRunLogMaxBytes / 4},
		{2 << 20, 512 << 10},
		{Uncapped, Uncapped},
	} {
		w, _ := openTest(t, Options{MaxBytes: tc.max})
		if w.opts.MaxReasoningBytes != tc.want {
			t.Fatalf("MaxBytes %d: reasoning budget %d, want %d", tc.max, w.opts.MaxReasoningBytes, tc.want)
		}
		_ = w.Close()
	}
}

// A journaled log commits after every record that appended a line, so
// reasoning brings commits of its own. Those are reasoning's cost too, and
// must not use up the budget prose and output share, before or after a
// restart.
func TestReasoningCommitsDoNotCrowdOutOutput(t *testing.T) {
	for _, restart := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), FileName)
		opts := Options{MaxBytes: 32 << 10}
		w, err := Open(path, opts)
		if err != nil {
			t.Fatal(err)
		}
		state := `{"consumer":"` + strings.Repeat("s", 64) + `"}`
		mustCommit(t, w, 0, state)
		for i := 1; i <= 100; i++ {
			if restart && i == 50 {
				_ = w.Close()
				if w, err = Open(path, opts); err != nil {
					t.Fatal(err)
				}
			}
			w.SetSourceOffset(uint64(i * 100))
			mustEvent(t, w, `{"kind":"reasoning_delta","text":"r\n"}`)
			mustCommit(t, w, uint64(i*100), state)
		}
		w.SetSourceOffset(10100)
		if err := w.AppendOutput("stdout", strings.Repeat("x", 28<<10)); err != nil {
			t.Fatal(err)
		}
		mustCommit(t, w, 10100, state)
		_ = w.Close()
		entries, _ := ReadEntries(path, 0)
		var kept int
		for _, e := range entries {
			if e.Type == EntryOutput {
				kept += len(e.Data)
			}
			if e.Type == EntryTruncated && !e.Reasoning {
				t.Fatalf("restart=%v: output was capped: %#v", restart, e)
			}
		}
		if kept != 28<<10 {
			t.Fatalf("restart=%v: kept %d of %d output bytes", restart, kept, 28<<10)
		}
	}
}
