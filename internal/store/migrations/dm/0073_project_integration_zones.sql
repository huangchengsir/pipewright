CREATE TABLE IF NOT EXISTS project_integration_zones (
 project_id VARCHAR(128 CHAR) NOT NULL,
 zone_json CLOB NOT NULL,
 NOT CLUSTER PRIMARY KEY (project_id)
) STORAGE(USING LONG ROW);
