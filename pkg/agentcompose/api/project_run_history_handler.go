package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/pkg/apierror"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runhistory"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

type ProjectRunHistoryRemover interface {
	RemoveRunHistory(context.Context, runhistory.Identity) error
}

func (h *ProjectHandler) RemoveRunHistory(ctx context.Context, req *connect.Request[agentcomposev2.RemoveRunHistoryRequest]) (*connect.Response[agentcomposev2.RemoveRunHistoryResponse], error) {
	id := runhistory.Identity{ProjectID: req.Msg.GetProjectId(), RunID: req.Msg.GetRunId(), SchedulerID: req.Msg.GetSchedulerId()}
	kind := ResourceRun
	switch req.Msg.GetKind() {
	case agentcomposev2.RunHistoryKind_RUN_HISTORY_KIND_RUN:
		id.Kind = runhistory.Run
	case agentcomposev2.RunHistoryKind_RUN_HISTORY_KIND_SCHEDULER_RUN:
		id.Kind, kind = runhistory.SchedulerRun, ResourceSchedulerRun
	}
	if err := id.Validate(); err != nil {
		return nil, apierror.NotApplied(connect.NewError(connect.CodeInvalidArgument, err))
	}
	if h.runHistory == nil {
		return nil, apierror.NotApplied(connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("run history remover is unavailable")))
	}
	if err := h.runHistory.RemoveRunHistory(ctx, id); err != nil {
		var failure *apierror.Failure
		if !errors.As(err, &failure) && (errors.Is(err, domain.ErrNotFound) || errors.Is(err, sql.ErrNoRows)) {
			return nil, apierror.NewFailure(notFoundReason(kind), err)
		}
		return nil, err
	}
	return connect.NewResponse(&agentcomposev2.RemoveRunHistoryResponse{}), nil
}
