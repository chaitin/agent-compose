package sqlite

import (
	"context"
	"testing"
)

func TestIntegrationSchedulerRunChangeSeqMigrationPreservesV24Runs(t *testing.T) {
	ctx := context.Background()
	db := newMemoryDB(t)
	chain := loadV2MigrationDesignChain(t)
	if err := applyMigrationSet(ctx, db, chain[:24]); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`INSERT INTO project(id,name,created_at,updated_at) VALUES('p','project',1,1)`,
		`INSERT INTO project_agent(id,project_id,agent_name,created_at,updated_at) VALUES('a','p','worker',1,1)`,
		`INSERT INTO project_scheduler(id,project_id,scheduler_id,agent_name,revision,enabled,trigger_count,spec_json,created_at,updated_at) VALUES('s','p','s','worker',1,1,1,'{}',1,1)`,
		`INSERT INTO scheduler_run(scheduler_id,run_id,trigger_id,status,started_at) VALUES('s','r-legacy','t1','succeeded',1000)`,
	} {
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if err := applyMigrationSet(ctx, db, chain); err != nil {
		t.Fatal(err)
	}
	var changeSeq int64
	if err := db.QueryRowContext(ctx, `SELECT change_seq FROM scheduler_run WHERE run_id = 'r-legacy'`).Scan(&changeSeq); err != nil {
		t.Fatal(err)
	}
	if changeSeq != 0 {
		t.Fatalf("legacy scheduler_run change_seq = %d, want 0", changeSeq)
	}
	var counterRows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scheduler_run_change_counter`).Scan(&counterRows); err != nil {
		t.Fatal(err)
	}
	if counterRows != 0 {
		t.Fatalf("scheduler_run_change_counter initial rows = %d, want 0", counterRows)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO scheduler_run_change_counter(singleton, value) VALUES(2, 1)`); err == nil {
		t.Fatal("inserting singleton=2 succeeded, want CHECK(singleton = 1) failure")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO scheduler_run_change_counter(singleton, value) VALUES(1, 5)`); err != nil {
		t.Fatalf("insert singleton=1: %v", err)
	}
}
