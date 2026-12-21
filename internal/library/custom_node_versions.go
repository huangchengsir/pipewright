package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/pipeline"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

var (
	ErrCustomNodeVersionNotFound = errors.New("library: custom node version not found")
	ErrCustomNodeInUse           = errors.New("library: custom node is still in use")
)

type CustomNodeVersion struct {
	Version   int64          `json:"version"`
	NodeType  string         `json:"nodeType"`
	Summary   string         `json:"summary"`
	Config    map[string]any `json:"config,omitempty"`
	CreatedAt string         `json:"createdAt"`
}

type CustomNodeVersions interface {
	ListVersions(context.Context, string) ([]CustomNodeVersion, error)
	GetVersion(context.Context, string, int64) (CustomNodeVersion, error)
	PublishVersion(context.Context, string, int64, string) (CustomNodeVersion, error)
}

func insertCustomNodeVersion(ctx context.Context, db *sql.DB, id string, version int64, kind, summary, raw, at string) error {
	_, err := configstate.Queryer(ctx, db).ExecContext(ctx,
		`INSERT INTO custom_node_versions (node_id, version_no, node_type, summary, config_json, created_at) VALUES (?,?,?,?,?,?)`,
		id, version, kind, summary, raw, at)
	return err
}

func (s *customNodeService) ListVersions(ctx context.Context, id string) ([]CustomNodeVersion, error) {
	if _, err := s.Get(ctx, id); err != nil {
		return nil, err
	}
	rows, err := configstate.Queryer(ctx, s.db).QueryContext(ctx,
		`SELECT version_no,node_type,summary,created_at FROM custom_node_versions WHERE node_id=? ORDER BY version_no DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]CustomNodeVersion, 0)
	for rows.Next() {
		var v CustomNodeVersion
		if err := rows.Scan(&v.Version, &v.NodeType, &v.Summary, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *customNodeService) GetVersion(ctx context.Context, id string, version int64) (CustomNodeVersion, error) {
	if _, err := s.Get(ctx, id); err != nil {
		return CustomNodeVersion{}, err
	}
	return loadCustomNodeVersion(ctx, s.db, id, version)
}

func loadCustomNodeVersion(ctx context.Context, db *sql.DB, id string, version int64) (CustomNodeVersion, error) {
	var out CustomNodeVersion
	var raw string
	err := configstate.Queryer(ctx, db).QueryRowContext(ctx,
		`SELECT version_no,node_type,summary,config_json,created_at FROM custom_node_versions WHERE node_id=? AND version_no=?`, id, version).
		Scan(&out.Version, &out.NodeType, &out.Summary, &raw, &out.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrCustomNodeVersionNotFound
	}
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal([]byte(raw), &out.Config)
}

func (s *customNodeService) PublishVersion(ctx context.Context, id string, expected int64, expectedDraft string) (out CustomNodeVersion, err error) {
	err = mutate(ctx, s.db, func(c context.Context) error {
		if err := tenancy.Check(c, s.db, "custom_node.edit", "custom_node", id); err != nil {
			return err
		}
		node, err := s.Get(c, id)
		if err != nil {
			return err
		}
		if expected != node.LatestVersion || expected <= 0 || expected == math.MaxInt64 || expectedDraft == "" || draftStamp(node.UpdatedAt) != expectedDraft {
			return configstate.ErrConflict
		}
		if err := pipeline.AuthorizeReusableReferences(c, s.db, node.Config); err != nil {
			return err
		}
		raw, err := json.Marshal(node.Config)
		if err != nil {
			return err
		}
		at := time.Now().UTC().Format(time.RFC3339Nano)
		if err := insertCustomNodeVersion(c, s.db, id, expected+1, node.NodeType, node.Summary, string(raw), at); err != nil {
			return err
		}
		out = CustomNodeVersion{Version: expected + 1, NodeType: node.NodeType, Summary: node.Summary, CreatedAt: at}
		return nil
	})
	return
}

func draftStamp(at time.Time) string {
	return at.UTC().Format(time.RFC3339Nano)
}

// Deletion ascertains use without returning any hidden consumer metadata.
func customNodeInUse(ctx context.Context, db *sql.DB, id string) (bool, error) {
	rowID := strings.TrimSpace(id)
	query := "SELECT spec_json FROM pipeline_configs"
	var args []any
	if store.DialectOf(db) != store.DM {
		query += " WHERE spec_json LIKE ?"
		args = append(args, "%\""+rowID+"\"%")
	}
	rows, err := configstate.Queryer(ctx, db).QueryContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		var spec pipeline.Spec
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		if err := json.Unmarshal([]byte(raw), &spec); err != nil {
			return false, err
		}
		if hasReusableNode(spec, rowID) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func hasReusableNode(spec pipeline.Spec, id string) bool {
	for _, stage := range spec.Stages {
		for _, job := range stage.Jobs {
			if job.ReusableNode != nil && job.ReusableNode.NodeID == id {
				return true
			}
		}
	}
	return false
}
