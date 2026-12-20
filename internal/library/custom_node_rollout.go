package library

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/pipeline"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

var ErrRolloutConflict = errors.New("library: reusable node rollout has conflicts")
var ErrUnsafeTrialGraph = errors.New("library: reusable node trial is limited to local build and test jobs")
var ErrTrialBranchCoverage = errors.New("library: reusable node trial branch excludes required jobs")
var ErrTrialMissingDefaults = errors.New("library: reusable node trial requires saved parameter defaults")

type RolloutJob struct {
	JobID          string   `json:"jobId"`
	JobName        string   `json:"jobName"`
	CurrentVersion int64    `json:"currentVersion"`
	Changed        []string `json:"changed"`
	Kept           []string `json:"kept"`
	Conflicts      []string `json:"conflicts"`
}

type RolloutProject struct {
	ProjectID   string       `json:"projectId"`
	ProjectName string       `json:"projectName"`
	Revision    int64        `json:"revision"`
	CanApply    bool         `json:"canApply"`
	Jobs        []RolloutJob `json:"jobs"`
}

type CustomNodeRollout struct {
	db        *sql.DB
	pipelines pipeline.Service
	nodes     CustomNodeVersions
}

func NewCustomNodeRollout(db *sql.DB, pipelines pipeline.Service, nodes CustomNodeService) *CustomNodeRollout {
	versions, _ := nodes.(CustomNodeVersions)
	return &CustomNodeRollout{db: db, pipelines: pipelines, nodes: versions}
}

// List returns only consumers whose saved pipeline and project can be viewed.
// The cursor refers to the last candidate project read, independent of filters.
func (s *CustomNodeRollout) List(ctx context.Context, nodeID string, version int64, after string) ([]RolloutProject, string, error) {
	result := make([]RolloutProject, 0)
	next := ""
	if s == nil || s.nodes == nil {
		return nil, "", configstate.ErrInvalid
	}
	target, err := s.nodes.GetVersion(ctx, nodeID, version)
	if err != nil {
		return nil, "", err
	}
	readPipeline, err := tenancy.QueryPredicate(ctx, s.db, "pipeline.read", "p.id")
	if err != nil {
		return nil, "", err
	}
	readProject, err := tenancy.QueryPredicate(ctx, s.db, "project.read", "p.id")
	if err != nil {
		return nil, "", err
	}

	const pageSize = 32
	dialect := store.DialectOf(s.db)
	args := []any{after}
	hint := ""
	if dialect != store.DM {
		hint = " AND cfg.spec_json LIKE ?"
		args = append(args, "%\""+nodeID+"\"%")
	}
	args = append(args, readPipeline.Args...)
	args = append(args, readProject.Args...)
	q := configstate.Queryer(ctx, s.db)
	rows, err := q.QueryContext(ctx, `SELECT p.id,p.name FROM projects p JOIN pipeline_configs cfg ON cfg.project_id=p.id
		WHERE p.id>?`+hint+` AND (`+readPipeline.SQL+`) AND (`+readProject.SQL+`) ORDER BY p.id`+
		store.Limit(dialect, strconv.Itoa(pageSize+1)), args...)
	if err != nil {
		return nil, "", err
	}
	type name struct{ id, label string }
	var found []name
	for rows.Next() {
		var item name
		if err := rows.Scan(&item.id, &item.label); err != nil {
			rows.Close()
			return nil, "", err
		}
		found = append(found, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, "", err
	}
	if len(found) > pageSize {
		found = found[:pageSize]
		next = found[len(found)-1].id
	}
	for _, item := range found {
		project, _, err := s.candidate(ctx, item.id, nodeID, target, false)
		if errors.Is(err, configstate.ErrNotFound) || errors.Is(err, tenancy.ErrForbidden) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		if len(project.Jobs) > 0 {
			project.ProjectName = item.label
			result = append(result, project)
		}
	}
	return result, next, nil
}

// Candidate freezes the current graph plus the proposed node changes at the
// caller's confirmed revision. This can be passed to the sealed trial compiler.
func (s *CustomNodeRollout) Candidate(ctx context.Context, projectID, nodeID string, version, revision int64) (pipeline.Spec, error) {
	spec, _, err := s.TrialSpec(ctx, projectID, nodeID, version, revision)
	return spec, err
}

func (s *CustomNodeRollout) TrialSpec(ctx context.Context, projectID, nodeID string, version, revision int64) (pipeline.Spec, []string, error) {
	if s == nil || s.nodes == nil || revision <= 0 {
		return pipeline.Spec{}, nil, configstate.ErrInvalid
	}
	target, err := s.nodes.GetVersion(ctx, nodeID, version)
	if err != nil {
		return pipeline.Spec{}, nil, err
	}
	plan, spec, err := s.candidate(ctx, projectID, nodeID, target, true)
	if err != nil {
		return pipeline.Spec{}, nil, err
	}
	if plan.Revision != revision {
		return pipeline.Spec{}, nil, configstate.ErrConflict
	}
	if !plan.CanApply {
		return pipeline.Spec{}, nil, ErrRolloutConflict
	}
	ids := make([]string, 0, len(plan.Jobs))
	for _, job := range plan.Jobs {
		ids = append(ids, job.JobID)
	}
	return spec, ids, nil
}

func (s *CustomNodeRollout) candidate(ctx context.Context, projectID, nodeID string, target CustomNodeVersion, strict bool) (project RolloutProject, spec pipeline.Spec, resultErr error) {
	// Candidate is read again against the user's expected revision before either
	// an apply operation or a frozen run can commit.
	resultErr = configstate.WithReadTxContext(ctx, s.db, func(read context.Context, q configstate.DBTX) error {
		project.ProjectID = projectID
		project.Jobs = make([]RolloutJob, 0)
		if err := tenancy.Check(read, s.db, "project.read", "project", projectID); err != nil {
			return err
		}
		cfg, err := pipeline.LoadExisting(read, s.db, projectID)
		if err != nil {
			return err
		}
		if cfg == nil {
			return configstate.ErrNotFound
		}
		project.Revision, err = configstate.ReadRevision(read, q, projectID)
		if err != nil {
			return err
		}
		access := tenancy.Check(read, s.db, "pipeline.edit", "project", projectID)
		if strict && access != nil {
			return access
		}
		project.CanApply = access == nil
		versions := map[int64]CustomNodeVersion{}
		spec = cfg.Spec
		for i := range spec.Stages {
			for j := range spec.Stages[i].Jobs {
				job := &spec.Stages[i].Jobs[j]
				src := job.ReusableNode
				if src == nil || src.NodeID != nodeID || src.Version == target.Version {
					continue
				}
				old, found := versions[src.Version]
				if !found {
					old, err = loadCustomNodeVersion(read, s.db, nodeID, src.Version)
					if err != nil {
						return err
					}
					versions[src.Version] = old
				}
				change, replacement := mergeReusableJob(*job, old, target)
				project.Jobs = append(project.Jobs, change)
				project.CanApply = project.CanApply && len(change.Conflicts) == 0
				if len(change.Conflicts) == 0 {
					*job = replacement
				}
			}
		}
		project.CanApply = project.CanApply && len(project.Jobs) > 0
		if strict && project.CanApply {
			if err := pipeline.AuthorizeReusableReferences(read, s.db, spec); err != nil {
				return err
			}
			if err := pipeline.ValidateReusableNodes(read, s.db, spec); err != nil {
				return err
			}
		}
		return nil
	})
	return
}

func (s *CustomNodeRollout) Apply(ctx context.Context, projectID, nodeID string, version, revision int64) error {
	spec, err := s.Candidate(ctx, projectID, nodeID, version, revision)
	if err != nil {
		return err
	}
	_, err = s.pipelines.Save(configstate.WithMutation(ctx, &revision, true, nil), projectID, spec)
	return err
}

func mergeReusableJob(job pipeline.Job, base, next CustomNodeVersion) (RolloutJob, pipeline.Job) {
	plan := RolloutJob{JobID: job.ID, JobName: job.Name, CurrentVersion: base.Version, Changed: []string{}, Kept: []string{}, Conflicts: []string{}}
	result := job
	result.Config = maps.Clone(job.Config)
	if result.Config == nil {
		result.Config = map[string]any{}
	}
	if base.NodeType != next.NodeType {
		// A different job implementation can invalidate the meaning of local
		// fields. Ask for an explicit edit rather than carrying them across.
		plan.Conflicts = append(plan.Conflicts, "type")
	}
	merge := func(key string, original, current, target reusableSlot, apply func()) {
		switch {
		case original.equalsCurrent(current):
			if !target.equals(original) && !target.equals(current) {
				plan.Changed = append(plan.Changed, key)
				apply()
			}
		case target.equals(original):
			plan.Kept = append(plan.Kept, key)
		case target.equalsCurrent(current):
			plan.Kept = append(plan.Kept, key)
		default:
			plan.Conflicts = append(plan.Conflicts, key)
		}
	}
	merge("summary", reusableSlot{base.Summary, true}, reusableSlot{job.Summary, true}, reusableSlot{next.Summary, true}, func() { result.Summary = next.Summary })
	keys := map[string]struct{}{}
	for _, fields := range []map[string]any{base.Config, job.Config, next.Config} {
		for key := range fields {
			keys[key] = struct{}{}
		}
	}
	sorted := make([]string, 0, len(keys))
	for key := range keys {
		sorted = append(sorted, key)
	}
	sort.Strings(sorted)
	for _, key := range sorted {
		get := func(values map[string]any) reusableSlot {
			value, present := values[key]
			return reusableSlot{value, present}
		}
		want := get(next.Config)
		merge(fmt.Sprintf("config.%s", key), get(base.Config), get(job.Config), want, func() {
			if want.present {
				result.Config[key] = want.value
			} else {
				delete(result.Config, key)
			}
		})
	}
	if len(plan.Conflicts) == 0 {
		source := *job.ReusableNode
		source.Version = next.Version
		result.ReusableNode = &source
	}
	return plan, result
}

type reusableSlot struct {
	value   any
	present bool
}

func (s reusableSlot) equals(other reusableSlot) bool {
	if s.present != other.present {
		return false
	}
	if !s.present {
		return true
	}
	first, e1 := json.Marshal(s.value)
	second, e2 := json.Marshal(other.value)
	return e1 == nil && e2 == nil && bytes.Equal(first, second)
}

// The canvas encodes structured editor fields as JSON strings. Match a
// structured version field against that representation without conflating
// scalar strings, numbers, booleans or null.
func (s reusableSlot) equalsCurrent(current reusableSlot) bool {
	if s.equals(current) {
		return true
	}
	if !s.present || !current.present {
		return false
	}
	switch s.value.(type) {
	case map[string]any, []any:
		text, ok := current.value.(string)
		if !ok {
			return false
		}
		encoded, err := json.Marshal(s.value)
		return err == nil && string(encoded) == text
	default:
		return false
	}
}
