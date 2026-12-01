package configstore

import (
	"context"
	"testing"
	"time"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// The run handler finds the message store by type assertion; this pins that
// the real store provides it, which a handler test with a fake cannot.
var _ interface {
	ListProjectRunMessagesPage(context.Context, string, string, domain.RunMessagePosition, int) ([]domain.RunMessageRecord, error)
} = (*ConfigStore)(nil)

func TestProjectRunMessagesPageByRunAndBySandbox(t *testing.T) {
	ctx := context.Background()
	store := FromDB(newMemoryDB(t))
	if err := store.initSchema(ctx); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	project, err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "project-messages", Name: "messages"})
	if err != nil {
		t.Fatal(err)
	}
	agentID := createRunEventTestAgent(t, runEventTestAgentSpec{Ctx: ctx, Store: store, ProjectID: project.ID, AgentName: "worker"})
	for _, runID := range []string{"run-b", "run-a"} {
		if _, err := store.CreateProjectRun(ctx, domain.ProjectRunRecord{RunID: runID, ProjectID: project.ID, AgentName: "worker", AgentID: agentID, SandboxID: "sandbox-shared", Status: domain.ProjectRunStatusRunning, CreatedAt: time.Unix(100, 0)}); err != nil {
			t.Fatal(err)
		}
	}
	events := []domain.ProjectRunEventRecord{
		{ID: "a-user", RunID: "run-a", Kind: domain.ProjectRunEventKindUserMessage, Text: "first", LogSeq: 1, CreatedAt: time.UnixMilli(1000)},
		{ID: "a-agent", RunID: "run-a", Kind: domain.ProjectRunEventKindAgentMessage, Text: "reply", LogSeq: 4, CreatedAt: time.UnixMilli(500)},
		{ID: "a-status", RunID: "run-a", Kind: domain.ProjectRunEventKindStatus},
		{ID: "b-user", RunID: "run-b", Kind: domain.ProjectRunEventKindUserMessage, Text: "again", LogSeq: 1, CreatedAt: time.Unix(100, 0)},
	}
	for _, event := range events {
		if _, _, err := store.AppendProjectRunEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}

	byRun, err := store.ListProjectRunMessagesPage(ctx, "run-a", "", domain.RunMessagePosition{}, 10)
	if err != nil || len(byRun) != 2 || byRun[0].ID != "a-user" || byRun[1].LogSeq != 4 {
		t.Fatalf("messages of run-a = %+v, %v", byRun, err)
	}
	first, err := store.ListProjectRunMessagesPage(ctx, "", "sandbox-shared", domain.RunMessagePosition{}, 1)
	if err != nil || len(first) != 1 || first[0].ID != "a-user" {
		t.Fatalf("first page=%+v,%v", first, err)
	}
	pos := domain.RunMessagePosition{RunCreatedAt: first[0].RunCreatedAt, RunID: first[0].RunID, Sequence: first[0].Sequence}
	bySandbox, err := store.ListProjectRunMessagesPage(ctx, "", "sandbox-shared", pos, 10)
	if err != nil || len(bySandbox) != 2 || bySandbox[0].ID != "a-agent" || bySandbox[1].ID != "b-user" {
		t.Fatalf("sandbox page=%+v,%v", bySandbox, err)
	}
	// A continuation keeps the persisted sequence order even with backdated
	// message timestamps, and resumes within its last run without duplicates.
	single, err := store.ListProjectRunMessagesPage(ctx, "run-a", "", pos, 10)
	if err != nil || len(single) != 1 || single[0].ID != "a-agent" {
		t.Fatalf("run continuation=%+v,%v", single, err)
	}
	last := bySandbox[len(bySandbox)-1]
	end, err := store.ListProjectRunMessagesPage(ctx, "", "sandbox-shared", domain.RunMessagePosition{RunCreatedAt: last.RunCreatedAt, RunID: last.RunID, Sequence: last.Sequence}, 1)
	if err != nil || len(end) != 0 {
		t.Fatalf("end page=%+v,%v", end, err)
	}
	// Removing a preceding event cannot shift the continuation position.
	if _, err := store.db.ExecContext(ctx, "DELETE FROM project_run_event WHERE id = ?", "a-user"); err != nil {
		t.Fatal(err)
	}
	again, err := store.ListProjectRunMessagesPage(ctx, "", "sandbox-shared", pos, 10)
	if err != nil || len(again) != 2 || again[0].ID != "a-agent" {
		t.Fatalf("page after deletion=%+v,%v", again, err)
	}
	empty, err := store.ListProjectRunMessagesPage(ctx, "", "sandbox-with-only-shell", domain.RunMessagePosition{}, 10)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty sandbox=%+v,%v", empty, err)
	}
}
