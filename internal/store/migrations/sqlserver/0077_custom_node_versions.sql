CREATE TABLE custom_node_versions (
    node_id NVARCHAR(64) COLLATE Latin1_General_100_BIN2 NOT NULL,
    version_no BIGINT NOT NULL,
    node_type NVARCHAR(255) NOT NULL,
    summary NVARCHAR(MAX) NOT NULL,
    config_json NVARCHAR(MAX) NOT NULL,
    created_at NVARCHAR(40) NOT NULL,
    PRIMARY KEY NONCLUSTERED (node_id, version_no)
);

INSERT INTO custom_node_versions (node_id, version_no, node_type, summary, config_json, created_at)
SELECT id, 1, node_type, summary, config_json, updated_at FROM custom_nodes;
