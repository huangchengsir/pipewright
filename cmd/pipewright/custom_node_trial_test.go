package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/httpapi"
	"github.com/huangchengsir/pipewright/internal/library"
	"github.com/huangchengsir/pipewright/internal/pipeline"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/runretry"
	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/tenancy"
	"github.com/huangchengsir/pipewright/internal/vault"
)

type trialQueueObserver struct{ captures chan runretry.Snapshot }

func (r trialQueueObserver) Run(ctx context.Context, _ *run.Run, _ run.StepSink) error {
	execution, ok := runretry.ExecutionFrom(ctx)
	if !ok {
		return errors.New("expected server-owned trial snapshot")
	}
	// This fixture observes the production worker admission and can deliberately
	// return success without having run any node. Rollout must reject that result.
	r.captures <- execution.Snapshot()
	return nil
}

func TestReusableNodeTrialQueueUsesCandidateWithoutSavingIt(t *testing.T) {
	ctx := t.Context()
	db := storetest.OpenDB(t)
	key := [32]byte{1}
	v := vault.New(db, &key)
	cred, err := v.Create(vault.CreateInput{Name: "test", Type: vault.TypeGitToken, Secret: "fixture-token"})
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = db.Exec(`INSERT INTO projects(id,name,repo_url,default_branch,credential_id,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`,
		id, "Trial project", "https://example.invalid/repo", "main", cred.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	nodes := library.NewCustomNodeService(db)
	oldConfig := map[string]any{"image": "alpine:3", "commands": "echo old"}
	node, err := nodes.Create(ctx, library.CustomNodeInput{Name: "Compile", NodeType: "script", Config: oldConfig})
	if err != nil {
		t.Fatal(err)
	}
	ps := pipeline.New(db)
	spec := pipeline.Spec{Stages: []pipeline.Stage{
		{ID: "source", Name: "Source", Kind: pipeline.KindSource, Jobs: []pipeline.Job{{ID: "git", Name: "Checkout", Type: "git_source"}}},
		{ID: "build", Name: "Build", Kind: pipeline.KindBuild, Jobs: []pipeline.Job{
			{ID: "script", Name: "Compile", Type: "script", Config: oldConfig, ReusableNode: &pipeline.ReusableNodeSource{NodeID: node.ID, Version: 1}},
		}},
	}}
	if _, err = ps.Save(ctx, id, spec); err != nil {
		t.Fatal(err)
	}
	draft, err := nodes.Update(ctx, node.ID, library.CustomNodeInput{Name: "Compile", NodeType: "script", Config: map[string]any{"image": "alpine:3", "commands": "echo new"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = nodes.(library.CustomNodeVersions).PublishVersion(ctx, node.ID, 1, draft.UpdatedAt.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	settings := pipeline.NewSettingsService(db, v)
	current, err := settings.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := settings.Save(ctx, id, pipeline.SettingsInput{Build: current.Build, Environments: []pipeline.Environment{{Name: "test"}, {Name: "production"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Environments) != 2 {
		t.Fatal("test and production fixtures not saved")
	}
	revision, err := configstate.ReadRevision(ctx, db, id)
	if err != nil {
		t.Fatal(err)
	}

	recovery := runretry.New(db, v, runretry.WithSnapshotProvider(func(context.Context, string) (runretry.Snapshot, error) {
		t.Error("trial fell back to live inputs")
		return runretry.Snapshot{}, errors.New("live fallback rejected")
	}))
	reader := &accessSourceReader{}
	compiler := &runAccessCompiler{db: db, projects: project.New(db, v, nil), pipelines: ps, settings: settings, vault: v, source: reader, recovery: recovery}
	runs := run.New(db, run.WithExecutionAuthorizer(compiler))
	observer := trialQueueObserver{captures: make(chan runretry.Snapshot, 1)}
	pool := run.NewWorkerPool(runs, run.WithRetryRuntime(recovery), run.WithRunner(observer))
	pool.Start()
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		pool.Stop(stop)
	})
	controller := reusableNodeTrialController{compiler: compiler, rollout: library.NewCustomNodeRollout(db, ps, nodes), runs: runs}
	choices, err := controller.Environments(ctx, id)
	if err != nil || len(choices) != 1 || choices[0].Name != "test" {
		t.Fatalf("trial envs: %+v %v", choices, err)
	}
	var prodID string
	for _, env := range saved.Environments {
		if env.Name == "production" {
			prodID = env.ID
		}
	}
	in := httpapi.ReusableTrialInput{ProjectID: id, Revision: revision, EnvironmentID: prodID, RequestID: uuid.NewString()}
	if _, err = controller.Start(ctx, node.ID, 2, in); !errors.Is(err, tenancy.ErrForbidden) {
		t.Fatalf("production trial admitted: %v", err)
	}
	in.EnvironmentID = choices[0].ID
	trial, err := controller.Start(ctx, node.ID, 2, in)
	if err != nil {
		t.Fatal(err)
	}
	var observed runretry.Snapshot
	select {
	case observed = <-observer.captures:
	case <-time.After(5 * time.Second):
		t.Fatal("candidate not passed to worker")
	}
	job := observed.Spec.Stages[1].Jobs[0]
	if job.Config["commands"] != "echo new" || job.ReusableNode.Version != 2 || observed.Trigger.Environment != "test" {
		t.Fatalf("wrong frozen candidate: %+v", job)
	}
	if observed.Trigger.Branch != "main" || trial.Trigger.Branch != "main" || reader.branch != "main" {
		t.Fatalf("project default branch not used consistently: %q, %q, %q", observed.Trigger.Branch, trial.Trigger.Branch, reader.branch)
	}
	previous, err := ps.Get(ctx, id)
	if err != nil || previous.Spec.Stages[1].Jobs[0].ReusableNode.Version != 1 {
		t.Fatal("trial changed saved pipeline", err)
	}
	repeat, err := controller.Start(ctx, node.ID, 2, in)
	if err != nil || repeat.ID != trial.ID {
		t.Fatalf("trial retry created a different run: %+v %v", repeat, err)
	}
	for stopped := time.Now().Add(4 * time.Second); time.Now().Before(stopped); {
		state, err := runs.Get(ctx, trial.ID)
		if err != nil {
			t.Fatal(err)
		}
		if state.Status == run.StatusSuccess {
			if err = controller.Verify(ctx, node.ID, 2, trial.ID); !errors.Is(err, library.ErrRolloutConflict) {
				t.Fatalf("run success without node outcome accepted: %v", err)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("worker did not report terminal success")
}

func TestReusableNodeTrialRejectsUnboundSideEffects(t *testing.T) {
	tests := []struct {
		name    string
		stage   pipeline.Stage
		allowed bool
	}{
		{name: "checkout", stage: pipeline.Stage{Kind: pipeline.KindSource, Jobs: []pipeline.Job{{Type: "git_source"}}}, allowed: true},
		{name: "build test", stage: pipeline.Stage{Kind: pipeline.KindBuild, Jobs: []pipeline.Job{{Type: "script"}}}, allowed: true},
		{name: "jar artifact", stage: pipeline.Stage{Kind: pipeline.KindBuild, Jobs: []pipeline.Job{{Type: "build_image", Config: map[string]any{"artifactType": pipeline.ArtifactJAR}}}}, allowed: true},
		{name: "build image defaults can push", stage: pipeline.Stage{Kind: pipeline.KindBuild, Jobs: []pipeline.Job{{Type: "build_image"}}}},
		{name: "untied explicit SSH host", stage: pipeline.Stage{Kind: pipeline.KindBuild, Jobs: []pipeline.Job{{Type: "deploy_ssh", Config: map[string]any{"serverId": "other-host"}}}}},
		{name: "untied Kubernetes destination", stage: pipeline.Stage{Kind: pipeline.KindDeploy, Jobs: []pipeline.Job{{Type: "deploy_kubernetes"}}}},
		{name: "registry publish", stage: pipeline.Stage{Kind: pipeline.KindBuild, Jobs: []pipeline.Job{{Type: "push_image"}}}},
		{name: "notification", stage: pipeline.Stage{Kind: pipeline.KindBuild, Jobs: []pipeline.Job{{Type: "notify"}}}},
		{name: "post hook", stage: pipeline.Stage{Kind: pipeline.KindBuild, Post: []pipeline.PostStep{{}}}},
		{name: "unknown future node", stage: pipeline.Stage{Kind: pipeline.KindBuild, Jobs: []pipeline.Job{{Type: "other"}}}},
		{name: "deployment inactive for trial branch", stage: pipeline.Stage{Kind: pipeline.KindDeploy, When: pipeline.When{Branches: []string{"release"}}, Jobs: []pipeline.Job{{Type: "deploy_ssh"}}}, allowed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateReusableTrialGraph(pipeline.Spec{Stages: []pipeline.Stage{tt.stage}}, "main")
			if tt.allowed && err != nil || !tt.allowed && !errors.Is(err, library.ErrUnsafeTrialGraph) {
				t.Fatalf("allowed=%v, got %v", tt.allowed, err)
			}
		})
	}
	spec := pipeline.Spec{Stages: []pipeline.Stage{{Kind: pipeline.KindBuild, When: pipeline.When{Branches: []string{"other"}},
		Jobs: []pipeline.Job{{ID: "changed", Type: "script"}}}}}
	if err := validateReusableTrialGraph(spec, "main", "changed"); !errors.Is(err, library.ErrTrialBranchCoverage) {
		t.Fatalf("trial with inactive changed job: %v", err)
	}
}

func TestReusableNodeTrialPersistsTenantProofScope(t *testing.T) {
	f := newCompilerFixture(t, nil)
	ctx := f.admin
	if _, err := f.db.Exec("UPDATE projects SET pac_enabled=0 WHERE id=?", f.project); err != nil {
		t.Fatal(err)
	}
	nodes := library.NewCustomNodeService(f.db)
	def := library.CustomNodeInput{Name: "Tenant compile", NodeType: "script", Config: map[string]any{"image": "alpine:3", "commands": "echo old"}}
	node, err := nodes.Create(ctx, def)
	if err != nil {
		t.Fatal(err)
	}
	pipelines := f.compiler.pipelines.(pipeline.Service)
	cfg, err := pipelines.Get(ctx, f.project)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Spec.Stages[1].Jobs = []pipeline.Job{{ID: "compile", Name: "Compile", Type: def.NodeType, Config: def.Config,
		ReusableNode: &pipeline.ReusableNodeSource{NodeID: node.ID, Version: 1}}}
	if _, err = pipelines.Save(ctx, f.project, cfg.Spec); err != nil {
		t.Fatal(err)
	}
	def.Config = map[string]any{"image": "alpine:3", "commands": "echo new"}
	draft, err := nodes.Update(ctx, node.ID, def)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = nodes.(library.CustomNodeVersions).PublishVersion(ctx, node.ID, 1, draft.UpdatedAt.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	settings := f.compiler.settings.(pipeline.SettingsService)
	current, err := settings.Get(ctx, f.project)
	if err != nil {
		t.Fatal(err)
	}
	current, err = settings.Save(ctx, f.project, pipeline.SettingsInput{Build: current.Build, Environments: []pipeline.Environment{{Name: "pilot"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec("UPDATE access_environments SET purpose='test' WHERE project_id=? AND name='pilot'", f.project); err != nil {
		t.Fatal(err)
	}
	var environmentID string
	if err = f.db.QueryRow("SELECT id FROM access_environments WHERE project_id=? AND name='pilot'", f.project).Scan(&environmentID); err != nil {
		t.Fatal(err)
	}
	revision, err := configstate.ReadRevision(ctx, f.db, f.project)
	if err != nil {
		t.Fatal(err)
	}
	runs := run.New(f.db, run.WithExecutionAuthorizer(f.compiler))
	pool := run.NewWorkerPool(runs)
	t.Cleanup(func() { pool.Stop(context.Background()) })
	controller := reusableNodeTrialController{compiler: f.compiler, rollout: library.NewCustomNodeRollout(f.db, pipelines, nodes), runs: runs}
	trial, err := controller.Start(ctx, node.ID, 2, httpapi.ReusableTrialInput{
		ProjectID: f.project, EnvironmentID: current.Environments[0].ID, Revision: revision, RequestID: uuid.NewString(),
	})
	if err != nil {
		t.Fatal(err)
	}
	var body string
	if err = f.db.QueryRow("SELECT permissions_json FROM access_run_authorizations WHERE run_id=?", trial.ID).Scan(&body); err != nil {
		t.Fatal(err)
	}
	scope, err := tenancy.DecodeExecutionPermissions(body)
	if err != nil {
		t.Fatal(err)
	}
	effect := map[string]string{}
	for _, permission := range scope {
		effect[permission.Action] = permission.ResourceID
	}
	if effect["environment.read"] != environmentID || effect["custom_node.read"] != node.ID || effect["pipeline.edit"] != "" {
		t.Fatalf("incorrect worker permission ceiling: %v", effect)
	}
	digest, err := f.compiler.Digest(ctx, trial.ID)
	if err != nil {
		t.Fatal(err)
	}
	worker := tenancy.RunContext(t.Context(), f.db, trial.ID, digest)
	if err = f.compiler.Verify(worker, trial.ID); err != nil {
		t.Fatalf("valid tenant pilot denied at worker boundary: %v", err)
	}
	if _, err = f.db.Exec("UPDATE access_environments SET purpose='production' WHERE id=?", environmentID); err != nil {
		t.Fatal(err)
	}
	if err = f.compiler.Verify(worker, trial.ID); !errors.Is(err, tenancy.ErrForbidden) {
		t.Fatalf("changed environment purpose accepted at worker boundary: %v", err)
	}
}
