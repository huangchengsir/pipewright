package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

// ReusableNodeSource identifies the immutable definition used to create this
// job snapshot. Workers always execute the job's stored Config.
type ReusableNodeSource struct {
	NodeID  string `json:"nodeId" yaml:"nodeId"`
	Version int64  `json:"version" yaml:"version"`
}

func (src *ReusableNodeSource) Validate() error {
	if src == nil {
		return nil
	}
	id, err := uuid.Parse(src.NodeID)
	if err != nil || id.String() != src.NodeID || src.Version <= 0 {
		return fmt.Errorf("%w: invalid reusable node source", ErrInvalidJob)
	}
	return nil
}

// ValidateReusableNodes is for persisting a configuration or creating an
// explicit rollout candidate. It never loads or replaces execution values.
func ValidateReusableNodes(ctx context.Context, db *sql.DB, spec Spec) error {
	for _, stage := range spec.Stages {
		for _, job := range stage.Jobs {
			src := job.ReusableNode
			if src == nil {
				continue
			}
			if err := src.Validate(); err != nil {
				return err
			}
			if err := tenancy.Check(ctx, db, "custom_node.read", "custom_node", src.NodeID); err != nil {
				return err
			}
			var kind string
			err := configstate.Queryer(ctx, db).QueryRowContext(ctx,
				"SELECT v.node_type FROM custom_node_versions v JOIN custom_nodes n ON n.id=v.node_id WHERE v.node_id=? AND v.version_no=?",
				src.NodeID, src.Version).Scan(&kind)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && kind != job.Type) {
				return fmt.Errorf("%w: reusable node version unavailable", ErrInvalidJob)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}
