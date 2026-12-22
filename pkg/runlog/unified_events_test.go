package runlog

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestUnifiedAgentEventsPreserveStepAndStructuredKinds(t *testing.T) {
	w, path := openTest(t, Options{})
	if _, err := w.AppendInitialPrompt("investigate"); err != nil {
		t.Fatal(err)
	}
	mustEvent(t, w, `{"kind":"step_start","step":1}`)
	mustEvent(t, w, `{"kind":"reasoning_delta","step":1,"text":"check logs"}`)
	mustEvent(t, w, `{"kind":"reasoning_delta","step":2,"text":"next step thought"}`)
	mustEvent(t, w, `{"kind":"text_delta","step":1,"text":"part one"}`)
	mustEvent(t, w, `{"kind":"text_delta","step":2,"text":"part two"}`)
	mustEvent(t, w, `{"kind":"todo","step":2,"items":[{"text":"inspect","completed":true},{"text":"fix","completed":false}]}`)
	mustEvent(t, w, `{"kind":"tool_call","step":2,"id":"t1","name":"Bash","toolKind":"execute","status":"in_progress"}`)
	mustEvent(t, w, `{"kind":"tool_call","step":2,"id":"t1","name":"Bash","toolKind":"execute","status":"completed","command":"ls"}`)
	mustEvent(t, w, `{"kind":"tool_result","step":2,"id":"t1","ok":true,"output":"ok\n"}`)
	mustEvent(t, w, `{"kind":"retry","step":2,"reason":"rate_limit","attempt":1,"maxAttempts":3,"message":"slow down"}`)
	mustEvent(t, w, `{"kind":"compaction","step":2,"phase":"start"}`)
	mustEvent(t, w, `{"kind":"compaction","step":2,"phase":"end"}`)
	mustEvent(t, w, `{"kind":"error","step":2,"severity":"warning","code":"rate_limit","retryable":true,"message":"retrying"}`)
	mustEvent(t, w, `{"kind":"provider.custom","step":2,"text":"custom note","extra":42}`)
	mustEvent(t, w, `{"kind":"step_end","step":2,"stopReason":"stop"}`)
	if _, err := w.EndTurn("stop", "part onepart two", nil); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	entries, err := ReadEntries(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantTypes := "user,reasoning,reasoning,text,text,todo,tool_call,tool_result,retry,compaction,compaction,error,raw_event,turn_end"
	if got := types(entries); got != wantTypes {
		t.Fatalf("entry types = %s, want %s", got, wantTypes)
	}

	assertStep := func(idx int, want int) {
		t.Helper()
		if entries[idx].Step == nil || *entries[idx].Step != want {
			t.Fatalf("entry %d (%s) step = %v, want %d", idx, entries[idx].Type, entries[idx].Step, want)
		}
	}
	assertStep(1, 1)
	assertStep(2, 2)
	assertStep(3, 1)
	assertStep(4, 2)
	assertStep(5, 2)
	assertStep(6, 2)
	assertStep(7, 2)
	assertStep(8, 2)
	assertStep(9, 2)
	assertStep(10, 2)
	assertStep(11, 2)
	assertStep(12, 2)

	if entries[1].Text != "check logs" || entries[2].Text != "next step thought" {
		t.Fatalf("reasoning split across steps failed: %q / %q", entries[1].Text, entries[2].Text)
	}
	if entries[3].Text != "part one" || entries[4].Text != "part two" {
		t.Fatalf("text split across steps failed: %q / %q", entries[3].Text, entries[4].Text)
	}
	if entries[5].Todo == nil || len(entries[5].Todo.Items) != 2 || !entries[5].Todo.Items[0].Completed || entries[5].Todo.Items[1].Text != "fix" {
		t.Fatalf("todo = %#v", entries[5].Todo)
	}
	if entries[8].Retry == nil || entries[8].Retry.Reason != "rate_limit" || entries[8].Retry.Attempt != 1 || entries[8].Retry.MaxAttempts == nil || *entries[8].Retry.MaxAttempts != 3 || entries[8].Retry.Message != "slow down" {
		t.Fatalf("retry = %#v", entries[8].Retry)
	}
	if entries[9].Compaction == nil || entries[9].Compaction.Phase != "start" || entries[10].Compaction == nil || entries[10].Compaction.Phase != "end" {
		t.Fatalf("compaction = %#v / %#v", entries[9].Compaction, entries[10].Compaction)
	}
	if entries[11].Retryable == nil || !*entries[11].Retryable || entries[11].Code != "rate_limit" {
		t.Fatalf("error = %#v", entries[11])
	}
	if entries[12].RawEvent == nil || entries[12].RawEvent.Name != "provider.custom" || entries[12].RawEvent.Text != "custom note" || !strings.Contains(entries[12].RawEvent.PayloadJSON, `"extra":42`) {
		t.Fatalf("raw_event = %#v", entries[12].RawEvent)
	}
	// New structured kinds must not alter the text view.
	for _, idx := range []int{5, 8, 9, 10, 12} {
		if rendered := Render(entries[idx]); rendered != "" {
			t.Fatalf("Render(%s) = %q, want empty", entries[idx].Type, rendered)
		}
	}
}

func TestReadEntryBatchFilteredByTurnAndSeqBounds(t *testing.T) {
	w, path := openTest(t, Options{})
	if _, err := w.AppendInitialPrompt("turn 1 prompt"); err != nil {
		t.Fatal(err)
	}
	mustEvent(t, w, `{"kind":"text_delta","text":"answer 1\n"}`)
	turn1End, err := w.EndTurn("stop", "answer 1\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	turn2Start, err := w.AppendUser("turn 2 prompt")
	if err != nil {
		t.Fatal(err)
	}
	mustEvent(t, w, `{"kind":"text_delta","text":"answer 2\n"}`)
	turn2End, err := w.EndTurn("stop", "answer 2\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	turn1Entries, _, done, err := ReadEntryBatchFiltered(path, 0, EntryFilter{Turn: 1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !done || types(turn1Entries) != "user,text,turn_end" || turn1Entries[len(turn1Entries)-1].Seq != turn1End.Seq {
		t.Fatalf("turn 1 entries = %s (done=%v)", types(turn1Entries), done)
	}

	turn2Entries, _, done, err := ReadEntryBatchFiltered(path, 0, EntryFilter{Turn: 2}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !done || types(turn2Entries) != "user,text,turn_end" || turn2Entries[0].Seq != turn2Start.Seq || turn2Entries[len(turn2Entries)-1].Seq != turn2End.Seq {
		t.Fatalf("turn 2 entries = %s (done=%v)", types(turn2Entries), done)
	}

	sliceEntries, _, done, err := ReadEntryBatchFiltered(path, 0, EntryFilter{AfterSeq: turn2Start.Seq - 1, EndSeq: turn2End.Seq - 1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !done || types(sliceEntries) != "user,text" {
		t.Fatalf("seq slice = %s (done=%v)", types(sliceEntries), done)
	}

	// Satisfied bounds must report done immediately even when skipping past AfterSeq.
	emptyEnd, _, done, err := ReadEntryBatchFiltered(path, 0, EntryFilter{AfterSeq: turn2End.Seq, EndSeq: turn2End.Seq}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !done || len(emptyEnd) != 0 {
		t.Fatalf("AfterSeq==EndSeq got %d entries (done=%v), want 0 and done=true", len(emptyEnd), done)
	}

	emptyTurnAtEnd, _, done, err := ReadEntryBatchFiltered(path, 0, EntryFilter{AfterSeq: turn1End.Seq, Turn: 1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !done || len(emptyTurnAtEnd) != 0 {
		t.Fatalf("AfterSeq==turn1End got %d entries (done=%v), want 0 and done=true", len(emptyTurnAtEnd), done)
	}

	emptyTurnPastEnd, _, done, err := ReadEntryBatchFiltered(path, 0, EntryFilter{AfterSeq: turn2End.Seq, Turn: 1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !done || len(emptyTurnPastEnd) != 0 {
		t.Fatalf("AfterSeq>turn1End got %d entries (done=%v), want 0 and done=true", len(emptyTurnPastEnd), done)
	}
}

func TestCappedLogDropsNonEssentialUnifiedEventsButKeepsEssentialEntries(t *testing.T) {
	w, path := openTest(t, Options{MaxBytes: 600})
	if _, err := w.AppendInitialPrompt("go"); err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("x", 40) + "\n"
	for range 10 {
		if err := w.AppendOutput("stdout", line); err != nil {
			t.Fatal(err)
		}
	}
	if !w.truncated {
		t.Fatal("cap not reached")
	}
	sizeBeforeBurst := w.size
	bulk := strings.Repeat("y", 1<<10)
	for range 200 {
		mustEvent(t, w, `{"kind":"provider.custom","text":"`+bulk+`"}`)
		mustEvent(t, w, `{"kind":"todo","items":[{"text":"`+bulk+`","completed":false}]}`)
		mustEvent(t, w, `{"kind":"retry","reason":"rate_limit","attempt":1,"message":"`+bulk+`"}`)
		mustEvent(t, w, `{"kind":"compaction","phase":"start"}`)
	}
	if w.size != sizeBeforeBurst {
		t.Fatalf("capped log grew from %d to %d bytes on non-essential burst", sizeBeforeBurst, w.size)
	}
	mustEvent(t, w, `{"kind":"error","severity":"error","code":"E_TEST","message":"kept"}`)
	if _, err := w.EndTurn("stop", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > sizeBeforeBurst+4096 {
		t.Fatalf("capped log file size = %d, want bounded near %d", info.Size(), sizeBeforeBurst)
	}

	entries, err := ReadEntries(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := types(entries)
	for _, dropped := range []EntryType{EntryRawEvent, EntryTodo, EntryRetry, EntryCompaction} {
		if strings.Contains(got, string(dropped)) {
			t.Fatalf("capped log kept non-essential %s entry: %s", dropped, got)
		}
	}
	if !strings.HasSuffix(got, "error,turn_end") {
		t.Fatalf("capped log lost essential entries: %s", got)
	}
}

func TestFitLineShrinksOversizedUnifiedEventFields(t *testing.T) {
	w, path := openTest(t, Options{})
	hugeText := strings.Repeat("x", int(maxLogLineBytes))
	rawPayload, err := json.Marshal(map[string]any{"kind": "provider.huge", "text": hugeText})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AppendAgentEvent(rawPayload); err != nil {
		t.Fatalf("AppendAgentEvent oversized raw_event: %v", err)
	}
	todoPayload, err := json.Marshal(map[string]any{
		"kind":  "todo",
		"items": []map[string]any{{"text": hugeText, "completed": false}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AppendAgentEvent(todoPayload); err != nil {
		t.Fatalf("AppendAgentEvent oversized todo: %v", err)
	}
	retryPayload, err := json.Marshal(map[string]any{
		"kind": "retry", "reason": hugeText, "attempt": 1, "message": hugeText,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AppendAgentEvent(retryPayload); err != nil {
		t.Fatalf("AppendAgentEvent oversized retry: %v", err)
	}
	compactionPayload, err := json.Marshal(map[string]any{"kind": "compaction", "phase": hugeText})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AppendAgentEvent(compactionPayload); err != nil {
		t.Fatalf("AppendAgentEvent oversized compaction: %v", err)
	}
	errorPayload, err := json.Marshal(map[string]any{"kind": "error", "severity": hugeText, "message": "boom"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AppendAgentEvent(errorPayload); err != nil {
		t.Fatalf("AppendAgentEvent oversized error severity: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := ReadEntries(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := types(entries); got != "raw_event,todo,retry,compaction,error" {
		t.Fatalf("types = %s", got)
	}
	if !strings.Contains(entries[0].RawEvent.PayloadJSON, "bytes omitted") {
		t.Fatalf("raw_event payload was not clamped")
	}
	if !strings.Contains(entries[1].Todo.Items[0].Text, "bytes omitted") {
		t.Fatalf("todo item was not clamped")
	}
	if !strings.Contains(entries[2].Retry.Reason, "bytes omitted") || !strings.Contains(entries[2].Retry.Message, "bytes omitted") {
		t.Fatalf("retry fields were not clamped")
	}
	if !strings.Contains(entries[3].Compaction.Phase, "bytes omitted") {
		t.Fatalf("compaction phase was not clamped")
	}
	if !strings.Contains(entries[4].Severity, "bytes omitted") {
		t.Fatalf("error severity was not clamped")
	}
}
