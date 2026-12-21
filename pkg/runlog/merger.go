package runlog

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const textFlushBytes = 4 << 10

// maxToolInputBytes caps one tool call's arguments. Tool output is trimmed
// from both ends, but input had no guard; a very large argument would grow a
// single essential line past the log's per-line bound and make it unreadable.
const maxToolInputBytes = 1 << 20

// maxEntryTextBytes bounds the text one prose or output entry carries. Longer
// text is split across consecutive entries rather than cut, so the text view
// and a stream's bytes stay complete; even fully escaped, one such entry stays
// far below the per-line bound.
const maxEntryTextBytes = 1 << 20

// Pending is an entry a Merger produced, before a Writer gives it a position.
// Essential entries survive the log cap; see Writer.
type Pending struct {
	Entry     Entry
	Essential bool
}

// Merger turns a run's raw inputs into entries without touching storage, so
// the same rules feed both the run log and anything that only needs the text
// view. It is not safe for concurrent use.
//
// Deltas are coalesced into paragraphs. A tool call is recorded once, when
// its input is known: claude announces a call before its arguments finish
// streaming and re-emits it afterwards, and codex resends its status. Its
// outcome is recorded once, from the first tool_result. Reasoning is
// coalesced like prose into entries of its own; a switch between reasoning
// and prose, or across provider steps, ends the paragraph so the log keeps
// their order and step attribution. Todo lists, retries, compaction, and
// unknown provider events are recorded; structural step_start/step_end markers
// are omitted because each entry carries its step directly.
type Merger struct {
	toolOutputHalf int
	// At most one of pendingText and pendingReasoning holds text: a delta of
	// one kind flushes the other first.
	pendingText          strings.Builder
	pendingTextStep      *int
	pendingReasoning     strings.Builder
	pendingReasoningStep *int
	tools                map[string]*toolState
	turn                 uint32
}

type toolState struct {
	tool          Tool
	step          *int
	callWritten   bool
	resultWritten bool
}

// NewMerger returns a Merger keeping toolOutputHalf bytes from each end of a
// tool's output (DefaultToolOutputHalf when not positive).
func NewMerger(toolOutputHalf int) *Merger {
	if toolOutputHalf <= 0 {
		toolOutputHalf = DefaultToolOutputHalf
	}
	return &Merger{toolOutputHalf: toolOutputHalf, tools: map[string]*toolState{}}
}

// Recover seeds the merger from an entry already in the log, so a reopened
// log does not record a tool call or result twice.
func (m *Merger) Recover(entry Entry) {
	if entry.Turn != m.turn || entry.Type == EntryUser {
		m.tools = map[string]*toolState{}
		m.turn = entry.Turn
	}
	if entry.Tool == nil || entry.Tool.ID == "" {
		return
	}
	state := m.tool(entry.Tool.ID)
	switch entry.Type {
	case EntryToolCall:
		state.callWritten = true
		state.tool = writtenCall(*entry.Tool)
	case EntryToolResult:
		state.resultWritten = true
	}
}

// User records user input; the caller starts a new turn.
func (m *Merger) User(text string) []Pending {
	out := m.FlushText()
	m.tools = map[string]*toolState{}
	return append(out, Pending{Entry: Entry{Type: EntryUser, Text: text}, Essential: true})
}

// Output records process output, byte for byte.
func (m *Merger) Output(stream, data string) []Pending {
	if data == "" {
		return nil
	}
	out := m.FlushText()
	for _, part := range splitText(data, maxEntryTextBytes) {
		out = append(out, Pending{Entry: Entry{Type: EntryOutput, Stream: stream, Data: part}})
	}
	return out
}

// EndTurn closes the turn. Its final text is recorded on the turn_end entry
// only, never as prose: runners stream their answer as text deltas, and a
// structured answer as a tool call, so the log already holds it. Older guests
// printed it as process output. A call still waiting for its arguments never
// gets them once the turn is over, so it is forgotten.
func (m *Merger) EndTurn(stopReason, finalText string) []Pending {
	m.forgetUnannounced()
	return append(m.FlushText(), Pending{Entry: Entry{Type: EntryTurnEnd, StopReason: stopReason, FinalText: finalText}, Essential: true})
}

// Quiescent reports whether every input the merger took in has become an
// entry: no prose or reasoning waits for a newline and no tool call for its
// arguments. Only then can its state be rebuilt from the log alone (see
// Recover), which a commit requires.
func (m *Merger) Quiescent() bool {
	if m.pendingText.Len() > 0 || m.pendingReasoning.Len() > 0 {
		return false
	}
	for _, state := range m.tools {
		if state.awaitingArguments() {
			return false
		}
	}
	return true
}

// forgetUnannounced drops calls that will never get their arguments.
func (m *Merger) forgetUnannounced() {
	for id, state := range m.tools {
		if state.awaitingArguments() {
			delete(m.tools, id)
		}
	}
}

// awaitingArguments reports a call announced before its arguments, which has
// no entry yet.
func (s *toolState) awaitingArguments() bool {
	return !s.callWritten && !s.resultWritten
}

// FlushText emits prose and reasoning still held for coalescing.
func (m *Merger) FlushText() []Pending {
	return append(m.flushProse(), m.flushReasoning()...)
}

func (m *Merger) flushProse() []Pending {
	step := m.pendingTextStep
	m.pendingTextStep = nil
	return flushBuffer(&m.pendingText, EntryText, step)
}

func (m *Merger) flushReasoning() []Pending {
	step := m.pendingReasoningStep
	m.pendingReasoningStep = nil
	return flushBuffer(&m.pendingReasoning, EntryReasoning, step)
}

func flushBuffer(buf *strings.Builder, typ EntryType, step *int) []Pending {
	if buf.Len() == 0 {
		return nil
	}
	text := buf.String()
	buf.Reset()
	return textEntries(typ, text, step)
}

// textEntries records prose or reasoning, split into entries of at most
// maxEntryTextBytes.
func textEntries(typ EntryType, text string, step *int) []Pending {
	parts := splitText(text, maxEntryTextBytes)
	out := make([]Pending, 0, len(parts))
	for _, part := range parts {
		out = append(out, Pending{Entry: Entry{Type: typ, Step: cloneInt(step), Text: part}})
	}
	return out
}

// splitText cuts s into pieces of at most n bytes (n > 0), at rune starts
// where the input is valid UTF-8, so no piece ends in half a character.
func splitText(s string, n int) []string {
	var parts []string
	for len(s) > n {
		head := runePrefix(s, n)
		if head == "" {
			// No rune start in reach: invalid input, cut at the byte bound.
			head = s[:n]
		}
		parts = append(parts, head)
		s = s[len(head):]
	}
	return append(parts, s)
}

// runePrefix returns the longest prefix of s of at most n bytes that does not
// end inside a UTF-8 sequence, backing off at most one sequence's length.
func runePrefix(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	cut := n
	for back := 0; back < utf8.UTFMax-1 && cut > 0 && !utf8.RuneStart(s[cut]); back++ {
		cut--
	}
	if !utf8.RuneStart(s[cut]) {
		cut = n
	}
	return s[:cut]
}

// agentEvent mirrors the provider-neutral AgentEvent union of the runtime
// (runtime/javascript/src/agent-event.ts).
type agentEvent struct {
	Kind            string          `json:"kind"`
	Step            *int            `json:"step"`
	Text            string          `json:"text"`
	ID              string          `json:"id"`
	ParentToolUseID string          `json:"parentToolUseId"`
	Name            string          `json:"name"`
	ToolKind        string          `json:"toolKind"`
	Status          string          `json:"status"`
	Input           json.RawMessage `json:"input"`
	Changes         []FileChange    `json:"changes"`
	Command         string          `json:"command"`
	ExitCode        *int            `json:"exitCode"`
	OK              *bool           `json:"ok"`
	Output          string          `json:"output"`
	Error           string          `json:"error"`

	Items []TodoItem `json:"items"`

	Scope            string   `json:"scope"`
	Model            string   `json:"model"`
	InputTokens      *int64   `json:"inputTokens"`
	OutputTokens     *int64   `json:"outputTokens"`
	ReasoningTokens  *int64   `json:"reasoningTokens"`
	CachedTokens     *int64   `json:"cachedTokens"`
	CacheWriteTokens *int64   `json:"cacheWriteTokens"`
	CostUSD          *float64 `json:"costUsd"`

	TokenUsage *struct {
		InputTokens              *int64   `json:"inputTokens"`
		OutputTokens             *int64   `json:"outputTokens"`
		ReasoningOutputTokens    *int64   `json:"reasoningOutputTokens"`
		CacheReadInputTokens     *int64   `json:"cacheReadInputTokens"`
		CacheCreationInputTokens *int64   `json:"cacheCreationInputTokens"`
		CostUSD                  *float64 `json:"costUsd"`
	} `json:"tokenUsage"`

	Reason      string `json:"reason"`
	Attempt     int    `json:"attempt"`
	MaxAttempts *int   `json:"maxAttempts"`
	Phase       string `json:"phase"`

	Severity  string `json:"severity"`
	Code      string `json:"code"`
	Retryable *bool  `json:"retryable"`
	Message   string `json:"message"`
}

// Event merges one runtime agent event.
func (m *Merger) Event(raw []byte) ([]Pending, error) {
	var event agentEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return nil, fmt.Errorf("decode agent event: %w", err)
	}
	switch event.Kind {
	case "text_delta":
		return m.textDelta(event.Text, event.Step), nil
	case "reasoning_delta":
		return m.reasoningDelta(event.Text, event.Step), nil
	case "tool_call":
		return m.toolCall(event), nil
	case "tool_result":
		return m.toolResult(event), nil
	case "todo":
		return append(m.FlushText(), Pending{
			Entry:     Entry{Type: EntryTodo, Step: cloneInt(event.Step), Todo: &Todo{Items: append([]TodoItem(nil), event.Items...)}},
			Essential: true,
		}), nil
	case "usage":
		usage := &Usage{Scope: event.Scope, Model: event.Model, LegacyTokenUsage: LegacyTokenUsage{
			InputTokens: event.InputTokens, OutputTokens: event.OutputTokens, ReasoningTokens: event.ReasoningTokens,
			CachedTokens: event.CachedTokens, CacheWriteTokens: event.CacheWriteTokens, CostUSD: event.CostUSD,
		}}
		if u := event.TokenUsage; u != nil {
			usage.Normalized = &TokenUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
				ReasoningOutputTokens: u.ReasoningOutputTokens, CacheReadInputTokens: u.CacheReadInputTokens,
				CacheCreationInputTokens: u.CacheCreationInputTokens, CostUSD: u.CostUSD}
		}
		return append(m.FlushText(), Pending{Entry: Entry{Type: EntryUsage, Step: cloneInt(event.Step), Usage: usage}, Essential: true}), nil
	case "retry":
		return append(m.FlushText(), Pending{
			Entry: Entry{
				Type:  EntryRetry,
				Step:  cloneInt(event.Step),
				Retry: &Retry{Reason: event.Reason, Attempt: event.Attempt, MaxAttempts: cloneInt(event.MaxAttempts), Message: event.Message},
			},
			Essential: true,
		}), nil
	case "compaction":
		return append(m.FlushText(), Pending{
			Entry:     Entry{Type: EntryCompaction, Step: cloneInt(event.Step), Compaction: &Compaction{Phase: event.Phase}},
			Essential: true,
		}), nil
	case "error":
		return append(m.FlushText(), Pending{
			Entry:     Entry{Type: EntryError, Step: cloneInt(event.Step), Text: event.Message, Severity: event.Severity, Code: event.Code, Retryable: cloneBool(event.Retryable)},
			Essential: true,
		}), nil
	case "", "step_start", "step_end":
		return nil, nil
	default:
		return append(m.FlushText(), Pending{
			Entry: Entry{
				Type:     EntryRawEvent,
				Step:     cloneInt(event.Step),
				RawEvent: &RawEvent{Name: event.Kind, Text: event.Text, PayloadJSON: strings.TrimSpace(string(raw))},
			},
			Essential: true,
		}), nil
	}
}

func (m *Merger) textDelta(text string, step *int) []Pending {
	if text == "" {
		return nil
	}
	out := m.flushReasoning()
	if m.pendingText.Len() > 0 && !sameIntPtr(m.pendingTextStep, step) {
		out = append(out, m.flushProse()...)
	}
	m.pendingTextStep = cloneInt(step)
	emitted := coalesce(&m.pendingText, EntryText, text, m.pendingTextStep)
	if m.pendingText.Len() == 0 {
		m.pendingTextStep = nil
	}
	return append(out, emitted...)
}

func (m *Merger) reasoningDelta(text string, step *int) []Pending {
	if text == "" {
		return nil
	}
	out := m.flushProse()
	if m.pendingReasoning.Len() > 0 && !sameIntPtr(m.pendingReasoningStep, step) {
		out = append(out, m.flushReasoning()...)
	}
	m.pendingReasoningStep = cloneInt(step)
	emitted := coalesce(&m.pendingReasoning, EntryReasoning, text, m.pendingReasoningStep)
	if m.pendingReasoning.Len() == 0 {
		m.pendingReasoningStep = nil
	}
	return append(out, emitted...)
}

// coalesce adds a delta to buf and emits the complete lines it then holds,
// or all of it once it reaches textFlushBytes.
func coalesce(buf *strings.Builder, typ EntryType, text string, step *int) []Pending {
	buf.WriteString(text)
	pending := buf.String()
	if len(pending) >= textFlushBytes {
		buf.Reset()
		return textEntries(typ, pending, step)
	}
	cut := strings.LastIndexByte(pending, '\n')
	if cut < 0 {
		return nil
	}
	buf.Reset()
	buf.WriteString(pending[cut+1:])
	return textEntries(typ, pending[:cut+1], step)
}

func cloneInt(v *int) *int {
	if v == nil {
		return nil
	}
	n := *v
	return &n
}

func cloneBool(v *bool) *bool {
	if v == nil {
		return nil
	}
	b := *v
	return &b
}

func sameIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (m *Merger) tool(id string) *toolState {
	state := m.tools[id]
	if state == nil {
		state = &toolState{tool: Tool{ID: id}}
		m.tools[id] = state
	}
	return state
}

func (m *Merger) toolCall(event agentEvent) []Pending {
	if event.ID == "" {
		return nil
	}
	state := m.tool(event.ID)
	tool := &state.tool
	if state.callWritten {
		// Only what the result entry repeats is still needed; the
		// arguments are already in the log.
		if event.ParentToolUseID != "" {
			tool.ParentID = event.ParentToolUseID
		}
		if event.ExitCode != nil {
			code := *event.ExitCode
			tool.ExitCode = &code
		}
		return nil
	}
	if event.Step != nil {
		state.step = cloneInt(event.Step)
	}
	if event.Name != "" {
		tool.Name = event.Name
	}
	if event.ToolKind != "" {
		tool.Kind = event.ToolKind
	}
	if event.ParentToolUseID != "" {
		tool.ParentID = event.ParentToolUseID
	}
	if event.Command != "" {
		tool.Command = event.Command
	}
	if toolInputText(event.Input) != "" {
		tool.Input = clampToolInput(event.Input, maxToolInputBytes)
	}
	if len(event.Changes) > 0 {
		tool.Changes = append([]FileChange(nil), event.Changes...)
	}
	if event.ExitCode != nil {
		code := *event.ExitCode
		tool.ExitCode = &code
	}
	if tool.Command == "" && toolInputText(tool.Input) == "" && len(tool.Changes) == 0 && event.Status == "in_progress" {
		// Arguments are still streaming; wait for the completed re-emit or
		// the result, whichever comes first.
		return nil
	}
	return m.emitToolCall(state)
}

func (m *Merger) emitToolCall(state *toolState) []Pending {
	call := state.tool
	call.ExitCode = nil
	state.callWritten = true
	state.tool = writtenCall(state.tool)
	return append(m.FlushText(), Pending{Entry: Entry{Type: EntryToolCall, Step: cloneInt(state.step), Tool: &call}, Essential: true})
}

// writtenCall keeps what a tool's result entry repeats from its call. Once
// the call is in the log its arguments, which may be large, are not needed;
// Recover rebuilds the same state from the call entry.
func writtenCall(tool Tool) Tool {
	return Tool{ID: tool.ID, ParentID: tool.ParentID, Name: tool.Name, ExitCode: tool.ExitCode}
}

// clampToolInput keeps a tool call's arguments within limit bytes while
// staying valid JSON, so the entry always serializes. An oversized input
// degrades to a string that keeps its head and a truncation marker.
func clampToolInput(input json.RawMessage, limit int) json.RawMessage {
	if len(input) <= limit {
		return input
	}
	head := runePrefix(string(input), limit)
	out, err := json.Marshal(head + "\n[… tool input truncated …]")
	if err != nil {
		return json.RawMessage(`"[tool input truncated]"`)
	}
	return out
}

func (m *Merger) toolResult(event agentEvent) []Pending {
	if event.ID == "" {
		return nil
	}
	state := m.tool(event.ID)
	if state.resultWritten {
		return nil
	}
	// claude reports a subagent's tool calls' parent on their results only.
	if event.ParentToolUseID != "" {
		state.tool.ParentID = event.ParentToolUseID
	}
	var out []Pending
	if !state.callWritten {
		out = m.emitToolCall(state)
	}
	out = append(out, m.FlushText()...)
	output, outputBytes := truncateMiddle(event.Output, m.toolOutputHalf)
	// A failing tool's error often carries its whole stderr; it is kept like
	// the output, from both ends, so the essential result line stays small.
	failure, _ := truncateMiddle(event.Error, m.toolOutputHalf)
	result := Tool{
		ID: state.tool.ID, ParentID: state.tool.ParentID, Name: state.tool.Name,
		OK: event.OK, ExitCode: state.tool.ExitCode,
		Output: output, OutputBytes: outputBytes, Error: failure,
	}
	if event.ExitCode != nil {
		code := *event.ExitCode
		result.ExitCode = &code
	}
	state.resultWritten = true
	return append(out, Pending{Entry: Entry{Type: EntryToolResult, Step: cloneInt(event.Step), Tool: &result}, Essential: true})
}

// truncateMiddle keeps half bytes from each end of s and reports the
// original length when it had to cut. Cuts land on rune boundaries.
func truncateMiddle(s string, half int) (string, int) {
	if half <= 0 || len(s) <= 2*half {
		return s, 0
	}
	head := s[:half]
	for len(head) > 0 && !validRuneEnd(head) {
		head = head[:len(head)-1]
	}
	tail := s[len(s)-half:]
	for len(tail) > 0 && (tail[0]&0xC0) == 0x80 {
		tail = tail[1:]
	}
	return head + fmt.Sprintf("\n[… %d bytes omitted …]\n", len(s)-len(head)-len(tail)) + tail, len(s)
}

func validRuneEnd(s string) bool {
	// Walk back over continuation bytes to the lead byte and check the
	// sequence it starts is complete.
	i := len(s) - 1
	for i > 0 && (s[i]&0xC0) == 0x80 {
		i--
	}
	lead := s[i]
	need := 1
	switch {
	case lead&0xE0 == 0xC0:
		need = 2
	case lead&0xF0 == 0xE0:
		need = 3
	case lead&0xF8 == 0xF0:
		need = 4
	}
	return len(s)-i >= need
}

// StreamedFinalTextOverlap returns the length of the longest prefix of
// finalText that the prose logged so far ends with. A provider may deliver
// its answer only on the terminal result, whole or after streaming part of
// it; the rest, finalText[overlap:], is what the text view still lacks.
//
// Requiring finalText to be prefixed by the whole prose log would only hold
// for the first turn of a run that never used a tool: tool activity splits a
// turn's prose in the transcript, and every turn after the first is preceded
// by another turn's prose. Matching the overlap instead keeps the reconciliation
// anchored on what this turn actually streamed, so an unstreamed tail still
// lands in the log.
//
// The overlap is computed with the KMP prefix function over
// finalText + sentinel + the tail of logged, keeping the cost linear in
// len(finalText). The sentinel is only assumed to be rare, not absent, so the
// result is verified before it is trusted.
func StreamedFinalTextOverlap(logged, finalText string) int {
	if finalText == "" || logged == "" {
		return 0
	}
	if len(logged) > len(finalText) {
		logged = logged[len(logged)-len(finalText):]
	}
	combined := finalText + "\x00" + logged
	failure := make([]int, len(combined))
	for i := 1; i < len(combined); i++ {
		length := failure[i-1]
		for length > 0 && combined[i] != combined[length] {
			length = failure[length-1]
		}
		if combined[i] == combined[length] {
			length++
		}
		failure[i] = length
	}
	overlap := failure[len(combined)-1]
	if overlap > len(finalText) || !strings.HasSuffix(logged, finalText[:overlap]) {
		return 0
	}
	return overlap
}
