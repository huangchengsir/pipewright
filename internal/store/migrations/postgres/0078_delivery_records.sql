CREATE TABLE IF NOT EXISTS delivery_records (
    record_id TEXT COLLATE "C" NOT NULL,
    team_id TEXT COLLATE "C" NOT NULL,
    area TEXT COLLATE "C" NOT NULL,
    project_id TEXT COLLATE "C" NOT NULL,
    revision BIGINT NOT NULL,
    payload TEXT NOT NULL,
    PRIMARY KEY (record_id)
);
CREATE INDEX idx_delivery_scope ON delivery_records (team_id, area, project_id);
