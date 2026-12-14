package runs

import (
	"encoding/json"
	"testing"

	"github.com/chaitin/agent-compose/internal/projects"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestTransitionFromAgentCellRecordsFinalTextMetadata(t *testing.T) {
	run := domain.ProjectRunRecord{RunID: "run-final-text"}
	cell := domain.NotebookCell{ID: "cell-1", Output: "thinking...\ncat SKILL.md\n{...}", Success: true}

	transition := TransitionFromAgentCell(run, nil, cell, "here is the answer", nil)

	var metadata struct {
		FinalText string `json:"finalText"`
	}
	if err := json.Unmarshal([]byte(transition.ResultJSON), &metadata); err != nil {
		t.Fatalf("unmarshal ResultJSON: %v", err)
	}
	if metadata.FinalText != "here is the answer" {
		t.Fatalf("ResultJSON finalText = %q, want the assistant message", metadata.FinalText)
	}
	if transition.Output != cell.Output {
		t.Fatalf("Output = %q, want the untouched transcript %q", transition.Output, cell.Output)
	}
}

func TestCleanupPolicyMatchesStoredRunDefaults(t *testing.T) {
	for _, test := range []struct {
		policy string
		want   string
		action string
	}{
		{policy: "", want: domain.ProjectRunCleanupStopOnCompletion, action: domain.ProjectRunCompletionActionStop},
		{policy: "unknown", want: domain.ProjectRunCleanupStopOnCompletion, action: domain.ProjectRunCompletionActionStop},
		{policy: " STOP_ON_COMPLETION ", want: domain.ProjectRunCleanupStopOnCompletion, action: domain.ProjectRunCompletionActionStop},
		{policy: " KEEP_RUNNING ", want: domain.ProjectRunCleanupKeepRunning, action: domain.ProjectRunCompletionActionNone},
		{policy: " REMOVE_ON_COMPLETION ", want: domain.ProjectRunCleanupRemoveOnCompletion, action: domain.ProjectRunCompletionActionRemove},
	} {
		t.Run(test.policy, func(t *testing.T) {
			record, err := projects.NormalizeRunRecord(domain.ProjectRunRecord{
				RunID: "run-1", ProjectID: "project-1", CleanupPolicy: test.policy,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := NormalizeCleanupPolicy(test.policy); got != test.want || record.CleanupPolicy != test.want {
				t.Fatalf("cleanup policy: execution=%q, stored=%q; want %q", got, record.CleanupPolicy, test.want)
			}
			if got := CompletionCleanupAction(test.policy, true, true); got != test.action {
				t.Fatalf("CompletionCleanupAction(%q) = %q, want %q", test.policy, got, test.action)
			}
		})
	}
}

func TestCleanLocalWorkspacePathPreservesSourceRootContext(t *testing.T) {
	_, err := CleanLocalWorkspacePath(" ../outside ")
	if err == nil || err.Error() != `local workspace path "../outside" escapes project source root` {
		t.Fatalf("CleanLocalWorkspacePath error = %v; want project source root context", err)
	}
}
