CREATE TABLE IF NOT EXISTS delivery_records (
    record_id VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
    team_id VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
    area VARCHAR(32) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
    project_id VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
    revision BIGINT NOT NULL,
    payload LONGTEXT NOT NULL,
    PRIMARY KEY (record_id)
) ENGINE=InnoDB;
CREATE INDEX idx_delivery_scope ON delivery_records (team_id, area, project_id);
