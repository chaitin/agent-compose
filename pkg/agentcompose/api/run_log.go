package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runlog"
	"github.com/chaitin/agent-compose/pkg/runs"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

func runMessageToProto(event domain.ProjectRunEventRecord) *agentcomposev2.RunMessage {
	role := agentcomposev2.RunMessageRole_RUN_MESSAGE_ROLE_UNSPECIFIED
	switch event.Kind {
	case domain.ProjectRunEventKindUserMessage:
		role = agentcomposev2.RunMessageRole_RUN_MESSAGE_ROLE_USER
	case domain.ProjectRunEventKindAgentMessage:
		role = agentcomposev2.RunMessageRole_RUN_MESSAGE_ROLE_AGENT
	}
	return &agentcomposev2.RunMessage{
		Id: event.ID, RunId: event.RunID, Role: role, Text: event.Text, Agent: event.Agent,
		LogSeq: event.LogSeq, StopReason: event.StopReason, CreatedAt: timestamppb.New(event.CreatedAt),
	}
}

func runLogSummaryToProto(summaryJSON string) *agentcomposev2.RunLogSummary {
	if strings.TrimSpace(summaryJSON) == "" {
		return nil
	}
	var summary runlog.Summary
	if json.Unmarshal([]byte(summaryJSON), &summary) != nil {
		return nil
	}
	out := &agentcomposev2.RunLogSummary{
		Turns: uint32(summary.Turns), ToolCalls: uint32(summary.ToolCalls), ToolFailures: uint32(summary.ToolFailures),
		InputTokens: summary.InputTokens, OutputTokens: summary.OutputTokens, ReasoningTokens: summary.ReasoningTokens,
		CachedTokens: summary.CachedTokens, CostUsd: summary.CostUSD, LastError: summary.LastError, Truncated: summary.Truncated,
		LastSeq: summary.LastSeq, ModelId: summary.ModelID, Usage: runTokenUsageToProto(summary.Usage),
	}
	return out
}

func runTokenUsageToProto(u *runlog.TokenUsage) *agentcomposev2.RunTokenUsage {
	if !u.Reported() {
		return nil
	}
	return &agentcomposev2.RunTokenUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
		ReasoningOutputTokens: u.ReasoningOutputTokens, CacheReadInputTokens: u.CacheReadInputTokens,
		CacheCreationInputTokens: u.CacheCreationInputTokens, CostUsd: u.CostUSD, TotalTokens: u.TotalTokens()}
}

// followRunLogEntries serves a structured FollowRunLogs: the run's log
// entries after start_seq, then, with follow, new entries until the run ends.
// A run that predates run logs gets one chunk saying so.
func (h *RunHandler) followRunLogEntries(ctx context.Context, req *connect.Request[agentcomposev2.FollowRunLogsRequest], run domain.ProjectRunRecord, stream *connect.ServerStream[agentcomposev2.RunLogChunk]) error {
	if run.LogFormat != runlog.FormatJSONL {
		return stream.Send(&agentcomposev2.RunLogChunk{
			IsFinal: true, LegacyFormat: true, RunStatus: ProjectRunStatusToProto(run.Status),
			CreatedAt: FormatProjectTime(time.Now().UTC()), Run: ProjectRunSummaryToProto(run),
		})
	}
	seq := req.Msg.GetStartSeq()
	filter := runlog.EntryFilter{EndSeq: req.Msg.GetEndSeq(), Turn: req.Msg.GetTurn()}
	if filter.EndSeq > 0 && filter.EndSeq < seq {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("end_seq (%d) must be greater than or equal to start_seq (%d)", filter.EndSeq, seq))
	}
	if filter.EndSeq > 0 && seq >= filter.EndSeq {
		return stream.Send(&agentcomposev2.RunLogChunk{
			IsFinal: true, RunStatus: ProjectRunStatusToProto(run.Status),
			CreatedAt: FormatProjectTime(time.Now().UTC()), Run: ProjectRunSummaryToProto(run),
		})
	}
	var consumed int64
	var sub *runs.RunLogSubscription
	if req.Msg.GetFollow() && h.runLogs != nil {
		sub = h.runLogs.Subscribe(run.RunID)
		if sub != nil {
			defer sub.Close()
		}
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		done, err := sendRunLogEntries(stream, run, &seq, &consumed, filter)
		if err != nil {
			return err
		}
		if done || !req.Msg.GetFollow() || runs.StatusIsTerminal(run.Status) {
			return stream.Send(&agentcomposev2.RunLogChunk{
				IsFinal: true, RunStatus: ProjectRunStatusToProto(run.Status),
				CreatedAt: FormatProjectTime(time.Now().UTC()), Run: ProjectRunSummaryToProto(run),
			})
		}
		if err := waitForRunLog(ctx, sub, ticker, seq); err != nil {
			return err
		}
		current, err := h.projectRunForLogRequest(ctx, req.Msg.GetProjectId(), run.RunID)
		if err != nil {
			return err
		}
		run = current
	}
}

// waitForRunLog returns when an entry after seq is published or the poll
// interval passes; polling also notices the run reaching a terminal state.
func waitForRunLog(ctx context.Context, sub *runs.RunLogSubscription, ticker *time.Ticker, seq uint64) error {
	var events <-chan runs.RunLogEvent
	if sub != nil {
		events = sub.C()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			return nil
		case event, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if event.Seq > seq {
				return nil
			}
		}
	}
}

// runLogReadError maps a failure to read a run's log onto the wire. An
// archived log is a precondition, not a server fault: the log is in the
// archive, and the run's conversation and summary are still served. The
// archive's host path stays out of the message; it is an operator detail.
func runLogReadError(err error) error {
	if errors.Is(err, runlog.ErrArchived) {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%w; ListRunMessages and the run summary remain available", runlog.ErrArchived))
	}
	return connect.NewError(connect.CodeInternal, err)
}

// runLogEntriesPerChunk bounds one structured chunk, and how many entries a
// reader holds at a time while catching up on a long log.
const runLogEntriesPerChunk = 200

func sendRunLogEntries(stream *connect.ServerStream[agentcomposev2.RunLogChunk], run domain.ProjectRunRecord, seq *uint64, consumed *int64, filter runlog.EntryFilter) (bool, error) {
	for {
		// Entries at or before seq are skipped: a torn line re-read after it
		// was completed must not be sent twice.
		filter.AfterSeq = *seq
		entries, next, done, err := runlog.ReadEntryBatchFiltered(run.LogsPath, *consumed, filter, runLogEntriesPerChunk)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, runLogReadError(err)
		}
		*consumed = next
		if len(entries) == 0 {
			return done, nil
		}
		chunk := &agentcomposev2.RunLogChunk{CreatedAt: FormatProjectTime(time.Now().UTC())}
		// A scheduler cell has no Agent Run status; leave it unset rather
		// than let an empty status normalize to pending.
		if strings.TrimSpace(run.Status) != "" {
			chunk.RunStatus = ProjectRunStatusToProto(run.Status)
		}
		for _, entry := range entries {
			chunk.Entries = append(chunk.Entries, RunLogEntryToProto(entry))
		}
		if err := stream.Send(chunk); err != nil {
			return false, err
		}
		*seq = entries[len(entries)-1].Seq
		if done || len(entries) < runLogEntriesPerChunk {
			return done, nil
		}
	}
}

// RunLogEntryToProto maps one run log entry onto the wire.
func RunLogEntryToProto(entry runlog.Entry) *agentcomposev2.RunLogEntry {
	out := &agentcomposev2.RunLogEntry{InvocationId: entry.InvocationID, Seq: entry.Seq, CreatedAt: timestamppb.New(entry.Time), Turn: entry.Turn, TextOffset: entry.TextOffset}
	if entry.Step != nil && *entry.Step >= 0 {
		step := uint32(*entry.Step)
		out.Step = &step
	}
	switch entry.Type {
	case runlog.EntryUser:
		out.Entry = &agentcomposev2.RunLogEntry_UserInput{UserInput: &agentcomposev2.RunLogUserInput{Text: entry.Text, Initial: entry.Initial}}
	case runlog.EntryText:
		out.Entry = &agentcomposev2.RunLogEntry_Text{Text: &agentcomposev2.RunLogText{Text: entry.Text}}
	case runlog.EntryReasoning:
		out.Entry = &agentcomposev2.RunLogEntry_Reasoning{Reasoning: &agentcomposev2.RunLogReasoning{Text: entry.Text}}
	case runlog.EntryToolCall:
		if tool := entry.Tool; tool != nil {
			call := &agentcomposev2.RunLogToolCall{
				Id: tool.ID, ParentId: tool.ParentID, Name: tool.Name, Kind: tool.Kind, Command: tool.Command, InputJson: string(tool.Input),
			}
			for _, change := range tool.Changes {
				call.Changes = append(call.Changes, &agentcomposev2.RunLogFileChange{Path: change.Path, Kind: change.Kind})
			}
			out.Entry = &agentcomposev2.RunLogEntry_ToolCall{ToolCall: call}
		}
	case runlog.EntryToolResult:
		if tool := entry.Tool; tool != nil {
			result := &agentcomposev2.RunLogToolResult{
				Id: tool.ID, ParentId: tool.ParentID, Name: tool.Name, Ok: tool.OK,
				Output: tool.Output, OutputBytes: uint64(tool.OutputBytes), Error: tool.Error,
			}
			if tool.ExitCode != nil {
				code := int32(*tool.ExitCode)
				result.ExitCode = &code
			}
			out.Entry = &agentcomposev2.RunLogEntry_ToolResult{ToolResult: result}
		}
	case runlog.EntryUsage:
		if usage := entry.Usage; usage != nil {
			legacy := usage.LegacyTokenUsage
			out.Entry = &agentcomposev2.RunLogEntry_Usage{Usage: &agentcomposev2.RunLogUsage{
				Scope: usage.Scope, Model: usage.Model, TokenUsage: runTokenUsageToProto(usage.Normalized), InputTokens: valueOrZero(legacy.InputTokens), OutputTokens: valueOrZero(legacy.OutputTokens),
				ReasoningTokens: valueOrZero(legacy.ReasoningTokens), CachedTokens: valueOrZero(legacy.CachedTokens), CacheWriteTokens: valueOrZero(legacy.CacheWriteTokens), CostUsd: valueOrZero(legacy.CostUSD),
			}}
		}
	case runlog.EntryError:
		out.Entry = &agentcomposev2.RunLogEntry_Error{Error: &agentcomposev2.RunLogError{Message: entry.Text, Severity: entry.Severity, Code: entry.Code, Retryable: entry.Retryable}}
	case runlog.EntryOutput:
		out.Entry = &agentcomposev2.RunLogEntry_Output{Output: &agentcomposev2.RunLogOutput{Stream: entry.Stream, Data: entry.Data}}
	case runlog.EntryTurnEnd:
		out.Entry = &agentcomposev2.RunLogEntry_TurnEnd{TurnEnd: &agentcomposev2.RunLogTurnEnd{StopReason: entry.StopReason, FinalText: entry.FinalText}}
	case runlog.EntryTruncated:
		out.Entry = &agentcomposev2.RunLogEntry_Truncated{Truncated: &agentcomposev2.RunLogTruncated{DroppedBytes: entry.DroppedBytes, Reasoning: entry.Reasoning}}
	case runlog.EntryTodo:
		if entry.Todo != nil {
			todo := &agentcomposev2.RunLogTodo{Items: make([]*agentcomposev2.RunLogTodoItem, 0, len(entry.Todo.Items))}
			for _, item := range entry.Todo.Items {
				todo.Items = append(todo.Items, &agentcomposev2.RunLogTodoItem{Text: item.Text, Completed: item.Completed})
			}
			out.Entry = &agentcomposev2.RunLogEntry_Todo{Todo: todo}
		}
	case runlog.EntryRetry:
		if entry.Retry != nil {
			retry := &agentcomposev2.RunLogRetry{
				Reason: entry.Retry.Reason, Attempt: uint32(max(entry.Retry.Attempt, 0)), Message: entry.Retry.Message,
			}
			if entry.Retry.MaxAttempts != nil && *entry.Retry.MaxAttempts >= 0 {
				v := uint32(*entry.Retry.MaxAttempts)
				retry.MaxAttempts = &v
			}
			out.Entry = &agentcomposev2.RunLogEntry_Retry{Retry: retry}
		}
	case runlog.EntryCompaction:
		if entry.Compaction != nil {
			out.Entry = &agentcomposev2.RunLogEntry_Compaction{Compaction: &agentcomposev2.RunLogCompaction{Phase: entry.Compaction.Phase}}
		}
	case runlog.EntryRawEvent:
		if entry.RawEvent != nil {
			out.Entry = &agentcomposev2.RunLogEntry_RawEvent{RawEvent: &agentcomposev2.RunLogRawEvent{
				Name: entry.RawEvent.Name, Text: entry.RawEvent.Text, PayloadJson: entry.RawEvent.PayloadJSON,
			}}
		}
	}
	return out
}

// SchedulerRunGetter resolves a persisted scheduler run by its id.
type SchedulerRunGetter interface {
	GetSchedulerRunByID(ctx context.Context, runID string) (domain.SchedulerRunSummary, error)
}

type schedulerCellLogs struct {
	dataRoot string
	runs     SchedulerRunGetter
}

// WithSchedulerCellLogs lets FollowRunLogs serve the cell logs scheduler
// runs keep under dataRoot.
func (h *RunHandler) WithSchedulerCellLogs(dataRoot string, schedulerRuns SchedulerRunGetter) *RunHandler {
	h.cells = schedulerCellLogs{dataRoot: strings.TrimSpace(dataRoot), runs: schedulerRuns}
	return h
}

// followSchedulerCellLog serves the log of one shell/exec cell of a scheduler
// run, in text or structured form, as it stands.
func (h *RunHandler) followSchedulerCellLog(ctx context.Context, req *connect.Request[agentcomposev2.FollowRunLogsRequest], stream *connect.ServerStream[agentcomposev2.RunLogChunk]) error {
	schedulerRunID := strings.TrimSpace(req.Msg.GetSchedulerRunId())
	cellID := strings.TrimSpace(req.Msg.GetCellId())
	if schedulerRunID == "" || cellID == "" {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("scheduler_run_id and cell_id are both required for a scheduler cell"))
	}
	if strings.ContainsAny(cellID, `/\`) || cellID == "." || cellID == ".." {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid cell id %q", cellID))
	}
	if h.cells.dataRoot == "" || h.cells.runs == nil {
		return connect.NewError(connect.CodeUnimplemented, fmt.Errorf("scheduler cell logs are not available"))
	}
	schedulerRun, err := h.cells.runs.GetSchedulerRunByID(ctx, schedulerRunID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, domain.ErrNotFound) {
			return connect.NewError(connect.CodeNotFound, fmt.Errorf("scheduler run %s not found", schedulerRunID))
		}
		return ConnectErrorForDomainKind(err, ResourceRun)
	}
	path, pathErr := runlog.SchedulerCellPath(h.cells.dataRoot, schedulerRun.SchedulerID, schedulerRunID, cellID)
	if pathErr != nil {
		return connect.NewError(connect.CodeInternal, pathErr)
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if archived := runlog.Archived(path); errors.Is(archived, runlog.ErrArchived) {
				// The marker names a host path; keep it out of the response.
				return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("scheduler cell %s: %w; its scheduler events remain available", cellID, runlog.ErrArchived))
			}
			return connect.NewError(connect.CodeNotFound, fmt.Errorf("scheduler cell %s has no log", cellID))
		}
		return connect.NewError(connect.CodeInternal, err)
	}
	final := &agentcomposev2.RunLogChunk{IsFinal: true, CreatedAt: FormatProjectTime(time.Now().UTC())}
	if req.Msg.GetStructured() {
		seq := req.Msg.GetStartSeq()
		filter := runlog.EntryFilter{EndSeq: req.Msg.GetEndSeq(), Turn: req.Msg.GetTurn()}
		if filter.EndSeq > 0 && filter.EndSeq < seq {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("end_seq (%d) must be greater than or equal to start_seq (%d)", filter.EndSeq, seq))
		}
		var consumed int64
		if _, err := sendRunLogEntries(stream, domain.ProjectRunRecord{LogsPath: path}, &seq, &consumed, filter); err != nil {
			return err
		}
		return stream.Send(final)
	}
	offset, err := initialRunLogOffset(path, int(req.Msg.GetTailLines()), req.Msg.GetStartOffset(), req.Msg.GetTailSet() || req.Msg.GetTailLines() > 0)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	text, err := openRunLogText(path)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	defer func() { _ = text.close() }()
	for {
		data, next, atEnd, err := readRunLogChunk(text, offset)
		if err != nil {
			return connect.NewError(connect.CodeInternal, err)
		}
		if data != "" {
			if err := stream.Send(&agentcomposev2.RunLogChunk{Data: data, Offset: next, CreatedAt: FormatProjectTime(time.Now().UTC())}); err != nil {
				return err
			}
		}
		offset = next
		if atEnd || data == "" {
			final.Offset = offset
			return stream.Send(final)
		}
	}
}

func valueOrZero[T int64 | float64](v *T) T {
	if v != nil {
		return *v
	}
	return 0
}
