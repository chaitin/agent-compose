package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
	"github.com/spf13/cobra"
)

// Shell-only sandboxes have no Agent Runs. Their JSON output keeps the legacy
// envelope while reading each cell's log from its scheduler run owner.
func writeSandboxCellLogsJSON(cmd *cobra.Command, clients cliServiceClients, projectID string, cells []*agentcomposev2.SchedulerEvent, options composeLogsOptions) error {
	if options.Follow {
		return commandExitError{Code: exitCodeUnsupported, Err: fmt.Errorf("logs --follow is not yet supported for scheduler command cells")}
	}
	history, err := listSandboxLogHistory(cmd.Context(), clients.sandbox, projectID, options.SandboxID)
	if err != nil {
		return err
	}
	type cellOutput struct {
		text      string
		at        time.Time
		id        string
		ref       *agentcomposev2.SchedulerEvent
		available bool
	}
	contents := map[string]cellOutput{}
	for _, cell := range history.GetCells() {
		contents[cell.GetId()] = cellOutput{text: firstNonEmptyString(cell.GetOutput(), cell.GetStdout(), cell.GetStderr()), at: cell.GetCreatedAt().AsTime(), id: cell.GetId()}
	}
	for _, cell := range cells {
		stream, err := clients.run.FollowRunLogs(cmd.Context(), connect.NewRequest(&agentcomposev2.FollowRunLogsRequest{
			SchedulerRunId: cell.GetRunId(), CellId: cell.GetLinkedCellId(),
		}))
		if err != nil {
			return commandExitErrorForConnect(err)
		}
		var text strings.Builder
		for stream.Receive() {
			text.WriteString(stream.Msg().GetData())
		}
		readErr := stream.Err()
		_ = stream.Close() // The read error is authoritative after draining.
		if readErr != nil && !cellLogUnavailable(readErr) {
			return commandExitErrorForConnect(readErr)
		}
		if readErr == nil {
			contents[cell.GetLinkedCellId()] = cellOutput{text: text.String(), at: cell.GetCreatedAt().AsTime(), id: cell.GetLinkedCellId(), ref: cell, available: true}
		} else {
			item := contents[cell.GetLinkedCellId()]
			item.id, item.at, item.ref = cell.GetLinkedCellId(), cell.GetCreatedAt().AsTime(), cell
			contents[item.id] = item
		}
	}
	ordered := make([]cellOutput, 0, len(contents))
	for _, item := range contents {
		ordered = append(ordered, item)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if !ordered[i].at.Equal(ordered[j].at) {
			return ordered[i].at.Before(ordered[j].at)
		}
		return ordered[i].id < ordered[j].id
	})
	var output strings.Builder
	cellLogs := make([]composeLogCellOutput, 0, len(cells))
	for _, item := range ordered {
		if item.ref != nil {
			cellLog := logCellOutput(item.ref)
			cellLog.Content = tailLogOutput(item.text, options.TailLines)
			cellLog.LogAvailable = item.available
			cellLogs = append(cellLogs, cellLog)
		}
		if item.text == "" {
			continue
		}
		output.WriteString(item.text)
		if !strings.HasSuffix(item.text, "\n") {
			output.WriteByte('\n')
		}
	}
	data, err := json.MarshalIndent(composeSandboxLogsOutput{SandboxID: options.SandboxID, Output: tailLogOutput(output.String(), options.TailLines), Events: history.GetEvents(), Cells: cellLogs}, "", "  ")
	if err != nil {
		return err
	}
	return writeCommandOutput(cmd.OutOrStdout(), append(data, '\n'))
}
