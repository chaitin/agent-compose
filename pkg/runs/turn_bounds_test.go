package runs

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runlog"
)

func TestPromptAttachProjectorReportsTurnAndSeqBoundsAcrossTurns(t *testing.T) {
	logsPath := filepath.Join(t.TempDir(), "runs", "run-turn-bounds", runlog.FileName)
	run := domain.ProjectRunRecord{
		RunID:     "run-turn-bounds",
		ProjectID: "proj-1",
		AgentName: "assistant",
		Prompt:    "first question",
		LogFormat: runlog.FormatJSONL,
		LogsPath:  logsPath,
	}
	t.Cleanup(func() { _ = closeRunLog(context.Background(), logsPath) })

	projector := newPromptAttachProjector(run, nil, logsPath, nil)

	turn1Payload := `{"type":"agent_event","seq":1,"event":{"kind":"text_delta","step":1,"text":"first answer\n"}}` + "\n" +
		`{"type":"agent_turn_completed","seq":2,"finalText":"first answer\n","stopReason":"stop"}` + "\n"
	outputs1, _, err := projector.Project([]byte(turn1Payload))
	if err != nil {
		t.Fatalf("turn 1 project: %v", err)
	}
	var turn1Completed *RunAttachOutput
	for i := range outputs1 {
		if outputs1[i].Kind == RunAttachOutputAgentTurnCompleted {
			turn1Completed = &outputs1[i]
		}
	}
	if turn1Completed == nil {
		t.Fatalf("turn 1 did not emit AgentTurnCompleted: %#v", outputs1)
	}
	if turn1Completed.Turn != 1 || turn1Completed.StartLogSeq != 1 || turn1Completed.EndLogSeq <= turn1Completed.StartLogSeq {
		t.Fatalf("turn 1 bounds = turn:%d start:%d end:%d", turn1Completed.Turn, turn1Completed.StartLogSeq, turn1Completed.EndLogSeq)
	}

	if err := projector.AppendHumanMessageFrame("second question", "frame-2"); err != nil {
		t.Fatalf("append turn 2 human message: %v", err)
	}
	turn2Payload := `{"type":"agent_event","seq":3,"event":{"kind":"text_delta","step":1,"text":"second answer\n"}}` + "\n" +
		`{"type":"agent_turn_completed","seq":4,"finalText":"second answer\n","stopReason":"stop"}` + "\n"
	outputs2, _, err := projector.Project([]byte(turn2Payload))
	if err != nil {
		t.Fatalf("turn 2 project: %v", err)
	}
	var turn2Completed *RunAttachOutput
	for i := range outputs2 {
		if outputs2[i].Kind == RunAttachOutputAgentTurnCompleted {
			turn2Completed = &outputs2[i]
		}
	}
	if turn2Completed == nil {
		t.Fatalf("turn 2 did not emit AgentTurnCompleted: %#v", outputs2)
	}
	if turn2Completed.Turn != 2 || turn2Completed.StartLogSeq != turn1Completed.EndLogSeq+1 || turn2Completed.EndLogSeq <= turn2Completed.StartLogSeq {
		t.Fatalf("turn 2 bounds = turn:%d start:%d end:%d (turn1 end=%d)", turn2Completed.Turn, turn2Completed.StartLogSeq, turn2Completed.EndLogSeq, turn1Completed.EndLogSeq)
	}

	if err := closeRunLog(context.Background(), logsPath); err != nil {
		t.Fatalf("close run log: %v", err)
	}

	// Verify rebuilding from log preserves the turn bounds.
	rebuilt := newAgentRunProjector(context.Background(), run, nil, logsPath, nil)
	if err := rebuilt.rebuildFromLog(); err != nil {
		t.Fatalf("rebuildFromLog: %v", err)
	}
	if rebuilt.turn != 2 || rebuilt.turnStartSeq != turn2Completed.StartLogSeq || rebuilt.turnEndSeq != turn2Completed.EndLogSeq {
		t.Fatalf("rebuilt bounds = turn:%d start:%d end:%d, want turn:2 start:%d end:%d",
			rebuilt.turn, rebuilt.turnStartSeq, rebuilt.turnEndSeq, turn2Completed.StartLogSeq, turn2Completed.EndLogSeq)
	}

	// Verify slicing runlog by the reported bounds returns exactly turn 2.
	entries, _, done, err := runlog.ReadEntryBatchFiltered(logsPath, 0, runlog.EntryFilter{
		AfterSeq: turn2Completed.StartLogSeq - 1,
		EndSeq:   turn2Completed.EndLogSeq,
	}, 0)
	if err != nil {
		t.Fatalf("ReadEntryBatchFiltered: %v", err)
	}
	if !done || len(entries) != 3 || entries[0].Type != runlog.EntryUser || entries[0].Text != "second question" || entries[2].Type != runlog.EntryTurnEnd {
		t.Fatalf("turn 2 slice = %#v (done=%v)", entries, done)
	}
}

func TestPromptAttachProjectorZeroesTurnBoundsWhenLogWriteFails(t *testing.T) {
	// Point LogsPath under a regular file so opening the log fails while
	// initial turn/start_seq were seeded from run.Prompt.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	logsPath := filepath.Join(blocker, runlog.FileName)
	run := domain.ProjectRunRecord{
		RunID:     "run-log-fail",
		ProjectID: "proj-1",
		AgentName: "assistant",
		Prompt:    "first question",
		LogFormat: runlog.FormatJSONL,
		LogsPath:  logsPath,
	}

	projector := newPromptAttachProjector(run, nil, logsPath, nil)
	payload := `{"type":"agent_event","seq":1,"event":{"kind":"text_delta","step":1,"text":"answer\n"}}` + "\n" +
		`{"type":"agent_turn_completed","seq":2,"finalText":"answer\n","stopReason":"stop"}` + "\n"
	outputs, _, err := projector.Project([]byte(payload))
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	var completed *RunAttachOutput
	for i := range outputs {
		if outputs[i].Kind == RunAttachOutputAgentTurnCompleted {
			completed = &outputs[i]
		}
	}
	if completed == nil {
		t.Fatalf("did not emit AgentTurnCompleted: %#v", outputs)
	}
	if completed.Turn != 0 || completed.StartLogSeq != 0 || completed.EndLogSeq != 0 {
		t.Fatalf("bounds on log write failure = turn:%d start:%d end:%d, want all zero",
			completed.Turn, completed.StartLogSeq, completed.EndLogSeq)
	}
}
