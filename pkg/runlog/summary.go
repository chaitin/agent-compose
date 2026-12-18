package runlog

import (
	"cmp"
	"encoding/json"
	"slices"
)

// Tool IDs are unique within an SDK invocation and provider turn.
type toolIdentity struct {
	invocation string
	turn       uint32
	id         string
}

// Summary is what a run list needs without reading the whole log.
type Summary struct {
	Turns           int     `json:"turns,omitempty"`
	ToolCalls       int     `json:"tool_calls,omitempty"`
	ToolFailures    int     `json:"tool_failures,omitempty"`
	InputTokens     int64   `json:"input_tokens,omitempty"`
	OutputTokens    int64   `json:"output_tokens,omitempty"`
	ReasoningTokens int64   `json:"reasoning_tokens,omitempty"`
	CachedTokens    int64   `json:"cached_tokens,omitempty"`
	CostUSD         float64 `json:"cost_usd,omitempty"`
	LastError       string  `json:"last_error,omitempty"`
	Truncated       bool    `json:"truncated,omitempty"`
	// LastSeq is the sequence of the log's last entry. A writer numbers
	// entries densely from 1, so a reader holding every entry up to LastSeq
	// holds the whole log.
	LastSeq uint64      `json:"last_seq,omitempty"`
	Usage   *TokenUsage `json:"usage,omitempty"`
	ModelID string      `json:"model_id,omitempty"`
}

// Summarize folds entries into a Summary. Providers report usage at
// different scopes (step, turn or run), and records of different scopes must
// not be added together, so each turn counts its coarsest scope present and
// the totals add the turns up. A turn cut short never reports its coarse
// total, so choosing one scope for the whole run would drop that turn's steps.
func Summarize(entries []Entry) Summary {
	s := newSummarizer()
	for _, entry := range entries {
		s.add(entry)
	}
	return s.result()
}

// SummarizeLog folds the run log at path into a Summary as it reads it, so
// summarizing a large log does not hold it in memory.
func SummarizeLog(path string) (Summary, error) {
	s := newSummarizer()
	err := scanLog(path, true, func(entry Entry) bool {
		s.add(entry)
		return true
	})
	if err != nil {
		return Summary{}, err
	}
	return s.result(), nil
}

type turnIdentity struct {
	invocation string
	turn       uint32
}

type summarizer struct {
	summary Summary
	turns   map[turnIdentity]struct{}
	tools   map[toolIdentity]struct{}
	// usage holds each turn's usage totals by scope.
	usage map[turnIdentity]map[string]*scopedTokenUsage
}

type scopedTokenUsage struct {
	normalized TokenUsage
	legacy     LegacyTokenUsage
}

func newSummarizer() *summarizer {
	return &summarizer{
		turns: map[turnIdentity]struct{}{},
		tools: map[toolIdentity]struct{}{},
		usage: map[turnIdentity]map[string]*scopedTokenUsage{},
	}
}

func (s *summarizer) add(entry Entry) {
	s.summary.LastSeq = max(s.summary.LastSeq, entry.Seq)
	if entry.Turn > 0 && entry.Type != EntryTruncated {
		s.turns[turnIdentity{entry.InvocationID, entry.Turn}] = struct{}{}
	}
	switch entry.Type {
	case EntryToolCall:
		if entry.Tool != nil {
			s.tools[toolIdentity{invocation: entry.InvocationID, turn: entry.Turn, id: entry.Tool.ID}] = struct{}{}
		}
	case EntryToolResult:
		if entry.Tool != nil && entry.Tool.OK != nil && !*entry.Tool.OK {
			s.summary.ToolFailures++
		}
	case EntryUsage:
		if entry.Usage == nil {
			return
		}
		byScope := s.usage[turnIdentity{entry.InvocationID, entry.Turn}]
		if byScope == nil {
			byScope = map[string]*scopedTokenUsage{}
			s.usage[turnIdentity{entry.InvocationID, entry.Turn}] = byScope
		}
		scope := entry.Usage.Scope
		total := byScope[scope]
		if total == nil {
			total = &scopedTokenUsage{}
			byScope[scope] = total
		}
		total.legacy.add(entry.Usage.LegacyTokenUsage)
		if entry.Usage.Normalized != nil {
			total.normalized.add(*entry.Usage.Normalized)
		}
	case EntryRecord:
		if entry.Name == modelIDRecord {
			_ = json.Unmarshal(entry.Control, &s.summary.ModelID)
		}
	case EntryError:
		if entry.Severity != "warning" {
			s.summary.LastError = entry.Text
		}
	case EntryTruncated:
		// Spent reasoning budget leaves prose, output and tools whole, so the
		// run's log is not reported as missing anything.
		if !entry.Reasoning {
			s.summary.Truncated = true
		}
	}
}

func (s *summarizer) result() Summary {
	summary := s.summary
	summary.Turns = len(s.turns)
	summary.ToolCalls = len(s.tools)
	// Turns are added in order so the cost sums the same way every time.
	turns := make([]turnIdentity, 0, len(s.usage))
	for turn := range s.usage {
		turns = append(turns, turn)
	}
	slices.SortFunc(turns, func(a, b turnIdentity) int {
		if c := cmp.Compare(a.invocation, b.invocation); c != 0 {
			return c
		}
		return cmp.Compare(a.turn, b.turn)
	})
	var usage scopedTokenUsage
	for _, turn := range turns {
		legacyAdded := false
		for _, scope := range []string{"run", "turn", "step", ""} {
			if total := s.usage[turn][scope]; total != nil {
				// v2 has always selected the highest scope present, even if its
				// counters are absent. OTel selects the highest scope with data.
				if !legacyAdded {
					usage.legacy.add(total.legacy)
					legacyAdded = true
				}
				if total.normalized.Reported() {
					usage.normalized.add(total.normalized)
					break
				}
			}
		}
	}
	if usage.normalized.Reported() {
		summary.Usage = &usage.normalized
	}
	summary.InputTokens = countOrZero(usage.legacy.InputTokens)
	summary.OutputTokens = countOrZero(usage.legacy.OutputTokens)
	summary.ReasoningTokens = countOrZero(usage.legacy.ReasoningTokens)
	summary.CachedTokens = countOrZero(usage.legacy.CachedTokens)
	summary.CostUSD = countOrZero(usage.legacy.CostUSD)
	return summary
}
