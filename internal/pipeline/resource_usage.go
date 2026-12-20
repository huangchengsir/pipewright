package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

var ErrUsageResourceNotFound = errors.New("resource usage: resource not found")

type ResourceUsage struct {
	ProjectID   string `json:"projectId,omitempty"`
	ProjectName string `json:"projectName,omitempty"`
	Location    string `json:"location"`
	Label       string `json:"label,omitempty"`
	Environment string `json:"environment,omitempty"`
	ServerID    string `json:"serverId,omitempty"`
	Version     int64  `json:"version,omitempty"`
}

type ResourceUsagePage struct {
	Items      []ResourceUsage `json:"items"`
	Total      int             `json:"total"`
	Incomplete bool            `json:"incomplete"`
}

type usageKind struct {
	table  string
	action string
}

func usageResourceKind(kind string) (usageKind, bool) {
	switch kind {
	case "credential":
		return usageKind{"credentials", "credential.metadata"}, true
	case "server":
		return usageKind{"servers", "server.inspect"}, true
	case "variable_group":
		return usageKind{"variable_groups", "variable_group.read"}, true
	case "custom_node":
		return usageKind{"custom_nodes", "custom_node.read"}, true
	default:
		return usageKind{}, false
	}
}

// ListResourceUsage traverses only current stored configuration. Resource and
// source authorization come before matching, counts and page construction.
func ListResourceUsage(ctx context.Context, db *sql.DB, kind, id, query string, offset, size int) (result ResourceUsagePage, err error) {
	result.Items = []ResourceUsage{}
	resource, ok := usageResourceKind(kind)
	if !ok || strings.TrimSpace(id) == "" {
		return result, ErrUsageResourceNotFound
	}
	if offset < 0 || size < 1 || size > 100 {
		return result, fmt.Errorf("resource usage: invalid pagination")
	}
	query = strings.ToLower(strings.TrimSpace(query))
	add := func(row ResourceUsage) {
		if query != "" && !strings.Contains(strings.ToLower(strings.Join([]string{row.ProjectName, row.Label, row.Environment}, " ")), query) {
			return
		}
		if result.Total >= offset && len(result.Items) < size {
			result.Items = append(result.Items, row)
		}
		result.Total++
	}
	err = configstate.WithReadTxContext(ctx, db, func(ctx context.Context, q configstate.DBTX) error {
		if e := tenancy.Check(ctx, db, resource.action, kind, id); e != nil {
			return e
		}
		var found int
		if e := q.QueryRowContext(ctx, "SELECT 1 FROM "+resource.table+" WHERE id=?", id).Scan(&found); errors.Is(e, sql.ErrNoRows) {
			return ErrUsageResourceNotFound
		} else if e != nil {
			return e
		}
		if e := scanProjectUsage(ctx, db, q, kind, id, add, func() { result.Incomplete = true }); e != nil {
			return e
		}
		if kind == "credential" {
			return scanServerCredentialUsage(ctx, db, q, id, add)
		}
		return nil
	})
	return result, err
}

type projectUsageSource struct {
	id, name                     string
	repoCredential               sql.NullString
	spec, build, envs, steps     sql.NullString
	branchMappings, runnerServer sql.NullString
}

func scanProjectUsage(ctx context.Context, db *sql.DB, q configstate.DBTX, kind, id string, add func(ResourceUsage), unreadable func()) error {
	project, err := tenancy.QueryPredicate(ctx, db, "project.read", "p.id")
	if err != nil {
		return err
	}
	config, err := tenancy.QueryPredicate(ctx, db, "pipeline.read", "p.id")
	if err != nil {
		return err
	}
	// Each joined table reuses the same project-pipeline reader predicate.
	// A project-only reader can still find its repository credential usage.
	statement := `SELECT p.id,p.name,p.credential_id,c.spec_json,s.build_json,s.environments_json,s.steps_json,t.branch_mappings_json,r.runner_server_id
		FROM projects p
		LEFT JOIN pipeline_configs c ON c.project_id=p.id AND (` + config.SQL + `)
		LEFT JOIN pipeline_settings s ON s.project_id=p.id AND (` + config.SQL + `)
		LEFT JOIN pipeline_triggers t ON t.project_id=p.id AND (` + config.SQL + `)
		LEFT JOIN project_runners r ON r.project_id=p.id AND (` + config.SQL + `)
		WHERE (` + project.SQL + `)`
	orderPage := ` ORDER BY p.id` + store.Limit(store.DialectOf(db), "32")
	params := make([]any, 0, len(config.Args)*4+len(project.Args)+1)
	for range 4 {
		params = append(params, config.Args...)
	}
	params = append(params, project.Args...)
	cursor := ""
	for {
		pageSQL := statement
		pageArgs := params
		if cursor != "" {
			pageSQL += ` AND p.id>?`
			pageArgs = append(params, cursor)
		}
		rows, e := q.QueryContext(ctx, pageSQL+orderPage, pageArgs...)
		if e != nil {
			return e
		}
		batch := make([]projectUsageSource, 0, 32)
		for rows.Next() {
			var item projectUsageSource
			if e = rows.Scan(&item.id, &item.name, &item.repoCredential, &item.spec, &item.build, &item.envs, &item.steps, &item.branchMappings, &item.runnerServer); e != nil {
				rows.Close()
				return e
			}
			batch = append(batch, item)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		for _, item := range batch {
			if e = scanOneProjectUsage(ctx, db, item, kind, id, add, unreadable); e != nil {
				return e
			}
			cursor = item.id
		}
		if len(batch) < 32 {
			return nil
		}
	}
}

type usageSpec struct {
	Stages []struct {
		Name string
		Jobs []struct {
			Name         string
			Config       map[string]any
			ReusableNode *struct {
				NodeID  string
				Version int64
			}
		}
		Post     []map[string]any
		Services []map[string]any
	}
}

func scanOneProjectUsage(ctx context.Context, db *sql.DB, item projectUsageSource, kind, id string, add func(ResourceUsage), unreadable func()) error {
	emit := func(location, label, environment string, version int64) {
		add(ResourceUsage{ProjectID: item.id, ProjectName: item.name, Location: location, Label: label, Environment: environment, Version: version})
	}
	if kind == "credential" && item.repoCredential.Valid && item.repoCredential.String == id {
		emit("repository", "", "", 0)
	}
	var spec usageSpec
	var build BuildConfig
	var envs []Environment
	var steps []PipelineStep
	if kind != "variable_group" && !decodeStoredUsage(item.spec, &spec) {
		unreadable()
		spec = usageSpec{}
	}
	if kind == "variable_group" || kind == "credential" {
		if !decodeStoredUsage(item.build, &build) {
			unreadable()
			build = BuildConfig{}
		}
	}
	if kind != "custom_node" && !decodeStoredUsage(item.envs, &envs) {
		unreadable()
		envs = nil
	}
	if kind == "credential" && !decodeStoredUsage(item.steps, &steps) {
		unreadable()
		steps = nil
	}
	for _, stage := range spec.Stages {
		for _, job := range stage.Jobs {
			if kind == "custom_node" {
				if job.ReusableNode != nil && job.ReusableNode.NodeID == id && job.ReusableNode.Version > 0 {
					emit("node", stage.Name+" / "+job.Name, "", job.ReusableNode.Version)
				}
			} else if matchesConfigUsage(job.Config, kind, id) {
				emit("node", stage.Name+" / "+job.Name, "", 0)
			}
		}
		for _, config := range append(stage.Post, stage.Services...) {
			if matchesConfigUsage(config, kind, id) {
				emit("stage", stage.Name, "", 0)
				break
			}
		}
	}
	if matchesVariableUsage(build.Vars, kind, id) {
		emit("build", "", "", 0)
	}
	for _, step := range steps {
		if matchesVariableUsage(step.Env, kind, id) {
			emit("step", step.Name, "", 0)
		}
	}
	for _, env := range envs {
		matches := matchesVariableUsage(env.EnvVars, kind, id) ||
			kind == "credential" && env.ImageRegistry.CredentialID == id ||
			kind == "server" && slices.Contains(env.TargetServerIDs, id)
		if !matches {
			continue
		}
		e := tenancy.CheckEnvironmentName(ctx, db, "environment.read", item.id, env.Name)
		if errors.Is(e, tenancy.ErrForbidden) {
			continue
		}
		if e != nil {
			return e
		}
		emit("environment", "", env.Name, 0)
	}
	if kind == "server" {
		if item.runnerServer.Valid && item.runnerServer.String == id {
			emit("runner", "", "", 0)
		}
		var mappings []struct {
			Environment     string
			TargetServerIDs []string
		}
		if !decodeStoredUsage(item.branchMappings, &mappings) {
			unreadable()
			return nil
		}
		seen := map[string]bool{}
		for _, mapping := range mappings {
			if seen[mapping.Environment] || !slices.Contains(mapping.TargetServerIDs, id) {
				continue
			}
			seen[mapping.Environment] = true
			if mapping.Environment != "" {
				e := tenancy.CheckEnvironmentName(ctx, db, "environment.read", item.id, mapping.Environment)
				if errors.Is(e, tenancy.ErrForbidden) {
					continue
				}
				if e != nil {
					return e
				}
			}
			emit("trigger", "", mapping.Environment, 0)
		}
	}
	return nil
}

func decodeStoredUsage(raw sql.NullString, dst any) bool {
	return !raw.Valid || strings.TrimSpace(raw.String) == "" || json.Unmarshal([]byte(raw.String), dst) == nil
}

func matchesVariableUsage(vars []BuildVar, kind, id string) bool {
	return slices.ContainsFunc(vars, func(v BuildVar) bool {
		return kind == "credential" && v.Secret && v.CredentialID == id ||
			kind == "variable_group" && v.SourceGroupID == id
	})
}

func matchesConfigUsage(node any, kind, id string) bool {
	switch fields := node.(type) {
	case map[string]any:
		for key, value := range fields {
			if text, ok := value.(string); ok {
				switch key {
				case "credentialId", "registryCredentialId", "gitCredentialId":
					if kind == "credential" && text == id {
						return true
					}
				case "serverId", "runnerServerId":
					if kind == "server" && text == id {
						return true
					}
				case "executor":
					var nested map[string]any
					if json.Unmarshal([]byte(text), &nested) == nil && matchesConfigUsage(nested, kind, id) {
						return true
					}
				}
			}
			if kind == "server" && (key == "targetServerIds" || key == "serverIds") {
				if ids, ok := value.([]any); ok && slices.Contains(ids, any(id)) {
					return true
				}
			}
			if matchesConfigUsage(value, kind, id) {
				return true
			}
		}
	case []any:
		for _, child := range fields {
			if matchesConfigUsage(child, kind, id) {
				return true
			}
		}
	}
	return false
}

func scanServerCredentialUsage(ctx context.Context, db *sql.DB, q configstate.DBTX, id string, add func(ResourceUsage)) error {
	allowed, err := tenancy.QueryPredicate(ctx, db, "server.inspect", "sr.id")
	if err != nil {
		return err
	}
	rows, err := q.QueryContext(ctx, `SELECT sr.id,sr.name FROM servers sr WHERE sr.credential_id=? AND (`+allowed.SQL+`) ORDER BY sr.id`, append([]any{id}, allowed.Args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		item := ResourceUsage{Location: "server"}
		if err = rows.Scan(&item.ServerID, &item.Label); err != nil {
			return err
		}
		add(item)
	}
	return rows.Err()
}
