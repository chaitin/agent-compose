package sqlite

import (
	"context"
	"testing"
)

func TestSchedulerRunClientRequestIDMigrationPreservesV25Runs(t *testing.T) {
	ctx := context.Background()
	db := newMemoryDB(t)
	chain := loadV2MigrationDesignChain(t)
	if err := applyMigrationSet(ctx, db, chain[:25]); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO project(id,name,created_at,updated_at) VALUES('p','project',1,1)`,
		`INSERT INTO project_agent(id,project_id,agent_name,created_at,updated_at) VALUES('a','p','worker',1,1)`,
		`INSERT INTO project_scheduler(id,project_id,scheduler_id,agent_name,revision,enabled,trigger_count,spec_json,created_at,updated_at) VALUES('s','p','s','worker',1,1,1,'{}',1,1)`,
		`INSERT INTO scheduler_run(scheduler_id,run_id,trigger_id,status,started_at,change_seq) VALUES('s','r-legacy','t1','succeeded',1000,5)`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := applyMigrationSet(ctx, db, chain); err != nil {
		t.Fatal(err)
	}
	var key string
	var seq int64
	if err := db.QueryRowContext(ctx, `SELECT client_request_id, change_seq FROM scheduler_run WHERE run_id = 'r-legacy'`).Scan(&key, &seq); err != nil {
		t.Fatal(err)
	}
	if key != "" || seq != 5 {
		t.Fatalf("legacy scheduler_run has key %q and change_seq %d, want empty key and change_seq 5", key, seq)
	}
	const requestID = "retry:manual/1"
	if _, err := db.ExecContext(ctx, `INSERT INTO scheduler_run(scheduler_id,run_id,trigger_id,status,started_at,client_request_id) VALUES('s','r-new','t1','running',2000,?)`, requestID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT client_request_id FROM scheduler_run WHERE run_id = 'r-new'`).Scan(&key); err != nil || key != requestID {
		t.Fatalf("new scheduler_run key = %q, want %q; err = %v", key, requestID, err)
	}
}
