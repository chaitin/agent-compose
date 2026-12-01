package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"connectrpc.com/connect"
	domain "github.com/chaitin/agent-compose/pkg/model"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

// RunMessageStore pages conversation messages from persisted run sequences.
type RunMessageStore interface {
	ListProjectRunMessagesPage(context.Context, string, string, domain.RunMessagePosition, int) ([]domain.RunMessageRecord, error)
}

type runMessagePageToken struct {
	Version   int                       `json:"version"`
	RunID     string                    `json:"run_id,omitempty"`
	SandboxID string                    `json:"sandbox_id,omitempty"`
	After     domain.RunMessagePosition `json:"after"`
}

func (h *RunHandler) ListRunMessages(ctx context.Context, req *connect.Request[agentcomposev2.ListRunMessagesRequest]) (*connect.Response[agentcomposev2.ListRunMessagesResponse], error) {
	runID, sandboxID := strings.TrimSpace(req.Msg.GetRunId()), strings.TrimSpace(req.Msg.GetSandboxId())
	if (runID == "") == (sandboxID == "") {
		return nil, ErrorForCode(connect.CodeInvalidArgument, ResourceRun, fmt.Errorf("exactly one of run_id and sandbox_id is required"))
	}
	if runID != "" {
		if _, err := h.store.GetProjectRun(ctx, runID); err != nil {
			if errors.Is(err, sql.ErrNoRows) || errors.Is(err, domain.ErrNotFound) {
				return nil, ErrorForCode(connect.CodeNotFound, ResourceRun, err)
			}
			return nil, ConnectErrorForDomainKind(err, ResourceRun)
		}
	} else if err := validateSandboxID(sandboxID); err != nil {
		return nil, err
	}
	_, limit, err := listPagination(0, req.Msg.GetLimit())
	if err != nil {
		return nil, err
	}
	after, err := decodeRunMessagePageToken(req.Msg.GetPageToken(), runID, sandboxID)
	if err != nil {
		return nil, ErrorForCode(connect.CodeInvalidArgument, ResourceRun, err)
	}
	store, ok := h.store.(RunMessageStore)
	if !ok {
		return nil, ErrorForCode(connect.CodeInternal, ResourceRun, fmt.Errorf("run message store is required"))
	}
	messages, err := store.ListProjectRunMessagesPage(ctx, runID, sandboxID, after, limit+1)
	if err != nil {
		return nil, ConnectErrorForDomainKind(err, ResourceRun)
	}
	response := &agentcomposev2.ListRunMessagesResponse{}
	if len(messages) > limit {
		messages = messages[:limit]
		last := messages[len(messages)-1]
		payload, err := json.Marshal(runMessagePageToken{Version: 1, RunID: runID, SandboxID: sandboxID,
			After: domain.RunMessagePosition{RunCreatedAt: last.RunCreatedAt, RunID: last.RunID, Sequence: last.Sequence}})
		if err != nil {
			return nil, ConnectErrorForDomainKind(err, ResourceRun)
		}
		response.NextPageToken = base64.RawURLEncoding.EncodeToString(payload)
	}
	for _, message := range messages {
		response.Messages = append(response.Messages, runMessageToProto(message.ProjectRunEventRecord))
	}
	return connect.NewResponse(response), nil
}

func decodeRunMessagePageToken(token, runID, sandboxID string) (domain.RunMessagePosition, error) {
	if token == "" {
		return domain.RunMessagePosition{}, nil
	}
	var page runMessagePageToken
	if len(token) > 4096 {
		return page.After, fmt.Errorf("invalid page_token")
	}
	data, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || json.Unmarshal(data, &page) != nil || page.Version != 1 ||
		page.RunID != runID || page.SandboxID != sandboxID || page.After.RunID == "" ||
		(runID != "" && page.After.RunID != runID) || page.After.RunCreatedAt.IsZero() ||
		page.After.Sequence == 0 || page.After.Sequence > math.MaxInt64 {
		return domain.RunMessagePosition{}, fmt.Errorf("invalid page_token for this selector")
	}
	return page.After, nil
}
