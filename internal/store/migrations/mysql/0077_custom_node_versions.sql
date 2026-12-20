CREATE TABLE IF NOT EXISTS custom_node_versions (
    node_id VARCHAR(64) NOT NULL,
    version_no BIGINT NOT NULL,
    node_type VARCHAR(255) NOT NULL,
    summary LONGTEXT NOT NULL,
    config_json LONGTEXT NOT NULL,
    created_at VARCHAR(40) NOT NULL,
    PRIMARY KEY (node_id, version_no)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

INSERT INTO custom_node_versions (node_id, version_no, node_type, summary, config_json, created_at)
SELECT id, 1, node_type, summary, config_json, updated_at FROM custom_nodes;
