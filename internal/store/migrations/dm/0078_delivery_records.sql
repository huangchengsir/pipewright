CREATE TABLE IF NOT EXISTS delivery_records (
    record_id VARCHAR(64 CHAR) NOT NULL,
    team_id VARCHAR(64 CHAR) NOT NULL,
    area VARCHAR(32 CHAR) NOT NULL,
    project_id VARCHAR(64 CHAR) NOT NULL,
    revision BIGINT NOT NULL,
    payload CLOB NOT NULL,
    NOT CLUSTER PRIMARY KEY (record_id)
) STORAGE(USING LONG ROW);
-- pipewright:statement
CREATE INDEX idx_delivery_scope ON delivery_records (team_id, area, project_id);
