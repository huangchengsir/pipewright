CREATE TABLE IF NOT EXISTS project_integration_zones (
 project_id VARCHAR(128) COLLATE "C" NOT NULL,
 zone_json TEXT NOT NULL,
 PRIMARY KEY (project_id)
);
