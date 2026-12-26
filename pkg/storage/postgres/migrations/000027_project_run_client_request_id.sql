ALTER TABLE project_run ADD COLUMN client_request_id TEXT COLLATE "C" NOT NULL DEFAULT '';

-- Keys are opaque and used only for equality; avoid the btree entry size limit.
CREATE INDEX idx_project_run_client_request_id ON project_run USING hash(client_request_id);
-- Historical scheduler keys were scoped to a trigger and can repeat.
CREATE INDEX idx_scheduler_run_client_request_id ON scheduler_run USING hash(client_request_id);
