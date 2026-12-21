CREATE TABLE IF NOT EXISTS custom_node_versions (
    node_id VARCHAR(64 CHAR) NOT NULL,
    version_no BIGINT NOT NULL,
    node_type VARCHAR(255 CHAR) NOT NULL,
    summary VARCHAR(2048 CHAR) NOT NULL,
    config_json CLOB NOT NULL,
    created_at VARCHAR(40 CHAR) NOT NULL,
    NOT CLUSTER PRIMARY KEY (node_id, version_no)
) STORAGE(USING LONG ROW);
-- pipewright:statement
INSERT INTO custom_node_versions (node_id, version_no, node_type, summary, config_json, created_at)
SELECT id, 1, node_type, summary, config_json, updated_at FROM custom_nodes;
