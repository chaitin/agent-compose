package sqlite

import (
	"strings"
	"testing"
)

func TestProjectRunClientRequestIDMigrationPreservesV26Runs(t *testing.T) {
	ctx := t.Context()
	db := newMemoryDB(t)
	if err := MigrateThrough(ctx, db, 26); err != nil {
		t.Fatal(err)
	}
	// Prior to global admission two triggers could legitimately use the same key.
	for _, statement := range []string{
		`INSERT INTO project(id,name,created_at,updated_at) VALUES('p','project',1,1)`,
		`INSERT INTO project_agent(id,project_id,agent_name,created_at,updated_at) VALUES('a','p','worker',1,1)`,
		`INSERT INTO project_scheduler(id,project_id,scheduler_id,agent_name,revision,enabled,trigger_count,spec_json,created_at,updated_at) VALUES('s','p','s','worker',1,1,2,'{}',1,1)`,
		`INSERT INTO project_run(run_id,project_id,agent_id,agent_name,source,created_at,updated_at) VALUES('old','p','a','worker','manual',1,1)`,
		`INSERT INTO scheduler_run(scheduler_id,run_id,trigger_id,started_at,client_request_id) VALUES('s','r1','t1',1,'shared'),('s','r2','t2',2,'shared')`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var key string
	if err := db.QueryRowContext(ctx, `SELECT client_request_id FROM project_run WHERE run_id='old'`).Scan(&key); err != nil || key != "" {
		t.Fatalf("expected an empty request key for the old run: %v", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scheduler_run WHERE client_request_id='shared'`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("retained scheduler runs = %d, want 2: %v", count, err)
	}
	for _, tc := range []struct{ query, index string }{
		{`SELECT run_id FROM project_run WHERE client_request_id='key'`, "idx_project_run_client_request_id"},
		{`SELECT run_id FROM scheduler_run WHERE client_request_id='key'`, "idx_scheduler_run_client_request_id"},
	} {
		var id, parent, unused int
		var plan string
		if err := db.QueryRowContext(ctx, "EXPLAIN QUERY PLAN "+tc.query).Scan(&id, &parent, &unused, &plan); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, tc.index) {
			t.Errorf("expected %s, got %s", tc.index, plan)
		}
	}
}
