package retention

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

type CleanupResource struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

type CleanupResult struct {
	ID        string            `json:"id"`
	Deleted   bool              `json:"deleted"`
	BlockedBy string            `json:"blockedBy,omitempty"`
	Resources []CleanupResource `json:"resources"`
}

func (s *Service) Cleanup(ctx context.Context, ids []string) ([]CleanupResult, error) {
	if len(ids) == 0 || len(ids) > 100 {
		return nil, ErrInvalidCleanupSelection
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || len(id) > 128 || seen[id] {
			return nil, ErrInvalidCleanupSelection
		}
		seen[id] = true
	}
	if err := tenancy.RequireInstanceAdministrator(ctx, s.db); err != nil {
		return nil, err
	}
	results := make([]CleanupResult, 0, len(ids))
	for _, id := range ids {
		result, err := s.cleanupRun(ctx, id)
		if err != nil {
			return results, err
		}
		results = append(results, result)
	}
	return results, nil
}

func (s *Service) cleanupRun(ctx context.Context, id string) (CleanupResult, error) {
	result := CleanupResult{ID: id, Resources: []CleanupResource{}}
	err := configstate.WithWriteTxContext(ctx, s.db, func(txctx context.Context, q configstate.DBTX) error {
		if err := configstate.CheckMaintenanceAdmission(txctx, q); err != nil {
			return err
		}
		if err := tenancy.LockAuthorization(txctx, s.db); err != nil {
			return err
		}
		if err := tenancy.RequireInstanceAdministrator(txctx, s.db); err != nil {
			return err
		}
		if err := configstate.LockEpochs(txctx, q, s.db, configstate.EpochPolicy, configstate.EpochSecrets, configstate.EpochExecutor); err != nil {
			return err
		}
		var projectID, status string
		err := q.QueryRowContext(txctx, "SELECT project_id,status FROM pipeline_runs WHERE id=?", id).Scan(&projectID, &status)
		if errors.Is(err, sql.ErrNoRows) {
			var raw string
			err = q.QueryRowContext(txctx, "SELECT result_json FROM retention_manual_results WHERE run_id=?", id).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				result.BlockedBy = "run_missing"
				return nil
			}
			if err != nil {
				return err
			}
			return json.Unmarshal([]byte(raw), &result)
		}
		if err != nil {
			return err
		}
		if _, err := configstate.LockProject(txctx, q, s.db, projectID); err != nil {
			return err
		}
		result.BlockedBy, err = manualCleanupBlocker(txctx, q, id, status)
		if err != nil || result.BlockedBy != "" {
			return err
		}
		// CAS publication precedes run_artifacts. Keep live producers and
		// deployment readers outside this write-fenced deletion window.
		var active int
		err = q.QueryRowContext(txctx, `SELECT
			(SELECT COUNT(*) FROM project_activity WHERE released_at IS NULL)+
			(SELECT COUNT(*) FROM pipeline_runs WHERE status IN ('queued','running','waiting_action','waiting_approval'))`).Scan(&active)
		if err != nil {
			return err
		}
		if active != 0 {
			result.BlockedBy = "instance_busy"
			return nil
		}
		resourceCtx, cancel := context.WithTimeout(txctx, 20*time.Second)
		defer cancel()
		result.Resources, err = s.cleanupResources(resourceCtx, q, id, true)
		if err != nil {
			return err
		}
		for _, resource := range result.Resources {
			if resource.State == "retry" {
				result.BlockedBy = "cleanup_incomplete"
				return nil
			}
		}
		n, err := deleteRunRows(txctx, q, id)
		if err != nil || n == 0 {
			return err
		}
		result.Deleted = true
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		_, err = q.ExecContext(txctx, "INSERT INTO retention_manual_results(run_id,result_json) VALUES(?,?)", id, string(raw))
		return err
	})
	return result, err
}

func manualCleanupBlocker(ctx context.Context, q configstate.DBTX, id, status string) (string, error) {
	reason, err := cleanupRecordBlocker(ctx, q, id, status)
	if err != nil || reason != "" {
		return reason, err
	}
	var current int
	err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM deploy_targets d JOIN pipeline_runs r ON r.id=d.run_id
		WHERE d.run_id=? AND d.status='success' AND NOT EXISTS (
		 SELECT 1 FROM deploy_targets newer JOIN pipeline_runs nr ON nr.id=newer.run_id
		 WHERE newer.status='success' AND newer.server_id=d.server_id AND nr.project_id=r.project_id
		   AND nr.resolved_environment=r.resolved_environment AND newer.finished_at>d.finished_at
		)`, id).Scan(&current)
	if current > 0 {
		return "current_deployment", err
	}
	return "", err
}

func (s *Service) cleanupResources(ctx context.Context, q configstate.DBTX, id string, apply bool) ([]CleanupResource, error) {
	resources := []CleanupResource{}
	if s.runtimeCleanup != nil {
		out, err := s.runtimeCleanup(ctx, q, id, apply)
		if err != nil {
			return resources, err
		}
		resources = append(resources, out...)
	}
	column := store.Identifier(store.DialectOf(s.db), "reference")
	rows, err := q.QueryContext(ctx, "SELECT type,name,"+column+",size_bytes,metadata_json FROM run_artifacts WHERE run_id=? ORDER BY id", id)
	if err != nil {
		return resources, err
	}
	type artifact struct {
		kind, name, ref, metadata string
		size                      int64
	}
	var artifacts []artifact
	for rows.Next() {
		var a artifact
		if err = rows.Scan(&a.kind, &a.name, &a.ref, &a.size, &a.metadata); err != nil {
			rows.Close()
			return resources, err
		}
		artifacts = append(artifacts, a)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return resources, err
	}
	removed := map[string]bool{}
	for _, a := range artifacts {
		if a.kind == "image" {
			continue
		}
		entry := CleanupResource{Kind: a.kind, Name: a.name, State: "retained", Reason: "unverified"}
		var meta struct {
			Stored bool `json:"stored"`
		}
		if json.Unmarshal([]byte(a.metadata), &meta) == nil && meta.Stored &&
			len(a.ref) == 64 && strings.Trim(a.ref, "0123456789abcdef") == "" && a.size >= 0 && s.artifacts != nil {
			var count int
			if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM run_artifacts WHERE "+column+"=? AND run_id<>?", a.ref, id).Scan(&count); err != nil {
				return resources, err
			}
			if count > 0 {
				entry.Reason = "shared"
			} else {
				entry.State, entry.Reason = "eligible", ""
				if apply {
					entry.State = "removed"
					if !removed[a.ref] {
						if err := s.artifacts.RemoveUnreferenced(a.ref, a.size); err != nil {
							entry.State, entry.Reason = "retry", "resource_unavailable"
						} else {
							removed[a.ref] = true
						}
					}
				}
			}
		}
		resources = append(resources, entry)
	}
	return resources, nil
}
