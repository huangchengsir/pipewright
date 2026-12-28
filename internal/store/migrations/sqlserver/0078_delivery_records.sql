CREATE TABLE delivery_records (
    record_id NVARCHAR(64) COLLATE Latin1_General_100_BIN2 NOT NULL,
    team_id NVARCHAR(64) COLLATE Latin1_General_100_BIN2 NOT NULL,
    area NVARCHAR(32) COLLATE Latin1_General_100_BIN2 NOT NULL,
    project_id NVARCHAR(64) COLLATE Latin1_General_100_BIN2 NOT NULL,
    revision BIGINT NOT NULL,
    payload NVARCHAR(MAX) NOT NULL,
    PRIMARY KEY NONCLUSTERED (record_id)
);
CREATE INDEX idx_delivery_scope ON delivery_records (team_id, area, project_id);
