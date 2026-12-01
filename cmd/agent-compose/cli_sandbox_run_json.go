package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"

	"connectrpc.com/connect"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
	"github.com/spf13/cobra"
)

// composeLogCellOutput identifies a command log without pretending it is an
// Agent Run. The scheduler run and cell ID together select FollowRunLogs.
type composeLogCellRef struct {
	CellID         string `json:"cell_id"`
	SchedulerRunID string `json:"scheduler_run_id"`
	AgentName      string `json:"agent_name,omitempty"`
	SandboxID      string `json:"sandbox_id,omitempty"`
	Time           string `json:"time,omitempty"`
}

type composeLogCellOutput struct {
	composeLogCellRef
	Content      string `json:"content"`
	LogAvailable bool   `json:"log_available"`
}

func logCellOutput(cell *agentcomposev2.SchedulerEvent) composeLogCellOutput {
	return composeLogCellOutput{composeLogCellRef: composeLogCellRef{
		CellID: cell.GetLinkedCellId(), SchedulerRunID: cell.GetRunId(),
		AgentName: cell.GetAgentName(), SandboxID: cell.GetLinkedSandboxId(),
		Time: formatComposeLogTimestamp(formatProtoTimestamp(cell.GetCreatedAt())),
	}}
}

// Keep the existing runs document and add cells. Each cell's JSON string is
// escaped chunk by chunk, so adding cells does not buffer all their logs.
func writeSandboxRunLogsJSON(cmd *cobra.Command, clients cliServiceClients, projectID string, runs composeLogsOutput, options composeLogsOptions) error {
	prefix, err := json.MarshalIndent(runs, "", "  ")
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	cells, err := listSandboxCells(cmd.Context(), clients.project, projectID, options.SandboxID)
	if err != nil {
		// Nothing is written yet: keep the runs document a daemon without
		// scheduler cells (or with cells unavailable) has always produced.
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Warning: list scheduler cells of sandbox %s: %v\n", options.SandboxID, err); err != nil {
			return err
		}
		return writeCommandOutput(out, append(prefix, '\n'))
	}
	if _, err := out.Write(prefix[:len(prefix)-1]); err != nil {
		return err
	}
	if _, err := io.WriteString(out, ",\n\"cells\": ["); err != nil {
		return err
	}
	// A failed cell read still closes its object, so the document stays
	// valid JSON before the error is reported.
	var cellErr error
	for i, cell := range cells {
		if i > 0 {
			if _, err := io.WriteString(out, ","); err != nil {
				return err
			}
		}
		if cellErr = writeSandboxRunCellJSON(cmd, clients, cell, options); cellErr != nil {
			break
		}
	}
	if _, err := io.WriteString(out, "]}\n"); err != nil {
		return errors.Join(cellErr, err)
	}
	return cellErr
}

func writeSandboxRunCellJSON(cmd *cobra.Command, clients cliServiceClients, cell *agentcomposev2.SchedulerEvent, options composeLogsOptions) error {
	metadata := logCellOutput(cell)
	// content and log_available are streamed separately after the metadata.
	data, err := json.Marshal(metadata.composeLogCellRef)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if _, err := out.Write(append(data[:len(data)-1], []byte(",\"content\":\"")...)); err != nil {
		return err
	}
	req := &agentcomposev2.FollowRunLogsRequest{SchedulerRunId: metadata.SchedulerRunID, CellId: metadata.CellID}
	if options.TailLines >= 0 {
		req.TailSet, req.TailLines = true, uint32(options.TailLines)
	}
	writer := jsonLogTextWriter{out: out}
	readErr := func() error {
		stream, err := clients.run.FollowRunLogs(cmd.Context(), connect.NewRequest(req))
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		for stream.Receive() {
			if err := writer.Write(stream.Msg().GetData()); err != nil {
				return err
			}
		}
		return stream.Err()
	}()
	if writer.failed {
		// stdout itself is broken; nothing more can be written to it.
		return readErr
	}
	if err := writer.Finish(); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "\",\"log_available\":%t}", readErr == nil); err != nil {
		return err
	}
	if readErr != nil && !cellLogUnavailable(readErr) {
		return commandExitErrorForConnect(readErr)
	}
	return nil
}

// A daemon chunk can split a UTF-8 rune. Retain its incomplete suffix so JSON
// escaping does not replace a valid character at each chunk boundary.
type jsonLogTextWriter struct {
	out     io.Writer
	pending string
	// failed records that out rejected a write.
	failed bool
}

func (w *jsonLogTextWriter) Write(text string) error {
	text = w.pending + text
	end := len(text)
	for start := max(0, end-utf8.UTFMax+1); start < end; start++ {
		if utf8.RuneStart(text[start]) && !utf8.FullRuneInString(text[start:]) {
			end = start
			break
		}
	}
	w.pending = text[end:]
	return w.writeEscaped(text[:end])
}

func (w *jsonLogTextWriter) Finish() error {
	return w.writeEscaped(w.pending)
}

func (w *jsonLogTextWriter) writeEscaped(text string) error {
	data, err := json.Marshal(text)
	if err != nil {
		return err
	}
	if _, err = w.out.Write(data[1 : len(data)-1]); err != nil {
		w.failed = true
	}
	return err
}
