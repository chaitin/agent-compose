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

// fullScanSchedulerRunChangeCursor marks the change history before a full scan
// starts. Changes committed during the scan are numbered above it and are
// therefore returned again by the next incremental read. A store without
// change tracking keeps the full scan working and simply returns no cursor.
func (h *ProjectHandler) fullScanSchedulerRunChangeCursor(ctx context.Context, selection schedulerRunStreamSelection) (string, error) {
	// A status-filtered scan has not covered the selection accepted by
	// changed_after, which requires status to be unset.
	if selection.status != "" {
		return "", nil
	}
	store, ok := h.store.(ProjectSchedulerRunChangeStore)
	if !ok {
		return "", nil
	}
	changeSeq, err := store.CurrentSchedulerRunChangeSeq(ctx)
	if err != nil {
		return "", err
	}
	return encodeSchedulerRunChangeCursor(selection.changeCursor(changeSeq)), nil
}

func (s schedulerRunStreamSelection) changeCursor(changeSeq int64) schedulerRunChangeCursor {
	return schedulerRunChangeCursor{ProjectID: s.project.ID, AgentName: s.agentName, TriggerID: s.triggerID, ChangeSeq: changeSeq}
}

// sendChangedSchedulerRunPages streams the runs changed after changedAfter,
// oldest change first, carrying a resumable change_cursor on every message.
func (h *ProjectHandler) sendChangedSchedulerRunPages(ctx context.Context, stream *connect.ServerStream[agentcomposev2.StreamSchedulerRunsResponse], selection schedulerRunStreamSelection, changedAfter string) error {
	if selection.status != "" {
		return ConnectErrorForDomain(domain.ClassifyError(domain.ErrInvalidArgument, "status cannot be combined with changed_after", nil))
	}
	store, err := h.schedulerRunChangeStore()
	if err != nil {
		return ConnectErrorForDomain(err)
	}
	cursor, err := decodeSchedulerRunChangeCursor(changedAfter)
	if err != nil {
		return ConnectErrorForDomain(err)
	}
	current, err := store.CurrentSchedulerRunChangeSeq(ctx)
	if err != nil {
		return ConnectErrorForDomain(err)
	}
	if err := validateSchedulerRunChangeCursor(cursor, selection.changeCursor(cursor.ChangeSeq), current); err != nil {
		return ConnectErrorForDomain(err)
	}
	after := cursor.ChangeSeq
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
