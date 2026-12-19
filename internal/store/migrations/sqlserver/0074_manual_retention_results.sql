CREATE TABLE retention_manual_results (
 run_id NVARCHAR(128) COLLATE Latin1_General_100_BIN2 NOT NULL,
 result_json NVARCHAR(MAX) NOT NULL,
 PRIMARY KEY NONCLUSTERED (run_id)
);
