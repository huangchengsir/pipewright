CREATE TABLE IF NOT EXISTS retention_manual_results (
 run_id TEXT COLLATE BINARY NOT NULL,
 result_json TEXT NOT NULL,
 PRIMARY KEY (run_id)
);
