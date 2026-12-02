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

func TestRunLogEntryMapsReasoning(t *testing.T) {
	entry := RunLogEntryToProto(runlog.Entry{Type: runlog.EntryReasoning, Text: "thinking\n"})
	if entry.GetReasoning().GetText() != "thinking\n" {
		t.Fatalf("reasoning lost: %v", entry)
	}
	marker := RunLogEntryToProto(runlog.Entry{Type: runlog.EntryTruncated, Reasoning: true})
	if !marker.GetTruncated().GetReasoning() {
		t.Fatalf("reasoning marker lost: %v", marker)
	}
}
