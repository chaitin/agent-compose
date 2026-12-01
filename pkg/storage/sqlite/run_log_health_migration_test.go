package sqlite

import (
	"context"
	"testing"
)

func TestIntegrationRunLogHealthMigrationPreservesV22Runs(t *testing.T) {
	ctx := context.Background()
	db := newMemoryDB(t)
	chain := loadV2MigrationDesignChain(t)
	if err := applyMigrationSet(ctx, db, chain[:22]); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`INSERT INTO project(id,name,created_at,updated_at) VALUES('p','project',1,1)`,
		`INSERT INTO project_agent(id,project_id,agent_name,created_at,updated_at) VALUES('a','p','worker',1,1)`,
		`INSERT INTO project_run(run_id,project_id,agent_id,agent_name,status,output,log_format,created_at,updated_at) VALUES('r','p','a','worker','succeeded','answer','jsonl',1,1)`,
	} {
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if err := applyMigrationSet(ctx, db, chain); err != nil {
		t.Fatal(err)
	}
	var status, output, format, provider string
	var incomplete int
	if err := db.QueryRowContext(ctx, `SELECT status,output,log_format,log_incomplete,agent_provider FROM project_run WHERE run_id='r'`).Scan(&status, &output, &format, &incomplete, &provider); err != nil {
		t.Fatal(err)
	}
	if status != "succeeded" || output != "answer" || format != "jsonl" || incomplete != 0 || provider != "" {
		t.Fatalf("status=%q output=%q format=%q incomplete=%d provider=%q", status, output, format, incomplete, provider)
	}
}
