package store

import (
	"database/sql"
	"io/fs"
	"testing"
)

func TestDailyWorkflowUpgradeKeepsLegacyRecords(t *testing.T) {
	s := uninitializedUpgradeStore(t, SQLite)
	if _, err := s.DB.Exec(s.schemaMigrationsDDL()); err != nil {
		t.Fatal(err)
	}
	fsys, glob := s.migrationFS()
	entries, err := fs.Glob(fsys, glob)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		version := migrationVersion(entry)
		if version >= "0075_" {
			break
		}
		body, err := fs.ReadFile(fsys, entry)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.applyMigration(version, string(body)); err != nil {
			t.Fatal(err)
		}
	}
	const stamp = "2026-12-18T04:02:00Z"
	const oldSpec = `{"stages":[{"id":"build","name":"Build","kind":"build","jobs":[{"id":"java","name":"Java","type":"script","config":{"commands":["mvn verify"]}}]}]}`
	const oldDefs = `[{"key":"CI","type":"boolean","defaultValue":"true"}]`
	const oldNode = `{"commands":["mvn verify"]}`
	for _, seed := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO credentials(id,name,type,scope,ciphertext,masked_value,created_at,updated_at) VALUES('old-c','old','git_token','',X'00','m',?,?)`, []any{stamp, stamp}},
		{`INSERT INTO projects(id,name,repo_url,default_branch,credential_id,created_at,updated_at) VALUES('old-p','old','https://example.invalid/app','main','old-c',?,?)`, []any{stamp, stamp}},
		{`INSERT INTO pipeline_configs(project_id,spec_json,spec_yaml,status,created_at,updated_at) VALUES('old-p',?,'','draft',?,?)`, []any{oldSpec, stamp, stamp}},
		{`INSERT INTO pipeline_runs(id,project_id,status,created_at,started_at,finished_at) VALUES('old-r','old-p','success',?,?,?)`, []any{stamp, stamp, stamp}},
		{`INSERT INTO project_parameters(project_id,defs_json,created_at,updated_at) VALUES('old-p',?,?,?)`, []any{oldDefs, stamp, stamp}},
		{`INSERT INTO custom_nodes(id,name,description,node_type,summary,config_json,created_at,updated_at) VALUES('old-n','Java','','script','',?,?,?)`, []any{oldNode, stamp, stamp}},
	} {
		if _, err := s.DB.Exec(seed.query, seed.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.migrate(); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(); err != nil {
		t.Fatal("replay", err)
	}
	var spec, defs, versionConfig string
	var spans sql.NullString
	var version int64
	if err := s.DB.QueryRow(`SELECT spec_json FROM pipeline_configs WHERE project_id='old-p'`).Scan(&spec); err != nil || spec != oldSpec {
		t.Fatalf("legacy graph changed: %s %v", spec, err)
	}
	if err := s.DB.QueryRow(`SELECT defs_json FROM project_parameters WHERE project_id='old-p'`).Scan(&defs); err != nil || defs != oldDefs {
		t.Fatalf("legacy definitions changed: %s %v", defs, err)
	}
	if err := s.DB.QueryRow(`SELECT timing_spans_json FROM pipeline_runs WHERE id='old-r'`).Scan(&spans); err != nil || spans.Valid {
		t.Fatalf("legacy run acquired timings: %#v %v", spans, err)
	}
	if err := s.DB.QueryRow(`SELECT version_no,config_json FROM custom_node_versions WHERE node_id='old-n'`).Scan(&version, &versionConfig); err != nil || version != 1 || versionConfig != oldNode {
		t.Fatalf("initial version: %d %s %v", version, versionConfig, err)
	}
	var count int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM custom_node_versions WHERE node_id='old-n'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("migration replay created extra versions: %d %v", count, err)
	}
}
