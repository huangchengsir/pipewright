package retention

import (
	"context"
	"errors"
	"time"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/productrelease"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

var ErrInvalidCleanupSelection = errors.New("retention: choose a run or a cutoff")

type CleanupPreviewRun struct {
	ID              string            `json:"id"`
	ProjectID       string            `json:"projectId"`
	Status          string            `json:"status"`
	CreatedAt       string            `json:"createdAt"`
	ArtifactRecords int               `json:"artifactRecords"`
	RecordEligible  bool              `json:"recordEligible"`
	RecordBlockedBy string            `json:"recordBlockedBy,omitempty"`
	Resources       []CleanupResource `json:"resources,omitempty"`
}

type CleanupPreview struct {
	Runs      []CleanupPreviewRun `json:"runs"`
	Truncated bool                `json:"truncated"`
}

// PreviewCleanup reports which records pass the database retention guards.
// It does not promise that an artifact, image or instance can be removed:
// those resources require identification and independent ownership checks.
func (s *Service) PreviewCleanup(ctx context.Context, runID string, before time.Time) (CleanupPreview, error) {
	if (runID == "") == before.IsZero() {
		return CleanupPreview{}, ErrInvalidCleanupSelection
	}
	if err := tenancy.RequireInstanceAdministrator(ctx, s.db); err != nil {
		return CleanupPreview{}, err
	}
	result := CleanupPreview{Runs: []CleanupPreviewRun{}}
	err := configstate.WithReadTxContext(ctx, s.db, func(txctx context.Context, q configstate.DBTX) error {
		if err := tenancy.RequireInstanceAdministrator(txctx, s.db); err != nil {
			return err
		}
		if err := s.collectCleanupPreview(txctx, q, runID, before, &result); err != nil {
			return err
		}
		for index := range result.Runs {
			item := &result.Runs[index]
			blocker, err := manualCleanupBlocker(txctx, q, item.ID, item.Status)
			if err != nil {
				return err
			}
			item.RecordBlockedBy = blocker
			item.RecordEligible = blocker == ""
			if item.RecordEligible {
				item.Resources, err = s.cleanupResources(txctx, q, item.ID, false)
				if err != nil {
					return err
				}
			}
		}
		return nil
	})
	return result, err
}

func (s *Service) collectCleanupPreview(ctx context.Context, q configstate.DBTX, runID string, before time.Time, result *CleanupPreview) error {
	const pageSize = 100
	filter, argument := "r.id=?", runID
	if runID == "" {
		filter, argument = "r.created_at<?", before.UTC().Format(time.RFC3339)
	}
	rows, err := q.QueryContext(ctx, `SELECT r.id,r.project_id,r.status,r.created_at,
		 (SELECT COUNT(*) FROM run_artifacts WHERE run_id=r.id)
		 FROM pipeline_runs r WHERE `+filter+` ORDER BY r.created_at,r.id`+
		store.Limit(store.DialectOf(s.db), "101"), argument)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if len(result.Runs) == pageSize {
			result.Truncated = true
			break
		}
		var item CleanupPreviewRun
		if err := rows.Scan(&item.ID, &item.ProjectID, &item.Status, &item.CreatedAt, &item.ArtifactRecords); err != nil {
			return err
		}
		result.Runs = append(result.Runs, item)
	}
	return rows.Err()
}

func cleanupRecordBlocker(ctx context.Context, q configstate.DBTX, id, status string) (string, error) {
	if status != "success" && status != "failed" {
		return "run_active", nil
	}
	held, err := productrelease.HoldsRun(ctx, q, id)
	if err != nil {
		return "", err
	}
	if held {
		return "release_reference", nil
	}
	holds, err := runCleanupHolds(ctx, q, id)
	if err != nil {
		return "", err
	}
	if holds > 0 {
		return "run_resource_hold", nil
	}
	return "", nil
}

func runCleanupHolds(ctx context.Context, q configstate.DBTX, id string) (int, error) {
	var holds int
	err := q.QueryRowContext(ctx, `SELECT
	 (SELECT COUNT(*) FROM project_activity WHERE run_id=? AND released_at IS NULL)+
	 (SELECT COUNT(*) FROM run_retry_refs WHERE producer_attempt_id=? AND owner_attempt_id<>? AND released_at IS NULL)+
	 (SELECT COUNT(*) FROM run_retry_nodes WHERE attempt_id=? AND status IN ('running','outcome_unknown'))+
	 (SELECT COUNT(*) FROM run_retry_dispatch WHERE attempt_id=? AND state IN ('pending','dispatching','accepted','running','outcome_unknown'))+
	 (SELECT COUNT(*) FROM run_retry_resources WHERE attempt_id=? AND state<>'drained')+
	 (SELECT COUNT(*) FROM run_retry_external_targets WHERE attempt_id=? AND state IN ('running','outcome_unknown'))+
	 (SELECT COUNT(*) FROM run_retry_lineages WHERE active_attempt_id=?)+
	 (SELECT COUNT(*) FROM k8s_operations o WHERE o.run_id=? AND
	   (o.owner_fenced=0 OR o.cleanup_state<>'verified' OR
	    (o.retired=0 AND o.business_state IN ('not_dispatched','submitted','outcome_unknown')) OR
	    EXISTS(SELECT 1 FROM k8s_workload_holds h WHERE h.operation_id=o.id) OR
	    EXISTS(SELECT 1 FROM k8s_runtime_leases l WHERE l.source_operation_id=o.id AND l.cleanup_state<>'verified')))
	 `, id, id, id, id, id, id, id, id, id).Scan(&holds)
	return holds, err
}
