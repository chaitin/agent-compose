-- Seek directly to the next run in a sandbox conversation scan.
CREATE INDEX idx_project_run_sandbox_created ON project_run(sandbox_id, created_at, run_id);
