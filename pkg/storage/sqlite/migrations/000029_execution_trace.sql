ALTER TABLE scheduler_run ADD COLUMN correlation_id TEXT NOT NULL DEFAULT '';
ALTER TABLE scheduler_run ADD COLUMN trigger_event_id TEXT NOT NULL DEFAULT '';
ALTER TABLE scheduler_run ADD COLUMN trigger_publisher_run_id TEXT NOT NULL DEFAULT '';
ALTER TABLE scheduler_run ADD COLUMN trigger_publisher_type TEXT NOT NULL DEFAULT '';

ALTER TABLE project_run ADD COLUMN correlation_id TEXT NOT NULL DEFAULT '';

ALTER TABLE event ADD COLUMN hop_depth INTEGER NOT NULL DEFAULT 0;
ALTER TABLE event ADD COLUMN runtime_parent_event_id TEXT NOT NULL DEFAULT '';
ALTER TABLE event ADD COLUMN dispatch_reason TEXT NOT NULL DEFAULT '';
