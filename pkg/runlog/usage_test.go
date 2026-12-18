package runlog

import "testing"

func tokenCount(n int64) *int64 { return &n }

func TestUsageSummaryPreservesPresenceAndSelectsOneScope(t *testing.T) {
	w, path := openTest(t, Options{})
	mustEvent(t, w, `{"kind":"usage","scope":"step","inputTokens":80,"outputTokens":20,"tokenUsage":{"inputTokens":100,"outputTokens":20,"cacheCreationInputTokens":20}}`)
	mustEvent(t, w, `{"kind":"usage","scope":"turn","model":"sdk-label","inputTokens":78,"outputTokens":13,"reasoningTokens":8,"cachedTokens":20,"tokenUsage":{"inputTokens":101,"outputTokens":21,"reasoningOutputTokens":8,"cacheReadInputTokens":20,"cacheCreationInputTokens":0}}`)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	summary, err := SummarizeLog(path)
	if err != nil {
		t.Fatal(err)
	}
	u := summary.Usage
	if u == nil || countOrZero(u.TotalTokens()) != 122 || countOrZero(u.OutputTokens) != 21 || countOrZero(u.ReasoningOutputTokens) != 8 || u.CacheCreationInputTokens == nil || *u.CacheCreationInputTokens != 0 || countOrZero(u.CacheReadInputTokens) != 20 {
		t.Fatalf("unexpected summary: %+v", u)
	}
	if summary.InputTokens != 78 || summary.CachedTokens != 20 || summary.OutputTokens != 13 {
		t.Fatalf("legacy summary changed: %+v", summary)
	}
}

func TestUsageSummaryPreservesLegacyScopeWithoutInferringNormalizedCounters(t *testing.T) {
	summary := Summarize([]Entry{
		{Type: EntryUsage, Usage: &Usage{Scope: "step", LegacyTokenUsage: LegacyTokenUsage{InputTokens: tokenCount(3)}, Normalized: &TokenUsage{InputTokens: tokenCount(7)}}},
		{Type: EntryUsage, Usage: &Usage{Scope: "run"}},
	})
	if summary.InputTokens != 0 || summary.Usage == nil || countOrZero(summary.Usage.InputTokens) != 7 {
		t.Fatalf("legacy selects the highest scope present; normalized selects the highest reported scope: %+v", summary)
	}
}

func TestUsageSummaryDoesNotInferFromLegacyCounters(t *testing.T) {
	u := Summarize([]Entry{{Type: EntryUsage, Usage: &Usage{Scope: "turn", LegacyTokenUsage: LegacyTokenUsage{InputTokens: tokenCount(10)}}}})
	if u.Usage != nil || u.InputTokens != 10 {
		t.Fatalf("legacy counters must not become normalized: %+v", u)
	}
}

func TestModelIDSurvivesWithoutUsage(t *testing.T) {
	w, path := openTest(t, Options{})
	if err := w.RecordModelID("company/gpt-5.4"); err != nil {
		t.Fatal(err)
	}
	mustEvent(t, w, `{"kind":"error","message":"upstream rejected the request","severity":"error"}`)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	summary, err := SummarizeLog(path)
	if err != nil || summary.ModelID != "company/gpt-5.4" || summary.Usage != nil || summary.LastSeq != 1 {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}
	entries, err := ReadEntries(path, 0)
	if err != nil || len(entries) != 1 || entries[0].Type != EntryError {
		t.Fatalf("control data must not appear in log entries: %+v err=%v", entries, err)
	}
}
