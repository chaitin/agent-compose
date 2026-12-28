package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/pkg/apierror"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runlog"
	"github.com/chaitin/agent-compose/pkg/runs"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type RunAgentDelegate interface {
	Run(context.Context, runs.RunAgentRequest, *runs.StreamSink) (domain.ProjectRunRecord, error, error)
	StartRun(context.Context, runs.RunAgentRequest) (domain.ProjectRunRecord, error)
	Attach(context.Context, runs.RunAttachReceiver, runs.RunAttachSender) error
}

// ActiveRunStopper is what the handler needs from the app layer to end a run:
// cancelling a run that is still executing, and releasing a run whose staged
// sandbox cleanup has not converged. They are separate operations because they
// make different promises: stop asks the execution to finish and still cleans up
// its runtime, while abandon gives up on that cleanup and records that the
// runtime may still exist.
type ActiveRunStopper interface {
	StopActiveRun(context.Context, string, string) (bool, error)
	AbandonRunCompletion(context.Context, string, string) (domain.ProjectRunRecord, bool, error)
}

type RunStore interface {
	runs.Store
	ListProjectRunsByOptions(context.Context, domain.ProjectRunListOptions) (domain.ProjectRunListResult, error)
	CountProjectRuns(context.Context, domain.ProjectRunListOptions) (int, bool, error)
	ListProjectRunsForSandbox(context.Context, string) ([]domain.ProjectRunRecord, error)
}

type RunEventStore interface {
	HasProjectRunEvents(context.Context, string) (bool, error)
	ListProjectRunEventRunIDsForSandbox(context.Context, string) ([]string, error)
	ListProjectRunEvents(context.Context, string, uint64, int) ([]domain.ProjectRunEventRecord, error)
	ListProjectRunEventsForSandbox(context.Context, string, domain.ProjectRunEventSandboxCursor) ([]domain.ProjectRunEventRecord, error)
	ListProjectRunEventsPage(context.Context, string, int, int) ([]domain.ProjectRunEventRecord, error)
	ListProjectRunEventsForSandboxPage(context.Context, string, int, int) ([]domain.ProjectRunEventRecord, error)
	CountProjectRunEvents(context.Context, string) (int, error)
	CountProjectRunEventsForSandbox(context.Context, string) (int, error)
}

type RunHandler struct {
	agentcomposev2connect.UnimplementedRunServiceHandler
	delegate RunAgentDelegate
	stopper  ActiveRunStopper
	store    RunStore
	runLogs  *runs.RunLogHub
	uploads  RunInputUploadStore
	cells    schedulerCellLogs
}

func NewRunHandler(delegate RunAgentDelegate, store RunStore, stoppers ...ActiveRunStopper) *RunHandler {
	handler := &RunHandler{delegate: delegate, store: store}
	if len(stoppers) > 0 {
		handler.stopper = stoppers[0]
	}
	return handler
}

func NewRunHandlerWithRunLogHub(delegate RunAgentDelegate, store RunStore, hub *runs.RunLogHub, stoppers ...ActiveRunStopper) *RunHandler {
	handler := NewRunHandler(delegate, store, stoppers...)
	handler.runLogs = hub
	return handler
}

func (h *RunHandler) RunAgent(ctx context.Context, req *connect.Request[agentcomposev2.RunAgentRequest]) (*connect.Response[agentcomposev2.RunAgentResponse], error) {
	if h.delegate == nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("run delegate is required"))
	}
	run, _, err := h.delegate.Run(ctx, runAgentRequestFromProto(req.Msg), nil)
	if err != nil {
		return nil, runConnectError(err)
	}
	return connect.NewResponse(&agentcomposev2.RunAgentResponse{
		Run:      ProjectRunDetailToProto(run),
		Warnings: append([]string(nil), run.Warnings...),
	}), nil
}

func (h *RunHandler) StartAgentRun(ctx context.Context, req *connect.Request[agentcomposev2.StartAgentRunRequest]) (*connect.Response[agentcomposev2.StartAgentRunResponse], error) {
	if h.delegate == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("start run is not configured"))
	}
	runRequest := runAgentRequestFromProto(req.Msg.GetRun())
	runRequest.Interactive = req.Msg.GetInteractive()
	run, err := h.delegate.StartRun(ctx, runRequest)
	if err != nil {
		return nil, runConnectError(err)
	}
	return connect.NewResponse(&agentcomposev2.StartAgentRunResponse{
		Run:      ProjectRunSummaryToProto(run),
		Warnings: append([]string(nil), run.Warnings...),
		Started:  !runs.StatusIsTerminal(run.Status),
	}), nil
}

func (h *RunHandler) StreamAgentRun(ctx context.Context, req *connect.Request[agentcomposev2.RunAgentRequest], stream *connect.ServerStream[agentcomposev2.StreamAgentRunResponse]) error {
	if h.delegate == nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("run delegate is required"))
	}
	PrepareStreamingHeaders(stream.ResponseHeader())
	sink := runs.StreamSink{
		SendStarted: func(run domain.ProjectRunRecord, createdAt time.Time) error {
			return sendRunAgentStreamStarted(stream, run, createdAt)
		},
		SendChunk: func(runID string, chunk domain.ExecChunk, createdAt time.Time) error {
			return sendRunAgentStreamChunk(stream, runID, chunk, createdAt)
		},
	}
	run, execErr, err := h.delegate.Run(ctx, runAgentRequestFromProto(req.Msg), &sink)
	if err != nil {
		return runConnectError(err)
	}
	if errors.Is(execErr, runs.ErrRunAgentStreamSend) {
		return connect.NewError(connect.CodeUnknown, execErr)
	}
	if sendErr := stream.Send(runAgentStreamCompletedProjection(run, time.Now().UTC())); sendErr != nil {
		return connect.NewError(connect.CodeUnknown, sendErr)
	}
	return nil
}

func (h *RunHandler) AttachAgentRun(ctx context.Context, stream *connect.BidiStream[agentcomposev2.AttachAgentRunRequest, agentcomposev2.AttachAgentRunResponse]) error {
	if h.delegate == nil {
		return connect.NewError(connect.CodeUnimplemented, fmt.Errorf("run attach is not configured"))
	}
	if err := h.delegate.Attach(ctx, receiveRunAttachInput(stream.Receive), func(output runs.RunAttachOutput) error {
		return stream.Send(RunAttachOutputToProto(output))
	}); err != nil {
		return runConnectError(err)
	}
	return nil
}

func (h *RunHandler) ListRunEvents(ctx context.Context, req *connect.Request[agentcomposev2.ListRunEventsRequest]) (*connect.Response[agentcomposev2.ListRunEventsResponse], error) {
	runID := strings.TrimSpace(req.Msg.GetRunId())
	if runID == "" {
		return nil, ErrorForCode(connect.CodeInvalidArgument, ResourceRun, fmt.Errorf("run id is required"))
	}
	_, err := h.store.GetProjectRun(ctx, runID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, domain.ErrNotFound) {
			return nil, ErrorForCode(connect.CodeNotFound, ResourceRun, err)
		}
		return nil, ConnectErrorForDomainKind(err, ResourceRun)
	}
	offset, limit, err := listPagination(req.Msg.GetOffset(), req.Msg.GetLimit())
	if err != nil {
		return nil, err
	}
	store, ok := h.store.(RunEventStore)
	if !ok {
		return nil, ErrorForCode(connect.CodeInternal, ResourceRun, fmt.Errorf("run event store is required"))
	}
	events, err := store.ListProjectRunEventsPage(ctx, runID, offset, limit)
	if err != nil {
		return nil, ConnectErrorForDomainKind(err, ResourceRun)
	}
	historyAvailable, err := store.HasProjectRunEvents(ctx, runID)
	if err != nil {
		return nil, ConnectErrorForDomainKind(err, ResourceRun)
	}
	total, err := store.CountProjectRunEvents(ctx, runID)
	if err != nil {
		return nil, ConnectErrorForDomainKind(err, ResourceRun)
	}
	response := &agentcomposev2.ListRunEventsResponse{HistoryAvailable: historyAvailable, Total: uint32(total)}
	for _, event := range events {
		response.Events = append(response.Events, runEventToProto(event))
	}
	return connect.NewResponse(response), nil
}

func (h *RunHandler) ListSandboxRunEvents(ctx context.Context, req *connect.Request[agentcomposev2.ListSandboxRunEventsRequest]) (*connect.Response[agentcomposev2.ListSandboxRunEventsResponse], error) {
	sandboxID := strings.TrimSpace(req.Msg.GetSandboxId())
	if err := validateSandboxID(sandboxID); err != nil {
		return nil, err
	}
	offset, limit, err := listPagination(req.Msg.GetOffset(), req.Msg.GetLimit())
	if err != nil {
		return nil, err
	}
	store, ok := h.store.(RunEventStore)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("run event store is required"))
	}
	events, err := store.ListProjectRunEventsForSandboxPage(ctx, sandboxID, offset, limit)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	historyAvailableRunIDs, err := store.ListProjectRunEventRunIDsForSandbox(ctx, sandboxID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	total, err := store.CountProjectRunEventsForSandbox(ctx, sandboxID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	response := &agentcomposev2.ListSandboxRunEventsResponse{HistoryAvailableRunIds: historyAvailableRunIDs, Total: uint32(total)}
	for _, event := range events {
		response.Events = append(response.Events, runEventToProto(event))
	}
	return connect.NewResponse(response), nil
}

func runEventToProto(event domain.ProjectRunEventRecord) *agentcomposev2.RunEvent {
	kind := agentcomposev2.RunEventKind_RUN_EVENT_KIND_UNSPECIFIED
	switch event.Kind {
	case domain.ProjectRunEventKindUserMessage:
		kind = agentcomposev2.RunEventKind_RUN_EVENT_KIND_USER_MESSAGE
	case domain.ProjectRunEventKindAgentMessage:
		kind = agentcomposev2.RunEventKind_RUN_EVENT_KIND_AGENT_MESSAGE
	case domain.ProjectRunEventKindAgentActivity:
		kind = agentcomposev2.RunEventKind_RUN_EVENT_KIND_AGENT_ACTIVITY
	case domain.ProjectRunEventKindStatus:
		kind = agentcomposev2.RunEventKind_RUN_EVENT_KIND_STATUS
	}
	return &agentcomposev2.RunEvent{Id: event.ID, RunId: event.RunID, Seq: event.Sequence, Kind: kind, Text: event.Text, Agent: event.Agent, Name: event.Name, PayloadJson: event.PayloadJSON, Success: event.Success, ExitCode: int32(event.ExitCode), StopReason: event.StopReason, CreatedAt: timestamppb.New(event.CreatedAt)}
}

func (h *RunHandler) GetRun(ctx context.Context, req *connect.Request[agentcomposev2.GetRunRequest]) (*connect.Response[agentcomposev2.GetRunResponse], error) {
	if h.store == nil {
		return nil, ErrorForCode(connect.CodeInternal, ResourceRun, fmt.Errorf("config store is required"))
	}
	runID := strings.TrimSpace(req.Msg.GetRunId())
	if runID == "" {
		return nil, ErrorForCode(connect.CodeInvalidArgument, ResourceRun, fmt.Errorf("run id is required"))
	}
	run, err := h.store.GetProjectRun(ctx, runID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrorForCode(connect.CodeNotFound, ResourceRun, err)
		}
		return nil, ConnectErrorForDomainKind(err, ResourceRun)
	}
	if projectID := strings.TrimSpace(req.Msg.GetProjectId()); projectID != "" && run.ProjectID != projectID {
		return nil, ErrorForCode(connect.CodeNotFound, ResourceRun, fmt.Errorf("project run %s not found in project %s", runID, projectID))
	}
	return connect.NewResponse(&agentcomposev2.GetRunResponse{Run: ProjectRunDetailToProto(run)}), nil
}

func (h *RunHandler) ListRuns(ctx context.Context, req *connect.Request[agentcomposev2.ListRunsRequest]) (*connect.Response[agentcomposev2.ListRunsResponse], error) {
	if h.store == nil {
		return nil, ErrorForCode(connect.CodeInternal, ResourceRun, fmt.Errorf("config store is required"))
	}
	offset, limit, err := listPagination(req.Msg.GetOffset(), req.Msg.GetLimit())
	if err != nil {
		return nil, err
	}
	startedFrom, startedTo, err := listRunsStartedRange(req.Msg.GetStartedFrom(), req.Msg.GetStartedTo())
	if err != nil {
		return nil, err
	}
	// Normalize with the same rules the write path applies, so a filter key
	// matches the stored form and an oversized label set is refused as a client
	// error instead of reaching SQLite and failing its expression-depth limit
	// as an internal error.
	labels, err := domain.NormalizeProjectRunLabels(req.Msg.GetLabels())
	if err != nil {
		return nil, ErrorForCode(connect.CodeInvalidArgument, ResourceRun, err)
	}
	options := domain.ProjectRunListOptions{
		ProjectID:      req.Msg.GetProjectId(),
		AgentName:      req.Msg.GetAgentName(),
		SandboxID:      req.Msg.GetSandboxId(),
		SchedulerID:    req.Msg.GetSchedulerId(),
		SchedulerRunID: req.Msg.GetSchedulerRunId(),
		Status:         ProjectRunStatusFromProto(req.Msg.GetStatus()),
		Source:         ProjectRunSourceFilterFromProto(req.Msg.GetSource()),
		StartedFrom:    startedFrom,
		StartedTo:      startedTo,
		Offset:         offset,
		Limit:          limit,
		Labels:         labels,
		EventID:        strings.TrimSpace(req.Msg.GetEventId()),
	}
	result, err := h.store.ListProjectRunsByOptions(ctx, options)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, ErrorForCode(connect.CodeNotFound, ResourceRun, err)
		}
		return nil, ConnectErrorForDomainKind(err, ResourceRun)
	}
	items := make([]*agentcomposev2.RunSummary, 0, len(result.Runs))
	for _, run := range result.Runs {
		items = append(items, ProjectRunSummaryToProto(run))
	}
	total, eventScopeTruncated, err := h.store.CountProjectRuns(ctx, options)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, ErrorForCode(connect.CodeNotFound, ResourceRun, err)
		}
		return nil, ConnectErrorForDomainKind(err, ResourceRun)
	}
	return connect.NewResponse(&agentcomposev2.ListRunsResponse{Runs: items, Total: uint32(total), EventScopeTruncated: eventScopeTruncated}), nil
}

func (h *RunHandler) FollowRunLogs(ctx context.Context, req *connect.Request[agentcomposev2.FollowRunLogsRequest], stream *connect.ServerStream[agentcomposev2.RunLogChunk]) error {
	if h.store == nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("config store is required"))
	}
	runID := strings.TrimSpace(req.Msg.GetRunId())
	if req.Msg.GetSchedulerRunId() != "" || req.Msg.GetCellId() != "" {
		if runID != "" {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("run id and scheduler cell are mutually exclusive"))
		}
		PrepareStreamingHeaders(stream.ResponseHeader())
		return h.followSchedulerCellLog(ctx, req, stream)
	}
	if runID == "" {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("run id is required"))
	}
	PrepareStreamingHeaders(stream.ResponseHeader())
	run, err := h.projectRunForLogRequest(ctx, req.Msg.GetProjectId(), runID)
	if err != nil {
		return err
	}
	if req.Msg.GetStructured() {
		return h.followRunLogEntries(ctx, req, run, stream)
	}
	offset, err := initialRunLogOffset(run.LogsPath, int(req.Msg.GetTailLines()), req.Msg.GetStartOffset(), req.Msg.GetTailSet() || req.Msg.GetTailLines() > 0)
	if err != nil {
		return runLogReadError(err)
	}
	if req.Msg.GetIncludeMetadata() {
		if err := stream.Send(&agentcomposev2.RunLogChunk{
			Offset: offset, RunStatus: ProjectRunStatusToProto(run.Status), CreatedAt: FormatProjectTime(time.Now().UTC()),
			Run: ProjectRunSummaryToProto(run), Prompt: run.Prompt,
		}); err != nil {
			return err
		}
	}
	target := runLogFollowTarget{Run: run, Offset: offset, Stream: stream}
	if req.Msg.GetFollow() && h.runLogs != nil {
		return h.followRunLogsWithHub(ctx, req.Msg.GetProjectId(), target)
	}
	return h.followRunLogsByPolling(ctx, req, target)
}

// runLogFollowTarget bundles the run, log offset, and output stream shared by
// followRunLogsByPolling and followRunLogsWithHub.
type runLogFollowTarget struct {
	Run    domain.ProjectRunRecord
	Offset uint64
	Stream *connect.ServerStream[agentcomposev2.RunLogChunk]
}

func (h *RunHandler) followRunLogsByPolling(ctx context.Context, req *connect.Request[agentcomposev2.FollowRunLogsRequest], target runLogFollowTarget) error {
	run, offset, stream := target.Run, target.Offset, target.Stream
	runID := run.RunID
	var text *runLogText
	defer func() {
		if text != nil {
			_ = text.close()
		}
	}()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		var err error
		run, err = h.projectRunForLogRequest(ctx, req.Msg.GetProjectId(), runID)
		if err != nil {
			return err
		}
		text, err = sendRunLogFileChunks(stream, run, text, &offset, time.Now().UTC())
		if err != nil {
			return err
		}
		if !req.Msg.GetFollow() || runs.StatusIsTerminal(run.Status) {
			return sendRunLogFinal(stream, run, offset)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (h *RunHandler) followRunLogsWithHub(ctx context.Context, projectID string, target runLogFollowTarget) error {
	run, offset, stream := target.Run, target.Offset, target.Stream
	sub := h.runLogs.Subscribe(run.RunID)
	if sub == nil {
		return h.followRunLogsByPolling(ctx, connect.NewRequest(&agentcomposev2.FollowRunLogsRequest{ProjectId: projectID, RunId: run.RunID, Follow: true}), target)
	}
	defer sub.Close()
	var text *runLogText
	defer func() {
		if text != nil {
			_ = text.close()
		}
	}()
	var err error
	text, err = sendRunLogFileChunks(stream, run, text, &offset, time.Now().UTC())
	if err != nil {
		return err
	}
	if runs.StatusIsTerminal(run.Status) {
		return sendRunLogFinal(stream, run, offset)
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-sub.C():
			if !ok {
				return nil
			}
			if event.Offset <= offset {
				continue
			}
			current, err := h.projectRunForLogRequest(ctx, projectID, run.RunID)
			if err != nil {
				return err
			}
			text, err = sendRunLogFileChunks(stream, current, text, &offset, event.CreatedAt)
			if err != nil {
				return err
			}
		case <-ticker.C:
			current, err := h.projectRunForLogRequest(ctx, projectID, run.RunID)
			if err != nil {
				return err
			}
			text, err = sendRunLogFileChunks(stream, current, text, &offset, time.Now().UTC())
			if err != nil {
				return err
			}
			if runs.StatusIsTerminal(current.Status) {
				return sendRunLogFinal(stream, current, offset)
			}
		}
	}
}

func sendRunLogFileChunks(stream *connect.ServerStream[agentcomposev2.RunLogChunk], run domain.ProjectRunRecord, text *runLogText, offset *uint64, createdAt time.Time) (*runLogText, error) {
	if text == nil {
		var err error
		text, err = openRunLogText(run.LogsPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, runLogReadError(err)
		}
	}
	if err := text.refresh(); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return text, nil
		}
		return text, connect.NewError(connect.CodeInternal, err)
	}
	for {
		data, nextOffset, atEnd, err := readRunLogChunk(text, *offset)
		if err != nil {
			return text, connect.NewError(connect.CodeInternal, err)
		}
		*offset = nextOffset
		if data != "" {
			if createdAt.IsZero() {
				createdAt = time.Now().UTC()
			}
			if err := stream.Send(&agentcomposev2.RunLogChunk{
				Data:      data,
				Offset:    *offset,
				RunStatus: ProjectRunStatusToProto(run.Status),
				CreatedAt: FormatProjectTime(createdAt),
			}); err != nil {
				return text, connect.NewError(connect.CodeUnknown, err)
			}
		}
		if atEnd {
			return text, nil
		}
	}
}

func sendRunLogFinal(stream *connect.ServerStream[agentcomposev2.RunLogChunk], run domain.ProjectRunRecord, offset uint64) error {
	return stream.Send(&agentcomposev2.RunLogChunk{
		Offset:    offset,
		IsFinal:   true,
		RunStatus: ProjectRunStatusToProto(run.Status),
		CreatedAt: FormatProjectTime(time.Now().UTC()),
		Run:       ProjectRunSummaryToProto(run),
	})
}

func (h *RunHandler) projectRunForLogRequest(ctx context.Context, projectID, runID string) (domain.ProjectRunRecord, error) {
	run, err := h.store.GetProjectRun(ctx, runID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ProjectRunRecord{}, connect.NewError(connect.CodeNotFound, err)
		}
		return domain.ProjectRunRecord{}, connect.NewError(connect.CodeInternal, err)
	}
	if projectID := strings.TrimSpace(projectID); projectID != "" && run.ProjectID != projectID {
		return domain.ProjectRunRecord{}, connect.NewError(connect.CodeNotFound, fmt.Errorf("project run %s not found in project %s", runID, projectID))
	}
	return run, nil
}

func initialRunLogOffset(path string, tailLines int, startOffset uint64, tailSet bool) (uint64, error) {
	if tailSet {
		return tailRunLogOffset(path, tailLines)
	}
	if startOffset > 0 {
		return startOffset, nil
	}
	return 0, nil
}

const runLogFileChunkBytes = 64 * 1024

// runLogText is the text view of a run's log: a legacy transcript file read
// as-is, or a run log rendered to text. Offsets into either are byte offsets
// into that text, which is what FollowRunLogs promises its clients.
//
// A run log is read through runlog.TextView, which locates offsets in the
// file itself, so neither form holds the log in memory.
type runLogText struct {
	legacy *os.File
	view   *runlog.TextView
}

func openRunLogText(path string) (*runLogText, error) {
	if !runlog.IsLogPath(path) {
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		return &runLogText{legacy: file}, nil
	}
	view, err := runlog.OpenTextView(path)
	if err != nil {
		return nil, err
	}
	return &runLogText{view: view}, nil
}

// refresh takes in what a run log gained since it was opened or last
// refreshed. A legacy transcript is read live and needs no refresh.
func (t *runLogText) refresh() error {
	if t.view == nil {
		return nil
	}
	return t.view.Refresh()
}

func (t *runLogText) ReadAt(p []byte, off int64) (int, error) {
	if t.view != nil {
		return t.view.ReadAt(p, off)
	}
	return t.legacy.ReadAt(p, off)
}

func (t *runLogText) size() int64 {
	if t.view != nil {
		return int64(t.view.Size())
	}
	info, err := t.legacy.Stat()
	if err != nil {
		return 0
	}
	return info.Size()
}

func (t *runLogText) close() error {
	if t.view != nil {
		return t.view.Close()
	}
	return t.legacy.Close()
}

func readRunLogChunkFromOffset(path string, offset uint64) (string, uint64, bool, error) {
	text, err := openRunLogText(path)
	if err != nil {
		return "", offset, false, err
	}
	defer func() { _ = text.close() }()
	return readRunLogChunk(text, offset)
}

func readRunLogChunk(text *runLogText, offset uint64) (string, uint64, bool, error) {
	size := uint64(text.size())
	if offset > size {
		offset = 0
	}
	data := make([]byte, runLogFileChunkBytes)
	n, err := text.ReadAt(data, int64(offset))
	if err != nil && !errors.Is(err, io.EOF) {
		return "", offset, false, err
	}
	nextOffset := offset + uint64(n)
	atSnapshotEnd := nextOffset >= size
	if !utf8.Valid(data[:n]) {
		prefixLength, incomplete := incompleteUTF8SuffixStart(data[:n])
		if !incomplete {
			return "", offset, false, fmt.Errorf("run log contains invalid UTF-8 at or after byte offset %d", offset)
		}
		n = prefixLength
		nextOffset = offset + uint64(n)
		if atSnapshotEnd {
			return string(data[:n]), nextOffset, true, nil
		}
	}
	return string(data[:n]), nextOffset, nextOffset >= size, nil
}

func incompleteUTF8SuffixStart(data []byte) (int, bool) {
	if len(data) == 0 || utf8.Valid(data) {
		return len(data), false
	}
	start := len(data) - 1
	for start > 0 && !utf8.RuneStart(data[start]) {
		start--
	}
	if !utf8.RuneStart(data[start]) || utf8.FullRune(data[start:]) || !utf8.Valid(data[:start]) {
		return 0, false
	}
	return start, true
}

func tailRunLogOffset(path string, lines int) (uint64, error) {
	file, err := openRunLogText(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	defer func() { _ = file.close() }()
	if file.view != nil {
		return file.view.TailOffset(lines)
	}
	size := file.size()
	if lines <= 0 || size == 0 {
		return uint64(size), nil
	}
	seen := 0
	buffer := make([]byte, runLogFileChunkBytes)
	for end := size; end > 0; {
		start := max(int64(0), end-int64(len(buffer)))
		chunk := buffer[:end-start]
		if _, err := file.ReadAt(chunk, start); err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		for index := len(chunk) - 1; index >= 0; index-- {
			position := start + int64(index)
			if chunk[index] != '\n' || position == size-1 {
				continue
			}
			seen++
			if seen == lines {
				return uint64(position + 1), nil
			}
		}
		end = start
	}
	return 0, nil
}

func (h *RunHandler) StopRun(ctx context.Context, req *connect.Request[agentcomposev2.StopRunRequest]) (*connect.Response[agentcomposev2.StopRunResponse], error) {
	if h.store == nil {
		return nil, WriteErrorForCode(connect.CodeInternal, ResourceRun, fmt.Errorf("config store is required"))
	}
	runID := strings.TrimSpace(req.Msg.GetRunId())
	if runID == "" {
		return nil, WriteErrorForCode(connect.CodeInvalidArgument, ResourceRun, fmt.Errorf("run id is required"))
	}
	if h.stopper != nil {
		// The reason is audit data. Prompt sessions derive succeeded/canceled
		// from their own turn state; command sessions retain cancellation.
		stopped, err := h.stopper.StopActiveRun(ctx, runID, req.Msg.GetReason())
		if err != nil {
			return nil, ConnectErrorForDomainWrite(err, ResourceRun)
		}
		if stopped {
			run, err := h.store.GetProjectRun(ctx, runID)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					// The stop already happened; this read-back failing says
					// nothing about whether it did.
					return nil, WriteErrorForCode(connect.CodeNotFound, ResourceRun, err)
				}
				return nil, ConnectErrorForDomainWrite(err, ResourceRun)
			}
			return connect.NewResponse(&agentcomposev2.StopRunResponse{
				Run:           ProjectRunDetailToProto(run),
				StopRequested: true,
			}), nil
		}
	}
	current, err := h.store.GetProjectRun(ctx, runID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ConnectErrorForDomainWrite(apierror.NotApplied(connect.NewError(connect.CodeNotFound, err)), ResourceRun)
		}
		return nil, ConnectErrorForDomainWrite(err, ResourceRun)
	}
	if runs.StatusIsTerminal(current.Status) {
		return connect.NewResponse(&agentcomposev2.StopRunResponse{
			Run:           ProjectRunDetailToProto(current),
			StopRequested: false,
		}), nil
	}
	return connect.NewResponse(&agentcomposev2.StopRunResponse{
		Run:           ProjectRunDetailToProto(current),
		StopRequested: false,
	}), nil
}
