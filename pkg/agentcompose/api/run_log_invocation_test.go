package api

import (
	"testing"

	"github.com/chaitin/agent-compose/pkg/runlog"
)

func TestRunLogEntryPreservesSDKInvocation(t *testing.T) {
	entry := RunLogEntryToProto(runlog.Entry{InvocationID: "sdk-a1", Type: runlog.EntryToolCall, Tool: &runlog.Tool{ID: "tool-1", Name: "shell"}})
	if entry.GetInvocationId() != "sdk-a1" || entry.GetToolCall().GetId() != "tool-1" {
		t.Fatalf("SDK invocation identity lost: %v", entry)
	}
}
