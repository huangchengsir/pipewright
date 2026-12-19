CREATE TABLE project_integration_zones (
 project_id NVARCHAR(128) COLLATE Latin1_General_100_BIN2 NOT NULL,
 zone_json NVARCHAR(MAX) NOT NULL,
 PRIMARY KEY NONCLUSTERED (project_id)
);
