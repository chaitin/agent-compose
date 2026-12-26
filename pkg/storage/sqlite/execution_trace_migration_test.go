package sqlite

import (
	"context"
	"testing"
)

func TestExecutionTraceMigrationPreservesV28Rows(t *testing.T) {
	ctx := context.Background()
	db := newMemoryDB(t)
	chain := loadV2MigrationDesignChain(t)
	if err := applyMigrationSet(ctx, db, chain[:28]); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO project(id,name,created_at,updated_at) VALUES('p','project',1,1)`,
		`INSERT INTO project_agent(id,project_id,agent_name,created_at,updated_at) VALUES('a','p','worker',1,1)`,
		`INSERT INTO project_scheduler(id,project_id,scheduler_id,agent_name,revision,enabled,trigger_count,spec_json,created_at,updated_at) VALUES('s','p','s','worker',1,1,1,'{}',1,1)`,
		`INSERT INTO scheduler_run(scheduler_id,run_id,trigger_id,trigger_kind,trigger_source,status,started_at,change_seq,client_request_id) VALUES('s','sr-legacy','t1','event','webhook.github.push','succeeded',1000,5,'req-1')`,
		`INSERT INTO project_run(run_id,project_id,agent_id,status,created_at,updated_at) VALUES('pr-legacy','p','a','succeeded',1000,1001)`,
		`INSERT INTO event(id,topic,source,correlation_id,payload_hash,payload_json,dispatch_status,parent_event_id,created_at) VALUES('evt-legacy','workflow.done','scheduler','corr-legacy','hash','{}','published_to_bus','evt-payload-parent',1000)`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed v28 row (%s): %v", statement, err)
		}
	}
	if err := applyMigrationSet(ctx, db, chain); err != nil {
		t.Fatal(err)
	}

	var srCorr, srEvent, srPubRun, srPubType, srReqID string
	var srChangeSeq int64
	if err := db.QueryRowContext(ctx, `SELECT correlation_id, trigger_event_id, trigger_publisher_run_id, trigger_publisher_type, client_request_id, change_seq FROM scheduler_run WHERE run_id = 'sr-legacy'`).
		Scan(&srCorr, &srEvent, &srPubRun, &srPubType, &srReqID, &srChangeSeq); err != nil {
		t.Fatal(err)
	}
	if srCorr != "" || srEvent != "" || srPubRun != "" || srPubType != "" || srReqID != "req-1" || srChangeSeq != 5 {
		t.Fatalf("legacy scheduler_run = (%q, %q, %q, %q, %q, %d), want empty trace fields and preserved req-1/5", srCorr, srEvent, srPubRun, srPubType, srReqID, srChangeSeq)
	}

	var prCorr string
	if err := db.QueryRowContext(ctx, `SELECT correlation_id FROM project_run WHERE run_id = 'pr-legacy'`).Scan(&prCorr); err != nil {
		t.Fatal(err)
	}
	if prCorr != "" {
		t.Fatalf("legacy project_run correlation_id = %q, want empty", prCorr)
	}

	var hopDepth int
	var runtimeParent, dispatchReason, legacyParent string
	if err := db.QueryRowContext(ctx, `SELECT hop_depth, runtime_parent_event_id, dispatch_reason, parent_event_id FROM event WHERE id = 'evt-legacy'`).
		Scan(&hopDepth, &runtimeParent, &dispatchReason, &legacyParent); err != nil {
		t.Fatal(err)
	}
	if hopDepth != 0 || runtimeParent != "" || dispatchReason != "" || legacyParent != "evt-payload-parent" {
		t.Fatalf("legacy event = (%d, %q, %q, %q), want 0/' '/' '/evt-payload-parent", hopDepth, runtimeParent, dispatchReason, legacyParent)
	}

	for _, statement := range []string{
		`INSERT INTO scheduler_run(scheduler_id,run_id,trigger_id,status,started_at,correlation_id,trigger_event_id,trigger_publisher_run_id,trigger_publisher_type) VALUES('s','sr-new','t1','running',2000,'corr-1','evt-1','sr-parent','scheduler')`,
		`INSERT INTO project_run(run_id,project_id,agent_id,status,created_at,updated_at,correlation_id) VALUES('pr-new','p','a','running',2000,2000,'corr-1')`,
		`INSERT INTO event(id,topic,source,correlation_id,payload_hash,payload_json,dispatch_status,created_at,hop_depth,runtime_parent_event_id,dispatch_reason) VALUES('evt-new','workflow.next','scheduler','corr-1','hash2','{}','dead_letter',2000,3,'evt-1','max_hop_depth_exceeded')`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("insert v29 row (%s): %v", statement, err)
		}
	}

	if err := db.QueryRowContext(ctx, `SELECT correlation_id, trigger_event_id, trigger_publisher_run_id, trigger_publisher_type FROM scheduler_run WHERE run_id = 'sr-new'`).
		Scan(&srCorr, &srEvent, &srPubRun, &srPubType); err != nil {
		t.Fatal(err)
	}
	if srCorr != "corr-1" || srEvent != "evt-1" || srPubRun != "sr-parent" || srPubType != "scheduler" {
		t.Fatalf("new scheduler_run = (%q, %q, %q, %q)", srCorr, srEvent, srPubRun, srPubType)
	}
	if err := db.QueryRowContext(ctx, `SELECT correlation_id FROM project_run WHERE run_id = 'pr-new'`).Scan(&prCorr); err != nil || prCorr != "corr-1" {
		t.Fatalf("new project_run correlation_id = %q, err = %v", prCorr, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT hop_depth, runtime_parent_event_id, dispatch_reason FROM event WHERE id = 'evt-new'`).
		Scan(&hopDepth, &runtimeParent, &dispatchReason); err != nil {
		t.Fatal(err)
	}
	if hopDepth != 3 || runtimeParent != "evt-1" || dispatchReason != "max_hop_depth_exceeded" {
		t.Fatalf("new event = (%d, %q, %q)", hopDepth, runtimeParent, dispatchReason)
	}
}
