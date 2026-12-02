package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
	"github.com/chaitin/agent-compose/proto/agentcompose/v2/agentcomposev2connect"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestIntegrationSandboxLogsJSONIncludesRunsAndCells(t *testing.T) {
	for _, tail := range []int{-1, 1, 0} {
		t.Run(map[int]string{-1: "all", 1: "tail", 0: "empty content"}[tail], func(t *testing.T) {
			reads := map[string]int{}
			at := timestamppb.New(time.Unix(100, 0))
			server := newComposeServiceStubServer(t, composeServiceStubs{
				project: projectServiceStub{listProjectSchedulerEvents: func(_ context.Context, req *connect.Request[agentcomposev2.ListProjectSchedulerEventsRequest]) (*connect.Response[agentcomposev2.ListProjectSchedulerEventsResponse], error) {
					if req.Msg.GetSandboxId() != "sandbox" || req.Msg.GetProject().GetProjectId() != "project" {
						t.Fatalf("event selector = %#v", req.Msg)
					}
					started := &agentcomposev2.SchedulerEvent{Type: "scheduler.command.started", RunId: "parent", LinkedCellId: "cell", LinkedSandboxId: "sandbox", AgentName: "worker", CreatedAt: at}
					if req.Msg.GetOffset() == 0 {
						items := make([]*agentcomposev2.SchedulerEvent, 500)
						for i := range items {
							items[i] = started
						}
						return connect.NewResponse(&agentcomposev2.ListProjectSchedulerEventsResponse{Events: items, Total: 502}), nil
					}
					if req.Msg.GetOffset() != 500 {
						t.Fatalf("offset = %d", req.Msg.GetOffset())
					}
					return connect.NewResponse(&agentcomposev2.ListProjectSchedulerEventsResponse{Total: 502, Events: []*agentcomposev2.SchedulerEvent{
						{Type: "scheduler.command.completed", RunId: "parent", LinkedCellId: "cell", CreatedAt: at},
						{Type: "scheduler.command.started", RunId: "parent", LinkedCellId: "missing", CreatedAt: timestamppb.New(time.Unix(200, 0))},
					}}), nil
				}},
				run: runServiceStub{
					listRuns: func(context.Context, *connect.Request[agentcomposev2.ListRunsRequest]) (*connect.Response[agentcomposev2.ListRunsResponse], error) {
						return connect.NewResponse(&agentcomposev2.ListRunsResponse{Runs: []*agentcomposev2.RunSummary{{RunId: "agent", AgentName: "worker"}}}), nil
					},
					getRun: func(context.Context, *connect.Request[agentcomposev2.GetRunRequest]) (*connect.Response[agentcomposev2.GetRunResponse], error) {
						return connect.NewResponse(&agentcomposev2.GetRunResponse{Run: testRunDetail("project", "agent", "worker", "sandbox", agentcomposev2.RunStatus_RUN_STATUS_SUCCEEDED, 0, "agent reply\n")}), nil
					},
					followRunLogs: func(_ context.Context, req *connect.Request[agentcomposev2.FollowRunLogsRequest], stream *connect.ServerStream[agentcomposev2.RunLogChunk]) error {
						reads[req.Msg.GetCellId()]++
						if req.Msg.GetRunId() != "" || req.Msg.GetSchedulerRunId() != "parent" || req.Msg.GetFollow() {
							t.Fatalf("log selector = %#v", req.Msg)
						}
						if req.Msg.GetTailSet() != (tail >= 0) || (tail >= 0 && req.Msg.GetTailLines() != uint32(tail)) {
							t.Fatalf("tail selector = %#v", req.Msg)
						}
						if req.Msg.GetCellId() == "missing" {
							return connect.NewError(connect.CodeNotFound, errors.New("log removed"))
						}
						text := "first line\n中文\"\\\n"
						if tail == 1 {
							text = "中文\"\\\n"
						}
						if tail == 0 {
							text = ""
						}
						// Protobuf string chunks must each contain valid UTF-8.
						for _, char := range text {
							if err := stream.Send(&agentcomposev2.RunLogChunk{Data: string(char)}); err != nil {
								return err
							}
						}
						return stream.Send(&agentcomposev2.RunLogChunk{IsFinal: true})
					},
				},
			})
			defer server.Close()
			clients := cliServiceClients{project: agentcomposev2connect.NewProjectServiceClient(server.Client(), server.URL), run: agentcomposev2connect.NewRunServiceClient(server.Client(), server.URL)}
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			cmd.SetOut(&out)
			if err := followOrPrintProjectLogs(cmd, cliOptions{JSON: true}, clients, "project", "project", composeLogsOptions{SandboxID: "sandbox", TailLines: tail}); err != nil {
				t.Fatal(err)
			}
			var got struct {
				Runs  []composeLogRunOutput  `json:"runs"`
				Cells []composeLogCellOutput `json:"cells"`
			}
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("invalid JSON: %v: %s", err, out.String())
			}
			wantCell := "first line\n中文\"\\\n"
			if tail == 1 {
				wantCell = "中文\"\\\n"
			}
			if tail == 0 {
				wantCell = ""
			}
			if len(got.Runs) != 1 || got.Runs[0].Content != tailLogOutput("agent reply\n", tail) || len(got.Cells) != 2 {
				t.Fatalf("output = %#v", got)
			}
			if got.Cells[0].CellID != "cell" || got.Cells[0].SchedulerRunID != "parent" || got.Cells[0].Content != wantCell || !got.Cells[0].LogAvailable || got.Cells[1].LogAvailable {
				t.Fatalf("cells = %#v", got.Cells)
			}
			if reads["cell"] != 1 || reads["missing"] != 1 || len(reads) != 2 {
				t.Fatalf("log reads = %#v", reads)
			}
		})
	}
}

func TestJSONLogTextWriterEscapesChunkBoundaries(t *testing.T) {
	for _, input := range []string{"中文🙂\"\\\n", "bad\xffbytes", "incomplete\xe4\xb8"} {
		var out bytes.Buffer
		writer := jsonLogTextWriter{out: &out}
		for i := range len(input) {
			if err := writer.Write(input[i : i+1]); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Finish(); err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		if out.String() != string(want[1:len(want)-1]) {
			t.Fatalf("encoded = %q, want %s", out.String(), want)
		}
	}
}

func TestJSONLogTextWriterReportsOutputErrors(t *testing.T) {
	writer := jsonLogTextWriter{out: failingLogJSONWriter{}}
	if err := writer.Write("text"); !errors.Is(err, errLogJSONOutput) {
		t.Fatalf("write error = %v", err)
	}
}

var errLogJSONOutput = errors.New("output closed")

type failingLogJSONWriter struct{}

func (failingLogJSONWriter) Write([]byte) (int, error) { return 0, errLogJSONOutput }

func TestSandboxRunCellJSONPropagatesReadErrors(t *testing.T) {
	server := newRunServiceStubServer(t, runServiceStub{followRunLogs: func(context.Context, *connect.Request[agentcomposev2.FollowRunLogsRequest], *connect.ServerStream[agentcomposev2.RunLogChunk]) error {
		return connect.NewError(connect.CodeUnavailable, errors.New("storage unavailable"))
	}})
	defer server.Close()
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var out strings.Builder
	cmd.SetOut(&out)
	err := writeSandboxRunCellJSON(cmd, cliServiceClients{run: agentcomposev2connect.NewRunServiceClient(server.Client(), server.URL)}, &agentcomposev2.SchedulerEvent{RunId: "parent", LinkedCellId: "cell"}, composeLogsOptions{TailLines: -1})
	if err == nil || !strings.Contains(err.Error(), "storage unavailable") {
		t.Fatalf("read error = %v", err)
	}
	// The cell object is still closed so the enclosing document stays valid.
	var cell composeLogCellOutput
	if err := json.Unmarshal([]byte(out.String()), &cell); err != nil || cell.LogAvailable {
		t.Fatalf("cell JSON = %s (%v)", out.String(), err)
	}
}

func TestSandboxRunCellJSONTreatsUnimplementedAsUnavailable(t *testing.T) {
	server := newRunServiceStubServer(t, runServiceStub{followRunLogs: func(context.Context, *connect.Request[agentcomposev2.FollowRunLogsRequest], *connect.ServerStream[agentcomposev2.RunLogChunk]) error {
		return connect.NewError(connect.CodeUnimplemented, errors.New("scheduler cell logs are not available"))
	}})
	defer server.Close()
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var out strings.Builder
	cmd.SetOut(&out)
	if err := writeSandboxRunCellJSON(cmd, cliServiceClients{run: agentcomposev2connect.NewRunServiceClient(server.Client(), server.URL)}, &agentcomposev2.SchedulerEvent{RunId: "parent", LinkedCellId: "cell"}, composeLogsOptions{TailLines: -1}); err != nil {
		t.Fatalf("unimplemented cell logs failed the command: %v", err)
	}
	var cell composeLogCellOutput
	if err := json.Unmarshal([]byte(out.String()), &cell); err != nil || cell.LogAvailable || cell.CellID != "cell" {
		t.Fatalf("cell JSON = %s (%v)", out.String(), err)
	}
}

func sandboxLogsRunStubs(status func() agentcomposev2.RunStatus) runServiceStub {
	return runServiceStub{
		listRuns: func(context.Context, *connect.Request[agentcomposev2.ListRunsRequest]) (*connect.Response[agentcomposev2.ListRunsResponse], error) {
			return connect.NewResponse(&agentcomposev2.ListRunsResponse{Runs: []*agentcomposev2.RunSummary{{RunId: "agent", AgentName: "worker"}}}), nil
		},
		getRun: func(context.Context, *connect.Request[agentcomposev2.GetRunRequest]) (*connect.Response[agentcomposev2.GetRunResponse], error) {
			return connect.NewResponse(&agentcomposev2.GetRunResponse{Run: testRunDetail("project", "agent", "worker", "sandbox", status(), 0, "agent reply\n")}), nil
		},
	}
}

// A daemon that cannot list cells still gets the runs document it always had.
func TestSandboxLogsJSONFallsBackToRunsWhenCellsCannotBeListed(t *testing.T) {
	server := newComposeServiceStubServer(t, composeServiceStubs{
		project: projectServiceStub{listProjectSchedulerEvents: func(context.Context, *connect.Request[agentcomposev2.ListProjectSchedulerEventsRequest]) (*connect.Response[agentcomposev2.ListProjectSchedulerEventsResponse], error) {
			return nil, connect.NewError(connect.CodeUnimplemented, errors.New("old daemon"))
		}},
		run: sandboxLogsRunStubs(func() agentcomposev2.RunStatus { return agentcomposev2.RunStatus_RUN_STATUS_SUCCEEDED }),
	})
	defer server.Close()
	clients := cliServiceClients{project: agentcomposev2connect.NewProjectServiceClient(server.Client(), server.URL), run: agentcomposev2connect.NewRunServiceClient(server.Client(), server.URL)}
	var out, errOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	if err := followOrPrintProjectLogs(cmd, cliOptions{JSON: true}, clients, "project", "project", composeLogsOptions{SandboxID: "sandbox", TailLines: -1}); err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v: %s", err, out.String())
	}
	if _, ok := got["runs"]; !ok || got["cells"] != nil || !strings.Contains(errOut.String(), "old daemon") {
		t.Fatalf("output = %s, stderr = %q", out.String(), errOut.String())
	}
}

func TestSandboxLogsJSONFollowKeepsPollingWhileRunsAreGoing(t *testing.T) {
	var polls int
	server := newComposeServiceStubServer(t, composeServiceStubs{
		project: projectServiceStub{listProjectSchedulerEvents: func(context.Context, *connect.Request[agentcomposev2.ListProjectSchedulerEventsRequest]) (*connect.Response[agentcomposev2.ListProjectSchedulerEventsResponse], error) {
			return connect.NewResponse(&agentcomposev2.ListProjectSchedulerEventsResponse{}), nil
		}},
		run: sandboxLogsRunStubs(func() agentcomposev2.RunStatus {
			polls++
			if polls < 3 {
				return agentcomposev2.RunStatus_RUN_STATUS_RUNNING
			}
			return agentcomposev2.RunStatus_RUN_STATUS_SUCCEEDED
		}),
	})
	defer server.Close()
	clients := cliServiceClients{project: agentcomposev2connect.NewProjectServiceClient(server.Client(), server.URL), run: agentcomposev2connect.NewRunServiceClient(server.Client(), server.URL)}
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	if err := followOrPrintProjectLogs(cmd, cliOptions{JSON: true}, clients, "project", "project", composeLogsOptions{SandboxID: "sandbox", TailLines: -1, Follow: true}); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(&out)
	documents := 0
	for decoder.More() {
		var doc map[string]json.RawMessage
		if err := decoder.Decode(&doc); err != nil {
			t.Fatalf("document %d: %v", documents, err)
		}
		documents++
	}
	if documents != 3 {
		t.Fatalf("documents = %d, want one per poll until the run ended", documents)
	}
}

// A daemon older than the sandbox_id filter returns the whole project's
// events; only this sandbox's cells are listed.
func TestListSandboxCellsIgnoresOtherSandboxesWhenTheFilterIsIgnored(t *testing.T) {
	// Distinct timestamps keep the cell order deterministic: listSandboxCells
	// sorts by start time, so equal timestamps fall back to map iteration
	// order.
	mineAt := timestamppb.New(time.Unix(100, 0))
	theirsAt := timestamppb.New(time.Unix(101, 0))
	unlinkedAt := timestamppb.New(time.Unix(102, 0))
	server := newComposeServiceStubServer(t, composeServiceStubs{
		project: projectServiceStub{listProjectSchedulerEvents: func(context.Context, *connect.Request[agentcomposev2.ListProjectSchedulerEventsRequest]) (*connect.Response[agentcomposev2.ListProjectSchedulerEventsResponse], error) {
			return connect.NewResponse(&agentcomposev2.ListProjectSchedulerEventsResponse{Total: 3, Events: []*agentcomposev2.SchedulerEvent{
				{Type: "scheduler.command.started", RunId: "r", LinkedCellId: "mine", LinkedSandboxId: "sandbox", CreatedAt: mineAt},
				{Type: "scheduler.command.started", RunId: "r", LinkedCellId: "theirs", LinkedSandboxId: "other", CreatedAt: theirsAt},
				{Type: "scheduler.command.completed", RunId: "r", LinkedCellId: "unlinked", CreatedAt: unlinkedAt},
			}}), nil
		}},
	})
	defer server.Close()
	cells, err := listSandboxCells(context.Background(), agentcomposev2connect.NewProjectServiceClient(server.Client(), server.URL), "project", "sandbox")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, cell := range cells {
		ids = append(ids, cell.GetLinkedCellId())
	}
	if strings.Join(ids, ",") != "mine,unlinked" {
		t.Fatalf("cells = %v", ids)
	}
}

func archivedCellLogClient(t *testing.T) (agentcomposev2connect.RunServiceClient, func()) {
	t.Helper()
	server := newRunServiceStubServer(t, runServiceStub{followRunLogs: func(context.Context, *connect.Request[agentcomposev2.FollowRunLogsRequest], *connect.ServerStream[agentcomposev2.RunLogChunk]) error {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("run log is archived"))
	}})
	return agentcomposev2connect.NewRunServiceClient(server.Client(), server.URL), server.Close
}

func TestArchivedCellLogIsShownAsArchived(t *testing.T) {
	client, closeServer := archivedCellLogClient(t)
	defer closeServer()
	cell := &agentcomposev2.SchedulerEvent{RunId: "parent", LinkedCellId: "cell", AgentName: "worker"}

	var text bytes.Buffer
	if err := writeCellLog(context.Background(), &text, client, cell, composeLogsOptions{TailLines: -1}); err != nil {
		t.Fatalf("text: %v", err)
	}
	if !strings.Contains(text.String(), "[log archived]") {
		t.Fatalf("text output = %q", text.String())
	}

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var out strings.Builder
	cmd.SetOut(&out)
	if err := writeSandboxRunCellJSON(cmd, cliServiceClients{run: client}, cell, composeLogsOptions{TailLines: -1}); err != nil {
		t.Fatalf("json: %v", err)
	}
	var got composeLogCellOutput
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil || got.LogAvailable {
		t.Fatalf("cell JSON = %s (%v)", out.String(), err)
	}
}
