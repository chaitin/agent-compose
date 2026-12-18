package runlog

import (
	"strings"
	"testing"
)

func TestInvocationLogsIsolateOverlappingToolIDsAndFinalText(t *testing.T) {
	w, path := openTest(t, Options{})
	for _, id := range []string{"a1", "a2"} {
		if err := w.StartInvocation(id, "prompt "+id); err != nil {
			t.Fatal(err)
		}
		if err := w.AppendInvocationEvent(id, []byte(`{"kind":"tool_call","id":"same-tool","name":"shell","status":"completed","input":{"command":"pwd"}}`)); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"a1", "a2"} {
		if err := w.AppendInvocationEvent(id, []byte(`{"kind":"text_delta","text":"answer `+id+`"}`)); err != nil {
			t.Fatal(err)
		}
		if err := w.EndInvocation(id, "stop", "answer "+id); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.AppendOutput("stdout", "shell continued\n"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := ReadEntries(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls, ends := map[string]int{}, map[string]int{}
	for i, entry := range entries {
		if entry.Seq != uint64(i+1) {
			t.Fatalf("non-monotonic sequence: %#v", entry)
		}
		if entry.Type == EntryToolCall {
			calls[entry.InvocationID]++
		}
		if entry.Type == EntryTurnEnd {
			ends[entry.InvocationID]++
		}
	}
	if calls["a1"] != 1 || calls["a2"] != 1 || ends["a1"] != 1 || ends["a2"] != 1 {
		t.Fatalf("calls %v, ends %v", calls, ends)
	}
	text := RenderText(entries)
	if strings.Count(text, "answer a1") != 1 || strings.Count(text, "answer a2") != 1 || !strings.HasSuffix(text, "shell continued\n") {
		t.Fatalf("rendered text %q", text)
	}
	reopened, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if err := reopened.StartInvocation("a1", "duplicate"); err == nil {
		t.Fatal("reopened log forgot invocation identity")
	}
}

func TestInvocationLogFlushesInArrivalOrder(t *testing.T) {
	w, path := openTest(t, Options{})
	if err := w.StartInvocation("a", "prompt"); err != nil {
		t.Fatal(err)
	}
	if err := w.AppendInvocationEvent("a", []byte(`{"kind":"text_delta","text":"first"}`)); err != nil {
		t.Fatal(err)
	}
	if err := w.AppendOutput("stdout", "middle"); err != nil {
		t.Fatal(err)
	}
	if err := w.AppendInvocationEvent("a", []byte(`{"kind":"text_delta","text":"last"}`)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := ReadEntries(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := RenderText(entries); got != "firstmiddlelast" {
		t.Fatalf("text = %q", got)
	}
}

func TestInvocationErrorAfterResultKeepsIdentityAndOneTurnEnd(t *testing.T) {
	w, path := openTest(t, Options{})
	if err := w.StartInvocation("a", "prompt"); err != nil {
		t.Fatal(err)
	}
	if err := w.EndInvocation("a", "stop", "answer"); err != nil {
		t.Fatal(err)
	}
	if err := w.AppendInvocationError("a", "exit_failed", "process exited 7"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := ReadEntries(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	ends, failures := 0, 0
	for _, entry := range entries {
		if entry.Type == EntryTurnEnd {
			ends++
		}
		if entry.Type == EntryError {
			failures++
			if entry.InvocationID != "a" || entry.Code != "exit_failed" {
				t.Fatalf("error lost origin: %#v", entry)
			}
		}
	}
	if ends != 1 || failures != 1 {
		t.Fatalf("ends=%d failures=%d", ends, failures)
	}
}

func TestInvocationSummaryScopesToolsAndUsageToEachCall(t *testing.T) {
	summary := Summarize([]Entry{
		{InvocationID: "a1", Turn: 1, Type: EntryToolCall, Tool: &Tool{ID: "same"}},
		{InvocationID: "a2", Turn: 1, Type: EntryToolCall, Tool: &Tool{ID: "same"}},
		{InvocationID: "a1", Turn: 1, Type: EntryUsage, Usage: &Usage{Scope: "run", LegacyTokenUsage: LegacyTokenUsage{InputTokens: tokenCount(100)}}},
		{InvocationID: "a1", Turn: 1, Type: EntryUsage, Usage: &Usage{Scope: "step", LegacyTokenUsage: LegacyTokenUsage{InputTokens: tokenCount(100)}}},
		{InvocationID: "a2", Turn: 1, Type: EntryUsage, Usage: &Usage{Scope: "turn", LegacyTokenUsage: LegacyTokenUsage{InputTokens: tokenCount(5)}}},
	})
	if summary.ToolCalls != 2 || summary.Turns != 2 || summary.InputTokens != 105 {
		t.Fatalf("summary mixes invocation identities or scopes: %#v", summary)
	}
}

// The answer reaches the cell's text view once, whether the call streamed all
// of it, part of it, or none of it alongside its other events.
func TestInvocationTextViewHasTheFinalAnswerOnce(t *testing.T) {
	for _, test := range []struct {
		name   string
		events []string
	}{
		{name: "terminal only after usage", events: []string{`{"kind":"usage","scope":"run","inputTokens":10}`}},
		{name: "streamed whole", events: []string{`{"kind":"text_delta","text":"The answer is 42."}`}},
		{name: "streamed part", events: []string{`{"kind":"text_delta","text":"The answer"}`, `{"kind":"usage","scope":"run","inputTokens":10}`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			w, path := openTest(t, Options{})
			if err := w.StartInvocation("call", "question"); err != nil {
				t.Fatal(err)
			}
			for _, event := range test.events {
				if err := w.AppendInvocationEvent("call", []byte(event)); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.EndInvocation("call", "completed", "The answer is 42."); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			entries, err := ReadEntries(path, 0)
			if err != nil {
				t.Fatal(err)
			}
			if text := RenderText(entries); text != "The answer is 42." {
				t.Fatalf("text = %q, entries=%+v", text, entries)
			}
		})
	}
}

func TestInvocationLegacyResultRetainsFinalAnswer(t *testing.T) {
	w, path := openTest(t, Options{})
	if err := w.StartInvocation("legacy", "prompt"); err != nil {
		t.Fatal(err)
	}
	if err := w.EndInvocation("legacy", "stop", "legacy answer"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := ReadEntries(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if text := RenderText(entries); text != "legacy answer" {
		t.Fatalf("text = %q", text)
	}
}
