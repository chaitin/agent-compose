package api

import (
	"context"
	"fmt"

	"connectrpc.com/connect"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

// ProjectSchedulerRunChangeStore reads scheduler runs by change sequence for
// incremental StreamSchedulerRuns scans.
type ProjectSchedulerRunChangeStore interface {
	CurrentSchedulerRunChangeSeq(context.Context) (int64, error)
	ListSchedulerRunsChangedAfter(context.Context, schedulers.SchedulerRunChangeFilter) ([]domain.SchedulerRunSummary, error)
}

func (h *ProjectHandler) schedulerRunChangeStore() (ProjectSchedulerRunChangeStore, error) {
	store, ok := h.store.(ProjectSchedulerRunChangeStore)
	if !ok {
		return nil, fmt.Errorf("scheduler run change store is required")
	}
	return store, nil
}

// captureFullScanSchedulerRunChangeSeq marks the change history before a full
// scan resolves project schedulers or reads runs. Changes committed afterward
// (including from a concurrently added scheduler) are numbered above it and are
// therefore returned again by the next incremental read. A store without
// change tracking keeps the full scan working and simply returns no cursor.
func (h *ProjectHandler) captureFullScanSchedulerRunChangeSeq(ctx context.Context, status string) (int64, bool, error) {
	// A status-filtered scan has not covered the selection accepted by
	// changed_after, which requires status to be unset.
	if status != "" {
		return 0, false, nil
	}
	store, ok := h.store.(ProjectSchedulerRunChangeStore)
	if !ok {
		return 0, false, nil
	}
	changeSeq, err := store.CurrentSchedulerRunChangeSeq(ctx)
	if err != nil {
		return 0, false, err
	}
	return changeSeq, true, nil
}

func (s schedulerRunStreamSelection) changeCursor(changeSeq int64) schedulerRunChangeCursor {
	return schedulerRunChangeCursor{
		ProjectID: s.project.ID,
		AgentName: s.agentName,
		TriggerID: s.triggerID,
		ScopeHash: s.scopeHash,
		ChangeSeq: changeSeq,
	}
}

type changedSchedulerRunStreamRequest struct {
	agentName    string
	triggerID    string
	status       string
	limit        uint32
	batchSize    int
	changedAfter string
}

// streamChangedSchedulerRuns validates the incremental request, captures the
// starting change-sequence bound before resolving project schedulers, and
// streams matching runs oldest change first.
func (h *ProjectHandler) streamChangedSchedulerRuns(
	ctx context.Context,
	projectRef *agentcomposev2.ProjectRef,
	stream *connect.ServerStream[agentcomposev2.StreamSchedulerRunsResponse],
	req changedSchedulerRunStreamRequest,
) error {
	if req.status != "" {
		return ConnectErrorForDomain(domain.ClassifyError(domain.ErrInvalidArgument, "status cannot be combined with changed_after", nil))
	}
	changeStore, err := h.schedulerRunChangeStore()
	if err != nil {
		return ConnectErrorForDomain(err)
	}
	cursor, err := decodeSchedulerRunChangeCursor(req.changedAfter)
	if err != nil {
		return ConnectErrorForDomain(err)
	}
	if err := validateSchedulerRunChangeCursorSelection(cursor, req.agentName, req.triggerID); err != nil {
		return ConnectErrorForDomain(err)
	}
	// Capture the upper bound before resolving current project schedulers so a
	// concurrently added scheduler cannot commit a run at or below `current`
	// while absent from `selection.schedulerIDs`.
	current, err := changeStore.CurrentSchedulerRunChangeSeq(ctx)
	if err != nil {
		return ConnectErrorForDomain(err)
	}
	project, schedulerRecords, err := h.resolveProjectSchedulerRunTargets(ctx, projectRef, req.agentName)
	if err != nil {
		return ConnectErrorForDomain(err)
	}
	schedulerIDs, bySchedulerID := schedulerRecordIndex(schedulerRecords)
	selection := schedulerRunStreamSelection{
		project: project, schedulers: bySchedulerID, schedulerIDs: schedulerIDs,
		scopeHash: schedulerRunChangeScopeHash(schedulerRecords),
		agentName: req.agentName, triggerID: req.triggerID, status: req.status, limit: req.limit, batchSize: req.batchSize,
	}
	if err := validateSchedulerRunChangeCursorState(cursor, selection.changeCursor(cursor.ChangeSeq), current); err != nil {
		return ConnectErrorForDomain(err)
	}
	PrepareStreamingHeaders(stream.ResponseHeader())
	return h.sendChangedSchedulerRunPages(ctx, stream, changedSchedulerRunPageStream{
		store:     changeStore,
		selection: selection,
		after:     cursor.ChangeSeq,
		current:   current,
	})
}

type changedSchedulerRunPageStream struct {
	store     ProjectSchedulerRunChangeStore
	selection schedulerRunStreamSelection
	after     int64
	current   int64
}

// sendChangedSchedulerRunPages streams the runs changed in (after, current],
// oldest change first, carrying a resumable change_cursor on every message.
func (h *ProjectHandler) sendChangedSchedulerRunPages(
	ctx context.Context,
	stream *connect.ServerStream[agentcomposev2.StreamSchedulerRunsResponse],
	pageStream changedSchedulerRunPageStream,
) error {
	store, selection, after, current := pageStream.store, pageStream.selection, pageStream.after, pageStream.current
	var emitted uint64
	for {
		pageSize := selection.batchSize
		if selection.limit > 0 && uint64(pageSize) > uint64(selection.limit)-emitted {
			pageSize = int(uint64(selection.limit) - emitted)
		}
		if pageSize == 0 {
			return stream.Send(changedSchedulerRunResponse(selection, after, emitted, nil, true))
		}
		runs, err := store.ListSchedulerRunsChangedAfter(ctx, schedulers.SchedulerRunChangeFilter{
			SchedulerIDs: selection.schedulerIDs, RequireTrigger: true, TriggerID: selection.triggerID,
			AfterChangeSeq: after, ThroughChangeSeq: current, Limit: pageSize + 1,
		})
		if err != nil {
			return ConnectErrorForDomain(err)
		}
		if len(runs) == 0 {
			break
		}
		page := runs[:min(pageSize, len(runs))]
		items, err := h.schedulerRunStreamItems(ctx, selection.schedulers, page)
		if err != nil {
			return err
		}
		after = page[len(page)-1].ChangeSeq
		emitted += uint64(len(items))
		if err := stream.Send(changedSchedulerRunResponse(selection, after, emitted, items, false)); err != nil {
			return err
		}
		if len(runs) <= len(page) {
			break
		}
		if selection.limit > 0 && emitted >= uint64(selection.limit) {
			return stream.Send(changedSchedulerRunResponse(selection, after, emitted, nil, true))
		}
	}
	// All remaining rows at or below the starting bound were covered. Rows
	// moved beyond it by concurrent updates remain eligible for the next scan.
	return stream.Send(changedSchedulerRunResponse(selection, current, emitted, nil, false))
}

// changedSchedulerRunResponse builds one incremental message. A nil items
// slice marks the final complete message; truncated reports that the result
// limit stopped the scan before every change was returned.
func changedSchedulerRunResponse(selection schedulerRunStreamSelection, after int64, emitted uint64, items []*agentcomposev2.SchedulerRun, truncated bool) *agentcomposev2.StreamSchedulerRunsResponse {
	response := &agentcomposev2.StreamSchedulerRunsResponse{
		Runs:         items,
		EmittedCount: emitted,
		ChangeCursor: encodeSchedulerRunChangeCursor(selection.changeCursor(after)),
	}
	if items == nil {
		response.Complete = true
		response.Truncated = truncated
	}
	return response
}
