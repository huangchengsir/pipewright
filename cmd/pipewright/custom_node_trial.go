package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/huangchengsir/pipewright/internal/build"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/httpapi"
	"github.com/huangchengsir/pipewright/internal/library"
	"github.com/huangchengsir/pipewright/internal/pipeline"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/runretry"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

type reusableTrialCandidate struct {
	spec       pipeline.Spec
	nodeID     string
	version    int64
	revision   int64
	jobIDsJSON string
}

type reusableNodeTrialController struct {
	compiler *runAccessCompiler
	rollout  *library.CustomNodeRollout
	runs     run.Service
}

func (c reusableNodeTrialController) Environments(ctx context.Context, project string) ([]httpapi.ReusableTrialEnvironment, error) {
	if project == "" || len(project) > 128 {
		return nil, configstate.ErrInvalid
	}
	if err := run.AuthorizeManualStart(ctx, c.runs, project); err != nil {
		return nil, err
	}
	if err := tenancy.Check(ctx, c.compiler.db, "pipeline.edit", "project", project); err != nil {
		return nil, err
	}
	settings, err := pipeline.LoadExistingSettings(ctx, c.compiler.db, project)
	out := []httpapi.ReusableTrialEnvironment{}
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if settings == nil {
		return out, nil
	}
	for _, env := range settings.Environments {
		_, err := tenancy.ReusableTrialEnvironment(ctx, c.compiler.db, project, env.Name)
		if errors.Is(err, tenancy.ErrForbidden) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, httpapi.ReusableTrialEnvironment{ID: env.ID, Name: env.Name})
	}
	return out, nil
}

func (c reusableNodeTrialController) Start(ctx context.Context, nodeID string, version int64, request httpapi.ReusableTrialInput) (*run.Run, error) {
	id, err := uuid.Parse(request.RequestID)
	if err != nil || id.String() != request.RequestID || request.ProjectID == "" || len(request.ProjectID) > 96 || len(request.Branch) > 254 || request.Revision <= 0 {
		return nil, configstate.ErrInvalid
	}
	if err := run.AuthorizeManualStart(ctx, c.runs, request.ProjectID); err != nil {
		return nil, err
	}
	if err := tenancy.Check(ctx, c.compiler.db, "custom_node.read", "custom_node", nodeID); err != nil {
		return nil, err
	}
	if err := tenancy.Check(ctx, c.compiler.db, "pipeline.edit", "project", request.ProjectID); err != nil {
		return nil, err
	}
	data, err := json.Marshal(struct {
		NodeID  string
		Version int64
		Input   httpapi.ReusableTrialInput
	}{nodeID, version, request})
	if err != nil {
		return nil, err
	}
	trigger := run.Trigger{Type: run.TriggerManual, Actor: "custom-node-trial", Branch: strings.TrimSpace(request.Branch),
		IdempotencyScope: "custom-node-trial:" + request.ProjectID, IdempotencyKey: request.RequestID,
		IdempotencyFingerprint: fmt.Sprintf("%x", sha256.Sum256(data))}
	if lookup, ok := c.runs.(interface {
		LookupIdempotentRun(context.Context, run.Trigger) (*run.Run, bool, error)
	}); ok {
		if rn, found, err := lookup.LookupIdempotentRun(ctx, trigger); found || err != nil {
			return rn, err
		}
	}
	spec, jobs, err := c.rollout.TrialSpec(ctx, request.ProjectID, nodeID, version, request.Revision)
	if err != nil {
		return nil, err
	}

	settings, err := pipeline.LoadExistingSettings(ctx, c.compiler.db, request.ProjectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, configstate.ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	if settings == nil {
		return nil, configstate.ErrInvalid
	}
	for _, env := range settings.Environments {
		if env.ID == request.EnvironmentID {
			if _, err := tenancy.ReusableTrialEnvironment(ctx, c.compiler.db, request.ProjectID, env.Name); err != nil {
				return nil, err
			}
			trigger.ResolvedEnvironment = env.Name
			trigger.ResolvedTargetServerIDs = env.TargetServerIDs
			break
		}
	}
	if trigger.ResolvedEnvironment == "" {
		return nil, configstate.ErrInvalid
	}
	if trigger.Branch == "" {
		if err = configstate.Queryer(ctx, c.compiler.db).QueryRowContext(ctx,
			`SELECT default_branch FROM projects WHERE id=?`, request.ProjectID).Scan(&trigger.Branch); err != nil {
			return nil, err
		}
		trigger.Branch = strings.TrimSpace(trigger.Branch)
		if trigger.Branch == "" {
			return nil, configstate.ErrInvalid
		}
	}
	if err := validateReusableTrialGraph(spec, trigger.Branch, jobs...); err != nil {
		return nil, err
	}
	parameters, err := run.NewParameterService(c.compiler.db).Get(ctx, request.ProjectID)
	if err != nil {
		return nil, err
	}
	if _, err = run.ResolveParams(parameters.Defs, nil); errors.Is(err, run.ErrInvalidParamValue) {
		return nil, library.ErrTrialMissingDefaults
	} else if err != nil {
		return nil, err
	}
	jobIDs, err := json.Marshal(jobs)
	if err != nil {
		return nil, err
	}
	candidate := reusableTrialCandidate{spec: spec, nodeID: nodeID, version: version, revision: request.Revision, jobIDsJSON: string(jobIDs)}
	// Match the same branch, environment, targets and ACLs that the worker sees.
	prepared, err := c.compiler.prepareCandidate(ctx, request.ProjectID, trigger, true, &candidate)
	if err != nil {
		return nil, err
	}
	return run.CreatePrepared(ctx, c.runs, request.ProjectID, trigger, prepared, func(locked context.Context) error {
		if _, err := tenancy.ReusableTrialEnvironment(locked, c.compiler.db, request.ProjectID, trigger.ResolvedEnvironment); err != nil {
			return err
		}
		if err := tenancy.Check(locked, c.compiler.db, "pipeline.edit", "project", request.ProjectID); err != nil {
			return err
		}
		if err := pipeline.AuthorizeReusableReferences(locked, c.compiler.db, spec); err != nil {
			return err
		}
		return pipeline.ValidateReusableNodes(locked, c.compiler.db, spec)
	})
}

// A selected environment does not bind explicit deploy targets, registries or
// notification destinations. Pilot admission requires graph operations whose
// normal executor either reads source or runs a local build/test container.
func validateReusableTrialGraph(spec pipeline.Spec, branch string, changedJobs ...string) error {
	seen := make(map[string]bool, len(changedJobs))
	for _, id := range changedJobs {
		seen[id] = false
	}
	for _, stage := range spec.Stages {
		if !stage.When.Matches(branch, run.TriggerManual) {
			continue
		}
		if stage.Kind == pipeline.KindDeploy || stage.Kind == pipeline.KindNotify || len(stage.Post) != 0 {
			return library.ErrUnsafeTrialGraph
		}
		for _, job := range stage.Jobs {
			if _, changed := seen[job.ID]; changed {
				seen[job.ID] = true
			}
			switch build.ConfigJobKind(job.Type) {
			case "git_source", "script":
			case "build_image":
				// The image artifact path can push without a push_image job.
				artifact, _ := job.Config["artifactType"].(string)
				if artifact != pipeline.ArtifactJAR && artifact != pipeline.ArtifactDist {
					return library.ErrUnsafeTrialGraph
				}
			default:
				return library.ErrUnsafeTrialGraph
			}
		}
	}
	for _, active := range seen {
		if !active {
			return library.ErrTrialBranchCoverage
		}
	}
	return nil
}

func (c reusableNodeTrialController) Verify(ctx context.Context, nodeID string, version int64, runID string) error {
	if runID == "" || len(runID) > 128 {
		return configstate.ErrInvalid
	}
	result, err := c.runs.Get(ctx, runID)
	if err != nil {
		return err
	}
	if result == nil || result.Status != run.StatusSuccess {
		return library.ErrRolloutConflict
	}
	snapshot, err := c.compiler.recovery.FrozenSnapshotForRelease(ctx, runID)
	if err != nil {
		return err
	}
	if snapshot.RunnerRefs["custom-node-trial/node"] != nodeID || snapshot.RunnerRefs["custom-node-trial/version"] != strconv.FormatInt(version, 10) {
		return library.ErrRolloutConflict
	}
	var jobs []string
	if json.Unmarshal([]byte(snapshot.RunnerRefs["custom-node-trial/jobs"]), &jobs) != nil || len(jobs) == 0 {
		return library.ErrRolloutConflict
	}
	execution, err := c.compiler.recovery.Context(ctx, runID)
	if err != nil {
		return err
	}
	if execution.OutcomeUnknown {
		return library.ErrRolloutConflict
	}
	err = c.compiler.recovery.VerifyExecutedJobs(ctx, runID, jobs)
	if errors.Is(err, runretry.ErrUnavailable) || errors.Is(err, runretry.ErrBlocked) {
		return library.ErrRolloutConflict
	}
	return err
}
