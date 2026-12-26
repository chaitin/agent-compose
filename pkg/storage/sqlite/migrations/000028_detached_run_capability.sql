ALTER TABLE project_run ADD COLUMN detached_capability_token_hash TEXT;
ALTER TABLE project_run ADD COLUMN detached_capability_json TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX idx_project_run_detached_capability_token ON project_run(detached_capability_token_hash);
