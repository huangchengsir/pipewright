CREATE TABLE IF NOT EXISTS project_integration_zones (
 project_id VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
 zone_json LONGTEXT NOT NULL,
 PRIMARY KEY (project_id)
);
