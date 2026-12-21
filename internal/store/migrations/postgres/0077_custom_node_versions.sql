CREATE TABLE IF NOT EXISTS custom_node_versions (
    node_id TEXT COLLATE "C" NOT NULL,
    version_no BIGINT NOT NULL,
    node_type TEXT NOT NULL,
    summary TEXT NOT NULL,
    config_json TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (node_id, version_no)
);

INSERT INTO custom_node_versions (node_id, version_no, node_type, summary, config_json, created_at)
SELECT id, 1, node_type, summary, config_json, updated_at FROM custom_nodes;
