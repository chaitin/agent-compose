package runlog

import "testing"

func tokenCount(n int64) *int64 { return &n }

func TestUsageSummaryPreservesPresenceAndSelectsOneScope(t *testing.T) {
	m := NewMerger(0)
	var entries []Entry
	for _, raw := range []string{
		`{"kind":"usage","scope":"step","modelAddress":"company/gpt-5.4","inputTokens":100,"outputTokens":20,"cacheWriteTokens":20}`,
		`{"kind":"usage","scope":"turn","model":"sdk-label","modelAddress":"company/gpt-5.4","inputTokens":101,"outputTokens":21,"cachedTokens":0,"cacheWriteTokens":0}`,
	} {
		pending, err := m.Event([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range pending {
			entries = append(entries, p.Entry)
		}
	}
	summary := Summarize(entries)
	u := summary.Usage
	if u == nil || u.ModelAddress != "company/gpt-5.4" || countOrZero(u.InputTokens) != 101 || countOrZero(u.OutputTokens) != 21 || u.CacheWriteTokens == nil || *u.CacheWriteTokens != 0 || u.CachedTokens == nil || *u.CachedTokens != 0 || u.Partial {
		t.Fatalf("unexpected summary: %+v", u)
	}
	entries = append(entries, Entry{Turn: 2, Type: EntryTruncated}, Entry{Turn: 2, Type: EntryTurnEnd})
	if u := Summarize(entries).Usage; u == nil || !u.Partial {
		t.Fatalf("unreported turn should be partial: %+v", u)
	}
	if u := Summarize([]Entry{{Type: EntryUsage, Usage: &Usage{Scope: "turn"}}}).Usage; u != nil {
		t.Fatalf("empty usage should not fabricate counters: %+v", u)
	}
}

func TestUsageSummaryFlagsMissingCacheReads(t *testing.T) {
	usage := Summarize([]Entry{
		{Type: EntryUsage, Turn: 1, Usage: &Usage{Scope: "turn", TokenUsage: TokenUsage{InputTokens: tokenCount(4), OutputTokens: tokenCount(1), CachedTokens: tokenCount(2)}}},
		{Type: EntryUsage, Turn: 2, Usage: &Usage{Scope: "turn", TokenUsage: TokenUsage{InputTokens: tokenCount(3), OutputTokens: tokenCount(1)}}},
	}).Usage
	if usage == nil || !usage.Partial || countOrZero(usage.CachedTokens) != 2 {
		t.Fatalf("known cache reads must be preserved but marked partial: %+v", usage)
	}
}
