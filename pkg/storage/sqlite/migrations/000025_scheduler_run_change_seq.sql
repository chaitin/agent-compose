ALTER TABLE scheduler_run ADD COLUMN change_seq INTEGER NOT NULL DEFAULT 0;

CREATE INDEX idx_scheduler_run_change_seq ON scheduler_run(scheduler_id, change_seq);

CREATE TABLE scheduler_run_change_counter (
    singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
    value INTEGER NOT NULL DEFAULT 0
);
