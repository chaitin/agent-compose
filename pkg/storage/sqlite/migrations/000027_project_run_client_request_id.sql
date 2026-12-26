ALTER TABLE project_run ADD COLUMN client_request_id TEXT NOT NULL DEFAULT '';

CREATE INDEX idx_project_run_client_request_id ON project_run(client_request_id);
-- Historical scheduler keys were scoped to a trigger and can repeat.
CREATE INDEX idx_scheduler_run_client_request_id ON scheduler_run(client_request_id);
