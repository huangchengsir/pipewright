CREATE TABLE IF NOT EXISTS delivery_records (
    record_id TEXT NOT NULL,
    team_id TEXT NOT NULL,
    area TEXT NOT NULL,
    project_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    payload TEXT NOT NULL,
    PRIMARY KEY (record_id)
);
CREATE INDEX idx_delivery_scope ON delivery_records (team_id, area, project_id);
