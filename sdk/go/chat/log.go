package chat

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"time"

	"connectrpc.com/connect"

	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

// LogKind identifies a [LogEntry] variant without a type switch.
type LogKind string

// Log entry kinds.
const (
	LogUserInput  LogKind = "user_input"
	LogText       LogKind = "text"
	LogReasoning  LogKind = "reasoning"
	LogToolCall   LogKind = "tool_call"
	LogToolResult LogKind = "tool_result"
	LogUsage      LogKind = "usage"
	LogError      LogKind = "error"
	LogOutput     LogKind = "output"
	LogTurnEnd    LogKind = "turn_end"
	LogTruncated  LogKind = "truncated"
	LogTodo       LogKind = "todo"
	LogRetry      LogKind = "retry"
	LogCompaction LogKind = "compaction"
	LogRawEvent   LogKind = "raw_event"
)

// LogEntry is one entry of a run's log: the daemon's durable record of what
// happened on each turn, including the tool calls and output that
// [Conversation.History] leaves out. Switch on the concrete type to handle
// the variants.
//
// The log is not the live event stream. Text and reasoning arrive as whole
// paragraphs rather than deltas, a tool call is recorded once its input is
// complete, and a long tool output keeps only its head and tail. Use
// [Reply.Events] to watch a turn as it streams.
type LogEntry interface {
	// Kind reports which variant this is.
	Kind() LogKind
	// Position reports where the entry sits in its run's log.
	Position() LogPosition
	isLogEntry()
}

// LogPosition places a [LogEntry] in its run's log. Every entry embeds one.
type LogPosition struct {
	// RunID is the run the entry belongs to. A conversation spans one run per
	// session, so its log is the concatenation of several runs' logs.
	RunID string
	// Seq orders the entries of one run, starting at 1. It is the cursor
	// [LogOptions.After] resumes from, and what [Message.LogSeq] points at.
	Seq uint64
	// Turn counts the run's turns, starting at 1: one user input and the
	// agent's work until it stopped.
	Turn uint32
	// Step is the provider-reported step within the turn, or nil when the
	// provider did not report one.
	Step *int
	// InvocationID names the agent invocation inside a shell or exec step the
	// entry came from; it is empty for a conversation's own turns.
	InvocationID string
	// Time is when the daemon recorded the entry.
	Time time.Time
}

// Position returns p, so an entry's position is reachable through the
// [LogEntry] interface.
func (p LogPosition) Position() LogPosition { return p }

func (LogPosition) isLogEntry() {}

// UserInputEntry records a message the agent was given.
type UserInputEntry struct {
	LogPosition
	Text string
	// Initial marks the run's opening prompt rather than a later message.
	Initial bool
}

// Kind reports [LogUserInput].
func (*UserInputEntry) Kind() LogKind { return LogUserInput }

// TextEntry records a paragraph of the agent's answer.
type TextEntry struct {
	LogPosition
	Text string
}

// Kind reports [LogText].
func (*TextEntry) Kind() LogKind { return LogText }

// ReasoningEntry records a paragraph of the agent's reasoning, when its
// provider exposes it. Reasoning is held to a budget of its own: once that is
// spent the log records a [TruncatedEntry] with Reasoning set and keeps no
// more reasoning for the run, while text and tool activity go on. A run
// recorded before the daemon kept reasoning has none.
type ReasoningEntry struct {
	LogPosition
	Text string
}

// Kind reports [LogReasoning].
func (*ReasoningEntry) Kind() LogKind { return LogReasoning }

// ToolCallEntry records a tool the agent invoked, once its input was
// complete. Correlate it with its [ToolResultEntry] through ID.
type ToolCallEntry struct {
	LogPosition
	ID string
	// ParentID is the call this one was made from, for sub-agent calls.
	ParentID string
	Name     string
	ToolKind ToolKind
	// Command is present when ToolKind is [ToolExecute].
	Command string
	Input   json.RawMessage
	// Changes lists the files a patch application touched, when the provider
	// reports them.
	Changes []FileChange
}

// Kind reports [LogToolCall].
func (*ToolCallEntry) Kind() LogKind { return LogToolCall }

// ToolResultEntry records what a tool returned.
type ToolResultEntry struct {
	LogPosition
	ID       string
	ParentID string
	Name     string
	// OK is nil when the provider did not report success or failure.
	OK       *bool
	ExitCode *int32
	// Output keeps its head and tail when the original exceeded the log's
	// limit; OutputBytes is then the original size, and zero otherwise.
	Output      string
	OutputBytes uint64
	Error       string
}

// Kind reports [LogToolResult].
func (*ToolResultEntry) Kind() LogKind { return LogToolResult }

// UsageEntry exposes deprecated, provider-specific v2 log counters. Sum only
// records sharing a Scope. For OTel accounting, use the RunLogUsage token_usage
// field in the Proto API, or UsageEvent.TokenUsage for live SDK events.
type UsageEntry struct {
	LogPosition
	Scope            UsageScope
	Model            string
	InputTokens      int64
	OutputTokens     int64
	ReasoningTokens  int64
	CachedTokens     int64
	CacheWriteTokens int64
	CostUSD          float64
	// TokenUsage carries normalized OTel counters when reported by the daemon.
	TokenUsage *TokenUsage
}

// Kind reports [LogUsage].
func (*UsageEntry) Kind() LogKind { return LogUsage }

// ErrorEntry records a problem the agent hit.
type ErrorEntry struct {
	LogPosition
	Message   string
	Severity  Severity
	Code      string
	Retryable *bool
}

// Kind reports [LogError].
func (*ErrorEntry) Kind() LogKind { return LogError }

// OutputEntry records process output outside the agent's own events, such as
// diagnostics the provider CLI printed.
type OutputEntry struct {
	LogPosition
	// Stream is stdout, stderr, or tty for a terminal that merges both.
	Stream string
	// Data is one chunk exactly as written, without line normalization.
	Data string
}

// Kind reports [LogOutput].
func (*OutputEntry) Kind() LogKind { return LogOutput }

// TurnEndEntry closes a turn.
type TurnEndEntry struct {
	LogPosition
	StopReason string
	// FinalText is the turn's answer, the same text its assistant [Message]
	// carries.
	FinalText string
}

// Kind reports [LogTurnEnd].
func (*TurnEndEntry) Kind() LogKind { return LogTurnEnd }

// TruncatedEntry marks entries the daemon did not keep, because the log
// reached its size limit or the run's output buffer overflowed, or, with
// Reasoning set, because reasoning spent its own budget.
type TruncatedEntry struct {
	LogPosition
	// DroppedBytes is how much is missing. It is zero for a Reasoning marker,
	// which is written once, before the reasoning it stands for is produced.
	DroppedBytes uint64
	// Reasoning reports that only reasoning is missing from here on: text,
	// tool calls and output are still recorded in full.
	Reasoning bool
}

// Kind reports [LogTruncated].
func (*TruncatedEntry) Kind() LogKind { return LogTruncated }

// TodoEntry records the agent's current plan.
type TodoEntry struct {
	LogPosition
	Items []TodoItem
}

// Kind reports [LogTodo].
func (*TodoEntry) Kind() LogKind { return LogTodo }

// RetryEntry records that the provider retried a request.
type RetryEntry struct {
	LogPosition
	Reason      RetryReason
	Attempt     int
	MaxAttempts *int
	Message     string
}

// Kind reports [LogRetry].
func (*RetryEntry) Kind() LogKind { return LogRetry }

// CompactionEntry marks the agent compacting its context.
type CompactionEntry struct {
	LogPosition
	Phase CompactionPhase
}

// Kind reports [LogCompaction].
func (*CompactionEntry) Kind() LogKind { return LogCompaction }

// RawEventEntry preserves an unrecognized provider-defined event verbatim.
type RawEventEntry struct {
	LogPosition
	Name        string
	Text        string
	PayloadJSON string
}

// Kind reports [LogRawEvent].
func (*RawEventEntry) Kind() LogKind { return LogRawEvent }

// LogOptions shapes a log read.
type LogOptions struct {
	// After resumes a read after an entry already seen: pass that entry's
	// [LogEntry.Position]. Only RunID and Seq are used. The zero value reads
	// from the start.
	After LogPosition
	// EndSeq stops reading once Seq reaches EndSeq (inclusive). Zero leaves
	// the upper bound unset. Scoped to a single run.
	EndSeq uint64
	// Turn limits the read to entries belonging to this 1-based turn number.
	// Zero reads all turns. Scoped to a single run.
	Turn uint32
	// Follow keeps reading as entries are recorded, until the run ends or ctx
	// is done. For a conversation it follows the run that was latest when the
	// read began; earlier runs have ended and are read as they stand. A run
	// the conversation moves to afterwards, such as after its session
	// restarted, is not picked up: start another read from the last position.
	Follow bool
}

// Log reads the conversation's log, oldest entry first, across every run the
// conversation has occupied.
//
// Runs recorded before the daemon kept run logs have none and contribute no
// entries; their messages are still in [Conversation.History]. A daemon too
// old to serve structured logs fails with [ErrUnsupported].
//
// An iteration that yields an error stops after it, with one exception: a run
// whose log the daemon has archived yields an error matching [ErrArchived],
// and a caller that continues past it reads on from the next run. An archived
// run is one that aged out, so it is usually among a long conversation's
// earliest, and reading the rest should not depend on it.
func (c *Conversation) Log(ctx context.Context, opts LogOptions) iter.Seq2[LogEntry, error] {
	return func(yield func(LogEntry, error) bool) {
		if opts.EndSeq > 0 && opts.EndSeq < opts.After.Seq {
			yield(nil, invalidArgument("Log", "end_seq (%d) must be greater than or equal to after.seq (%d)", opts.EndSeq, opts.After.Seq))
			return
		}
		runs, err := c.runs(ctx, "Log")
		if err != nil {
			yield(nil, err)
			return
		}
		singleRun := opts.EndSeq > 0 || opts.Turn > 0
		if singleRun && opts.After.RunID == "" && len(runs) > 1 {
			yield(nil, invalidArgument("Log", "EndSeq and Turn require After.RunID when a conversation spans multiple runs"))
			return
		}
		first := 0
		if opts.After.RunID != "" {
			first = slices.IndexFunc(runs, func(run *agentcomposev2.RunSummary) bool {
				return run.GetRunId() == opts.After.RunID
			})
			if first < 0 {
				yield(nil, invalidArgument("Log", "run %q is not part of this conversation", opts.After.RunID))
				return
			}
		}
		last := len(runs) - 1
		if singleRun && len(runs) > 0 {
			last = first
		}
		for i := first; i <= last; i++ {
			after := uint64(0)
			if i == first {
				after = opts.After.Seq
			}
			follow := opts.Follow && i == len(runs)-1
			if !c.agent.client.readRunLog(ctx, "Log", c.agent.projectID, runs[i].GetRunId(), after, opts.EndSeq, opts.Turn, follow, yield) {
				return
			}
		}
	}
}

// RunLog reads one run's log by its ID, oldest entry first, for a caller that
// has a run ID rather than a conversation, such as a tool investigating a
// failed run. [LogOptions.After] must name this run or be left empty.
//
// A run recorded before the daemon kept run logs yields no entries. A run
// whose log was archived fails with [ErrArchived]. A daemon too old to serve
// structured logs fails with [ErrUnsupported].
func (c *Client) RunLog(ctx context.Context, runID string, opts LogOptions) iter.Seq2[LogEntry, error] {
	return func(yield func(LogEntry, error) bool) {
		if runID == "" {
			yield(nil, invalidArgument("RunLog", "run ID is required"))
			return
		}
		if opts.After.RunID != "" && opts.After.RunID != runID {
			yield(nil, invalidArgument("RunLog", "position belongs to run %q, not %q", opts.After.RunID, runID))
			return
		}
		if opts.EndSeq > 0 && opts.EndSeq < opts.After.Seq {
			yield(nil, invalidArgument("RunLog", "end_seq (%d) must be greater than or equal to after.seq (%d)", opts.EndSeq, opts.After.Seq))
			return
		}
		c.readRunLog(ctx, "RunLog", "", runID, opts.After.Seq, opts.EndSeq, opts.Turn, opts.Follow, yield)
	}
}

// readRunLog streams one run's entries after seq to yield. It reports whether
// the caller should go on to the next run: false once yield declined an entry
// or an error was yielded, except an archived log the caller chose to pass.
func (c *Client) readRunLog(ctx context.Context, op, projectID, runID string, after, endSeq uint64, turn uint32, follow bool, yield func(LogEntry, error) bool) bool {
	stream, err := c.transport.runs.FollowRunLogs(ctx, connect.NewRequest(&agentcomposev2.FollowRunLogsRequest{
		ProjectId: projectID, RunId: runID, Structured: true, StartSeq: after, EndSeq: endSeq, Turn: turn, Follow: follow,
	}))
	if err != nil {
		return yieldRunLogError(op, err, yield)
	}
	defer func() { _ = stream.Close() }()
	for stream.Receive() {
		chunk := stream.Msg()
		// A daemon that predates structured logs does not know the field
		// asking for them and answers with the text view instead. Reading
		// that as an empty log would hide the run's history.
		if chunk.GetData() != "" {
			yield(nil, unsupported(op, "the daemon does not serve structured run logs; upgrade it to read them"))
			return false
		}
		for _, raw := range chunk.GetEntries() {
			entry := logEntryFromProto(runID, raw)
			if entry == nil {
				continue
			}
			if !yield(entry, nil) {
				return false
			}
		}
		if chunk.GetIsFinal() {
			return true
		}
	}
	if err := stream.Err(); err != nil {
		return yieldRunLogError(op, err, yield)
	}
	return true
}

// yieldRunLogError hands a failed read to yield. Only an archived log lets the
// read go on, and only when the caller continues past it: one run aged out of
// the daemon's keeping says nothing about the runs after it.
func yieldRunLogError(op string, err error, yield func(LogEntry, error) bool) bool {
	failure := fromConnect(op, err)
	return yield(nil, failure) && errors.Is(failure, ErrArchived)
}

// logEntryFromProto maps one wire entry onto its variant. It returns nil for
// an entry kind this build does not know, which a newer daemon may add; the
// log's contract is that readers skip those.
func logEntryFromProto(runID string, raw *agentcomposev2.RunLogEntry) LogEntry {
	at := LogPosition{RunID: runID, Seq: raw.GetSeq(), Turn: raw.GetTurn(), InvocationID: raw.GetInvocationId()}
	if raw.Step != nil {
		step := int(raw.GetStep())
		at.Step = &step
	}
	if raw.GetCreatedAt() != nil {
		at.Time = raw.GetCreatedAt().AsTime()
	}
	switch body := raw.GetEntry().(type) {
	case *agentcomposev2.RunLogEntry_UserInput:
		return &UserInputEntry{LogPosition: at, Text: body.UserInput.GetText(), Initial: body.UserInput.GetInitial()}
	case *agentcomposev2.RunLogEntry_Text:
		return &TextEntry{LogPosition: at, Text: body.Text.GetText()}
	case *agentcomposev2.RunLogEntry_Reasoning:
		return &ReasoningEntry{LogPosition: at, Text: body.Reasoning.GetText()}
	case *agentcomposev2.RunLogEntry_ToolCall:
		call := body.ToolCall
		entry := &ToolCallEntry{
			LogPosition: at, ID: call.GetId(), ParentID: call.GetParentId(), Name: call.GetName(),
			ToolKind: ToolKind(call.GetKind()), Command: call.GetCommand(),
		}
		if input := call.GetInputJson(); input != "" {
			entry.Input = json.RawMessage(input)
		}
		for _, change := range call.GetChanges() {
			entry.Changes = append(entry.Changes, FileChange{Path: change.GetPath(), Kind: change.GetKind()})
		}
		return entry
	case *agentcomposev2.RunLogEntry_ToolResult:
		result := body.ToolResult
		return &ToolResultEntry{
			LogPosition: at, ID: result.GetId(), ParentID: result.GetParentId(), Name: result.GetName(),
			OK: result.Ok, ExitCode: result.ExitCode,
			Output: result.GetOutput(), OutputBytes: result.GetOutputBytes(), Error: result.GetError(),
		}
	case *agentcomposev2.RunLogEntry_Usage:
		usage := body.Usage
		//nolint:staticcheck // Legacy v2 counters stay populated on UsageEntry alongside TokenUsage for backward compatibility.
		entry := &UsageEntry{
			LogPosition: at, Scope: UsageScope(usage.GetScope()), Model: usage.GetModel(),
			InputTokens: usage.GetInputTokens(), OutputTokens: usage.GetOutputTokens(),
			ReasoningTokens: usage.GetReasoningTokens(), CachedTokens: usage.GetCachedTokens(),
			CacheWriteTokens: usage.GetCacheWriteTokens(), CostUSD: usage.GetCostUsd(),
		}
		if tu := usage.GetTokenUsage(); tu != nil {
			entry.TokenUsage = &TokenUsage{
				InputTokens: tu.InputTokens, OutputTokens: tu.OutputTokens, TotalTokens: tu.TotalTokens,
				ReasoningOutputTokens: tu.ReasoningOutputTokens, CacheReadInputTokens: tu.CacheReadInputTokens,
				CacheCreationInputTokens: tu.CacheCreationInputTokens, CostUSD: tu.CostUsd,
			}
		}
		return entry
	case *agentcomposev2.RunLogEntry_Error:
		failure := body.Error
		return &ErrorEntry{
			LogPosition: at, Message: failure.GetMessage(), Severity: Severity(failure.GetSeverity()),
			Code: failure.GetCode(), Retryable: failure.Retryable,
		}
	case *agentcomposev2.RunLogEntry_Output:
		return &OutputEntry{LogPosition: at, Stream: body.Output.GetStream(), Data: body.Output.GetData()}
	case *agentcomposev2.RunLogEntry_TurnEnd:
		return &TurnEndEntry{LogPosition: at, StopReason: body.TurnEnd.GetStopReason(), FinalText: body.TurnEnd.GetFinalText()}
	case *agentcomposev2.RunLogEntry_Truncated:
		return &TruncatedEntry{LogPosition: at, DroppedBytes: body.Truncated.GetDroppedBytes(), Reasoning: body.Truncated.GetReasoning()}
	case *agentcomposev2.RunLogEntry_Todo:
		items := make([]TodoItem, 0, len(body.Todo.GetItems()))
		for _, item := range body.Todo.GetItems() {
			items = append(items, TodoItem{Text: item.GetText(), Completed: item.GetCompleted()})
		}
		return &TodoEntry{LogPosition: at, Items: items}
	case *agentcomposev2.RunLogEntry_Retry:
		retry := body.Retry
		entry := &RetryEntry{
			LogPosition: at, Reason: RetryReason(retry.GetReason()), Attempt: int(retry.GetAttempt()), Message: retry.GetMessage(),
		}
		if retry.MaxAttempts != nil {
			maxAttempts := int(retry.GetMaxAttempts())
			entry.MaxAttempts = &maxAttempts
		}
		return entry
	case *agentcomposev2.RunLogEntry_Compaction:
		return &CompactionEntry{LogPosition: at, Phase: CompactionPhase(body.Compaction.GetPhase())}
	case *agentcomposev2.RunLogEntry_RawEvent:
		rawEvent := body.RawEvent
		return &RawEventEntry{LogPosition: at, Name: rawEvent.GetName(), Text: rawEvent.GetText(), PayloadJSON: rawEvent.GetPayloadJson()}
	default:
		return nil
	}
}
