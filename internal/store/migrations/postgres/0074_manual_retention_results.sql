CREATE TABLE IF NOT EXISTS retention_manual_results (
 run_id VARCHAR(128) COLLATE "C" NOT NULL,
 result_json TEXT NOT NULL,
 PRIMARY KEY (run_id)
);
