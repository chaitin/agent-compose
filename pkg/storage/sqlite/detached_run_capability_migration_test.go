package sqlite

import (
	"database/sql"
	"testing"
)

func TestDetachedRunCapabilityMigrationPreservesV27Runs(t *testing.T) {
	ctx := t.Context()
	db := newMemoryDB(t)
	chain := loadV2MigrationDesignChain(t)
	if err := applyMigrationSet(ctx, db, chain[:27]); err != nil {
		t.Fatalf("apply v27 prefix: %v", err)
	}
	for _, statement := range []string{
		`INSERT INTO project(id,name,created_at,updated_at) VALUES('p','project',1,1)`,
		`INSERT INTO project_agent(id,project_id,agent_name,created_at,updated_at) VALUES('a','p','worker',1,1)`,
		`INSERT INTO project_run(run_id,project_id,agent_id,status,sandbox_id,execution_id,detach,detach_kind,deadline,client_request_id,created_at,updated_at)
		 VALUES('legacy','p','a','running','sandbox-1','exec-1',1,'command',3000,'request-1',1,1)`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed v27 run: %v", err)
		}
	}

	if err := applyMigrationSet(ctx, db, chain[:28]); err != nil {
		t.Fatalf("upgrade to v28: %v", err)
	}
	var matched int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_run WHERE run_id = 'legacy'
		AND status = 'running' AND sandbox_id = 'sandbox-1' AND execution_id = 'exec-1'
		AND detach = 1 AND detach_kind = 'command' AND deadline = 3000 AND client_request_id = 'request-1'`).Scan(&matched); err != nil || matched != 1 {
		t.Fatalf("preserved v27 run count = %d, want 1; err=%v", matched, err)
	}
	var tokenHash sql.NullString
	var binding string
	if err := db.QueryRowContext(ctx, `SELECT detached_capability_token_hash, detached_capability_json FROM project_run WHERE run_id = 'legacy'`).Scan(&tokenHash, &binding); err != nil {
		t.Fatalf("load capability defaults: %v", err)
	}
	if tokenHash.Valid || binding != "" {
		t.Fatal("upgrade gave a legacy run a detached capability binding")
	}
	assertSQLiteIndexUnique(t, db, "idx_project_run_detached_capability_token", true)
}
