CREATE TABLE IF NOT EXISTS retention_manual_results (
 run_id VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
 result_json LONGTEXT NOT NULL,
 PRIMARY KEY (run_id)
);
