package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"

	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
)

// cellLogRunIDPrefix marks the summary a scheduler cell is printed under, so
// its lines read <agent>-cell-<id> rather than as an Agent Run's.
const cellLogRunIDPrefix = "cell:"

// sandboxLogUnit is one execution whose log `logs --sandbox` prints: an Agent
// Run, or a shell/exec cell a scheduler run ran in the sandbox.
type sandboxLogUnit struct {
	run  *agentcomposev2.RunSummary
	cell *agentcomposev2.SchedulerEvent
	at   time.Time
}

// listSandboxCells returns the started (or, for a cell that predates started
// events naming their cell, the finishing) event of each scheduler cell in
// the sandbox, oldest first.
func listSandboxCells(ctx context.Context, client agentcomposev2connect.ProjectServiceClient, projectID, sandboxID string) ([]*agentcomposev2.SchedulerEvent, error) {
	first := map[string]*agentcomposev2.SchedulerEvent{}
	const page = 500
	for offset := uint32(0); ; offset += page {
		resp, err := client.ListProjectSchedulerEvents(ctx, connect.NewRequest(&agentcomposev2.ListProjectSchedulerEventsRequest{
			Project:   &agentcomposev2.ProjectRef{Selector: &agentcomposev2.ProjectRef_ProjectId{ProjectId: projectID}},
			SandboxId: sandboxID, Offset: offset, Limit: page,
		}))
		if err != nil {
			return nil, err
		}
		for _, event := range resp.Msg.GetEvents() {
			cellID := strings.TrimSpace(event.GetLinkedCellId())
			if cellID == "" || !strings.HasPrefix(event.GetType(), "scheduler.command.") {
				continue
			}
			// A daemon older than the sandbox_id filter ignores it and returns
			// the whole project's events, so check the sandbox here as well.
			if linked := event.GetLinkedSandboxId(); linked != "" && linked != sandboxID {
				continue
			}
			// Events page newest first: keep each cell's earliest, which says
			// when it started.
			if known, ok := first[cellID]; !ok || event.GetCreatedAt().AsTime().Before(known.GetCreatedAt().AsTime()) {
				first[cellID] = event
			}
		}
		if uint32(len(resp.Msg.GetEvents())) < page || offset+page >= resp.Msg.GetTotal() {
			break
		}
	}
	cells := make([]*agentcomposev2.SchedulerEvent, 0, len(first))
	for _, event := range first {
		cells = append(cells, event)
	}
	sort.SliceStable(cells, func(i, j int) bool { return cells[i].GetCreatedAt().AsTime().Before(cells[j].GetCreatedAt().AsTime()) })
	return cells, nil
}

// sandboxLogUnits orders a sandbox's Agent Runs and scheduler cells by when
// they started.
func sandboxLogUnits(runs []*agentcomposev2.RunSummary, cells []*agentcomposev2.SchedulerEvent) []sandboxLogUnit {
	units := make([]sandboxLogUnit, 0, len(runs)+len(cells))
	for _, run := range runs {
		at, _ := parseComposeLogSortTimestamp(runLogSortTimestamp(run))
		units = append(units, sandboxLogUnit{run: run, at: at})
	}
	for _, cell := range cells {
		units = append(units, sandboxLogUnit{cell: cell, at: cell.GetCreatedAt().AsTime()})
	}
	sort.SliceStable(units, func(i, j int) bool { return units[i].at.Before(units[j].at) })
	return units
}

// writeCellLog prints the log of one scheduler cell as it stands, under the
// same line prefix scheme as an Agent Run's. A cell from before cell logs has
// none and prints nothing.
func writeCellLog(ctx context.Context, out io.Writer, client agentcomposev2connect.RunServiceClient, cell *agentcomposev2.SchedulerEvent, options composeLogsOptions) error {
	req := &agentcomposev2.FollowRunLogsRequest{SchedulerRunId: cell.GetRunId(), CellId: cell.GetLinkedCellId()}
	if options.TailLines >= 0 {
		req.TailLines, req.TailSet = uint32(options.TailLines), true
	}
	stream, err := client.FollowRunLogs(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	summary := &agentcomposev2.RunSummary{RunId: cellLogRunIDPrefix + cell.GetLinkedCellId(), AgentName: cell.GetAgentName()}
	timestamp := formatProtoTimestamp(cell.GetCreatedAt())
	writer := newPrefixedRunOutputStreamWriter(out, options.Timestamp)
	for stream.Receive() {
		if err := writer.Write(summary, stream.Msg().GetData(), timestamp); err != nil {
			return err
		}
	}
	if err := stream.Err(); err != nil {
		if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			// Archived by RUN_LOG_RETENTION_TTL: say so instead of printing nothing.
			if err := writer.Write(summary, "[log archived]\n", timestamp); err != nil {
				return err
			}
			return writer.Finish()
		}
		if cellLogUnavailable(err) {
			return writer.Finish()
		}
		return fmt.Errorf("read scheduler cell %s log: %w", cell.GetLinkedCellId(), err)
	}
	return writer.Finish()
}

// cellLogUnavailable reports a cell log this daemon cannot serve: removed or
// never kept (NotFound), archived (FailedPrecondition), or cell logs not
// available at all (Unimplemented). The cell is shown without content rather
// than failing the command.
func cellLogUnavailable(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeNotFound, connect.CodeFailedPrecondition, connect.CodeUnimplemented:
		return true
	default:
		return false
	}
}

// writeSandboxLogUnits prints each unit's log in start order.
func writeSandboxLogUnits(ctx context.Context, out io.Writer, clients cliServiceClients, projectID string, units []sandboxLogUnit, options composeLogsOptions) error {
	for _, unit := range units {
		var err error
		if unit.run != nil {
			err = followRunLogStream(ctx, out, clients.run, projectID, unit.run, options)
		} else {
			err = writeCellLog(ctx, out, clients.run, unit.cell, options)
		}
		if err != nil {
			var exitErr commandExitError
			if errors.As(err, &exitErr) {
				return err
			}
			return commandExitErrorForConnect(err)
		}
	}
	return nil
}
