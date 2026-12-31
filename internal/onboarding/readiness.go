package onboarding

import (
	"context"
	"database/sql"
	"errors"
	"github.com/huangchengsir/pipewright/internal/agentpool"
	"strings"

	"github.com/huangchengsir/pipewright/internal/dagrun"
	"github.com/huangchengsir/pipewright/internal/pipeline"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/trigger"
)

func (s *Service) prepare(ctx context.Context, p projectRecord, cfg *pipeline.Config, out *Snapshot) {
	out.Pipeline.State = "unconfirmed"
	add := func(code, scope string) {
		for _, issue := range out.Pipeline.Issues {
			if issue.Code == code && issue.Scope == scope {
				return
			}
		}
		out.Pipeline.Issues = append(out.Pipeline.Issues, Issue{Code: code, Scope: scope})
	}
	addValidation := func(issues []pipeline.Issue) {
		for _, issue := range issues {
			if issue.Severity == pipeline.SeverityError {
				add(issue.Code, issue.Scope)
			}
		}
	}
	unknown := func(code, scope string) { out.Pipeline.State = Unknown; add(code, scope) }
	credential := func(id string) bool {
		if strings.TrimSpace(id) != "" && !s.capabilities.VaultConfigured {
			add("vault_unconfigured", pipeline.ScopeEnvs)
		}
		ok, err := s.exists(ctx, "credentials", id)
		if err != nil {
			unknown("credentials_unavailable", pipeline.ScopeEnvs)
			return false
		}
		return ok
	}
	vars := func(values []pipeline.BuildVar) []pipeline.ValidationVar {
		result := make([]pipeline.ValidationVar, 0, len(values))
		for _, v := range values {
			item := pipeline.ValidationVar{Key: v.Key, Secret: v.Secret, CredentialID: v.CredentialID}
			if v.Secret {
				item.CredentialExists = credential(v.CredentialID)
			}
			result = append(result, item)
		}
		return result
	}
	server := func(id, scope string) {
		var credentialID string
		err := s.db.QueryRowContext(ctx, `SELECT credential_id FROM servers WHERE id = ?`, strings.TrimSpace(id)).Scan(&credentialID)
		if errors.Is(err, sql.ErrNoRows) {
			add("server_missing", scope)
			return
		}
		if err != nil {
			unknown("servers_unavailable", scope)
			return
		}
		if !credential(credentialID) && out.Pipeline.State != Unknown {
			add("credential_missing", pipeline.ScopeEnvs)
		}
	}
	if _, err := pipeline.NormalizeSpec(cfg.Spec); err != nil {
		add("pipeline_invalid", pipeline.ScopeCanvas)
	}
	stages, err := applicableStages(cfg.Spec, p.branch)
	if err != nil {
		add("pipeline_invalid", pipeline.ScopeCanvas)
	}
	remote := false
	policy, policyErr := agentpool.ReadPolicy(ctx, s.db, p.ID)
	if policyErr != nil || policy.Pool != "" {
		// The previously selected SSH host is dormant. Do not infer readiness from it.
		remote = true
		out.Runtime = RuntimeUnknown
		unknown("runner_unavailable", pipeline.ScopeVars)
	} else if !s.capabilities.Legacy && s.capabilities.Runtime != RuntimeStub {
		var serverID string
		err := s.db.QueryRowContext(ctx, `SELECT runner_server_id FROM project_runners WHERE project_id = ?`, p.ID).Scan(&serverID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			out.Runtime = RuntimeUnknown
			unknown("runner_unavailable", pipeline.ScopeVars)
		}
		if strings.TrimSpace(serverID) != "" {
			remote = true
			out.Runtime = RuntimeUnknown
			server(serverID, pipeline.ScopeVars)
		}
	}
	settings := pipeline.DefaultSettings()
	needSettings, usesBuildVars, usesImage := s.capabilities.Legacy, s.capabilities.Legacy, false
	usesDeployTargets := false
	needsSource := s.capabilities.Legacy
	for _, stage := range stages {
		for _, job := range stage.Jobs {
			if isScript(job.Type) {
				needsSource = true
				if !remote {
					needSettings = true
					usesBuildVars = true
				}
			}
			if strings.TrimSpace(job.Type) == "build_image" && !remote {
				needSettings = true
				usesBuildVars = true
				if artifactType := configString(job.Config, "artifactType"); artifactType == "" || artifactType == pipeline.ArtifactImage {
					usesImage = true
				}
				needsSource = true
			}
			if !s.capabilities.Legacy && !remote && (strings.TrimSpace(job.Type) == "deploy_ssh" || strings.TrimSpace(job.Type) == "deploy_frontend") && configString(job.Config, "serverId") == "" {
				needSettings = true
				usesDeployTargets = true
			}
		}
		for _, post := range stage.Post {
			if !remote && pipeline.PostConditionMatches(post.Condition, false) {
				needsSource = true
			}
		}
	}
	if needSettings {
		loaded, err := pipeline.LoadExistingSettings(ctx, s.db, p.ID)
		if err == nil {
			settings = loaded
		} else if !errors.Is(err, sql.ErrNoRows) {
			unknown("settings_unavailable", pipeline.ScopeVars)
		}
	}
	if s.capabilities.Legacy {
		usesImage = settings.Build.ArtifactType == pipeline.ArtifactImage
	}
	usesEnvVars := false
	if usesBuildVars {
		for _, env := range settings.Environments {
			usesEnvVars = usesEnvVars || len(env.EnvVars) > 0
		}
	}
	var envName string
	var selectedEnv *pipeline.Environment
	envKnown := true
	if usesImage || usesDeployTargets || usesEnvVars {
		name, _, err := trigger.ResolveExistingEnv(ctx, s.db, p.ID, p.branch)
		if err != nil {
			envKnown = false
			unknown("triggers_unavailable", pipeline.ScopeTriggers)
		} else {
			envName = strings.TrimSpace(name)
			if envName != "" {
				for i := range settings.Environments {
					if settings.Environments[i].Name == envName {
						selectedEnv = &settings.Environments[i]
						break
					}
				}
			}
		}
	}
	// Match local and legacy precedence before looking up secret references.
	consumedVars := func(overrides []pipeline.BuildVar, script bool) []pipeline.ValidationVar {
		if !envKnown {
			return nil
		}
		values := append([]pipeline.BuildVar(nil), settings.Build.Vars...)
		if selectedEnv != nil {
			values = append(values, selectedEnv.EnvVars...)
		}
		values = append(values, overrides...)
		last := make(map[string]int, len(values))
		for i, v := range values {
			last[v.Key] = i
		}
		if script {
			last["PIPEWRIGHT_ENV"] = -1
		}
		var consumed []pipeline.BuildVar
		for i, v := range values {
			if last[v.Key] == i {
				consumed = append(consumed, v)
			}
		}
		return vars(consumed)
	}
	in := pipeline.ValidationInput{Stages: cfg.Spec.Stages, ProjectCredentialOK: true}
	tasks := 0
	uncertainTask := false
	if s.capabilities.Legacy {
		tasks = 1
		in.BuildVars = consumedVars(nil, false)
		addValidation(pipeline.ValidateExecutionBuild(settings.Build))
		for _, step := range settings.Steps {
			addValidation(pipeline.ValidateExecutionScript(step))
			stepInput := pipeline.ValidationInput{Stages: cfg.Spec.Stages, ProjectCredentialOK: true, BuildVars: consumedVars(step.Env, true)}
			for _, issue := range pipeline.Validate(stepInput) {
				if issue.Severity == pipeline.SeverityError {
					add(issue.Code, pipeline.ScopeEnvs)
				}
			}
		}
	} else {
		for _, stage := range stages {
			for _, job := range stage.Jobs {
				typ := strings.TrimSpace(job.Type)
				if typ == "git_source" || typ == "push_image" {
					continue
				}
				if remote && !isScript(typ) {
					add("task_execution_unavailable", pipeline.ScopeCanvas)
					continue
				}
				switch {
				case isScript(typ):
					tasks++
					if !remote {
						in.BuildVars = append(in.BuildVars, consumedVars(readinessMatrixVars(job.Config), true)...)
					}
					image, commands := configString(job.Config, "image"), configString(job.Config, "commands")
					if template := configString(job.Config, "commandTemplate"); template != "" {
						commands = template
					}
					if strings.Contains(image, "{{") || strings.Contains(commands, "{{") {
						uncertainTask = true
					}
					addValidation(pipeline.ValidateExecutionScript(pipeline.PipelineStep{Image: image, Commands: strings.Split(commands, "\n")}))
				case typ == "build_image":
					tasks++
					in.BuildVars = append(in.BuildVars, consumedVars(nil, false)...)
					build := pipeline.BuildConfig{Model: configString(job.Config, "buildModel"), ArtifactType: configString(job.Config, "artifactType"), DockerfilePath: configString(job.Config, "dockerfilePath"), Toolchain: pipeline.Toolchain{Language: configString(job.Config, "toolchainLanguage"), Version: configString(job.Config, "toolchainVersion")}}
					addValidation(pipeline.ValidateExecutionBuild(build))
				case typ == "deploy_ssh" || typ == "deploy_frontend":
					tasks++
					if id := configString(job.Config, "serverId"); id != "" {
						server(id, pipeline.ScopeCanvas)
					} else if envKnown {
						seen := make(map[string]bool)
						if selectedEnv != nil {
							for _, id := range selectedEnv.TargetServerIDs {
								id = strings.TrimSpace(id)
								if id != "" && !seen[id] {
									seen[id] = true
									server(id, pipeline.ScopeCanvas)
								}
							}
						}
						if len(seen) == 0 {
							add("server_missing", pipeline.ScopeCanvas)
						}
					}
					if configString(job.Config, "artifactType") == "command" && configString(job.Config, "restartCommand") == "" {
						add("script_incomplete", pipeline.ScopeCanvas)
					}
				case typ == "notify":
					ref := configString(job.Config, "channel")
					var n int
					err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_channels WHERE (id = ? OR name = ?) AND enabled = 1`, ref, ref).Scan(&n)
					if err != nil {
						unknown("notifications_unavailable", pipeline.ScopeCanvas)
					} else if ref == "" || n == 0 {
						add("notification_channel_missing", pipeline.ScopeCanvas)
					} else {
						tasks++
					}
				default:
					add("task_execution_unavailable", pipeline.ScopeCanvas)
				}
			}
			for _, post := range stage.Post {
				if !pipeline.PostConditionMatches(post.Condition, false) {
					continue
				}
				if remote {
					add("task_execution_unavailable", pipeline.ScopeCanvas)
					continue
				}
				tasks++
				addValidation(pipeline.ValidateExecutionScript(pipeline.PipelineStep{Image: post.Image, Commands: post.Commands}))
			}
			if remote {
				if len(stage.Services) > 0 {
					add("task_execution_unavailable", pipeline.ScopeCanvas)
				}
				for _, job := range stage.Jobs {
					if configString(job.Config, "testReport") == "junit" && configString(job.Config, "reportPath") != "" {
						add("task_execution_unavailable", pipeline.ScopeCanvas)
					}
				}
			}
		}
	}
	if tasks == 0 {
		add("no_tasks", pipeline.ScopeCanvas)
	} else {
		if needsSource {
			in.ProjectCredentialOK = credential(p.credentialID)
		}
	}
	if usesImage && envKnown {
		if envName != "" {
			found := false
			for _, e := range settings.Environments {
				if e.Name != envName {
					continue
				}
				found = true
				reg := e.ImageRegistry
				// Incomplete optional bindings are not used by resolveRegistry.
				if strings.TrimSpace(reg.Type) != "" && strings.TrimSpace(reg.URL) != "" && strings.TrimSpace(reg.CredentialID) != "" && !credential(reg.CredentialID) && out.Pipeline.State != Unknown {
					add("credential_missing", pipeline.ScopeEnvs)
				}
			}
			if !found {
				add("environment_undefined", pipeline.ScopeTriggers)
			}
		}
	}
	for _, issue := range pipeline.Validate(in) {
		if issue.Severity == pipeline.SeverityError {
			scope := issue.Scope
			if issue.Code == "credential_missing" || issue.Code == "project_credential_missing" {
				scope = pipeline.ScopeEnvs
			}
			add(issue.Code, scope)
		}
	}
	if out.Runtime == RuntimeStub {
		add("runtime_stub", pipeline.ScopeVars)
	}
	if out.Pipeline.State == Unknown {
		return
	}
	if cfg.SavedAt == nil {
		return
	}
	if len(out.Pipeline.Issues) > 0 {
		out.Pipeline.State = "needs_configuration"
		return
	}
	if cfg.SavedAt != nil && out.Runtime == RuntimeAvailable && !uncertainTask {
		out.Pipeline.State = "ready"
	}
}

func (s *Service) exists(ctx context.Context, table, id string) (bool, error) {
	if strings.TrimSpace(id) == "" {
		return false, nil
	}
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE id = ?`, strings.TrimSpace(id)).Scan(&count)
	return count > 0, err
}

func isScript(typ string) bool {
	switch strings.TrimSpace(typ) {
	case "script", "custom", "build_frontend", "build_backend", "templated":
		return true
	}
	return false
}
func configString(cfg map[string]any, key string) string {
	value, _ := cfg[key].(string)
	return strings.TrimSpace(value)
}

func readinessMatrixVars(cfg map[string]any) []pipeline.BuildVar {
	var result []pipeline.BuildVar
	switch matrix := cfg["__matrixEnv"].(type) {
	case map[string]string:
		for key, value := range matrix {
			result = append(result, pipeline.BuildVar{Key: key, Value: value})
		}
	case map[string]any:
		for key, value := range matrix {
			if value, ok := value.(string); ok {
				result = append(result, pipeline.BuildVar{Key: key, Value: value})
			}
		}
	}
	return result
}

// Respect both explicit dependencies and the runner's implicit linear ordering.
func applicableStages(spec pipeline.Spec, branch string) ([]pipeline.Stage, error) {
	validated, err := pipeline.NormalizeSpec(spec)
	if err != nil {
		return nil, err
	}
	// Inspect the same effective plan as the runner, including omitted matrix fields.
	spec.Stages = dagrun.ExpandMatrix(validated.Stages)
	graph, err := dagrun.BuildGraph(spec.Stages)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]pipeline.Stage, len(spec.Stages))
	linear := true
	for _, st := range spec.Stages {
		byID[st.ID] = st
		if len(st.Needs) > 0 {
			linear = false
		}
	}
	active := make(map[string]bool, len(spec.Stages))
	var result []pipeline.Stage
	previous := ""
	for _, id := range graph.TopoOrder() {
		st := byID[id]
		ok := st.When.Matches(branch, run.TriggerManual)
		for _, need := range st.Needs {
			ok = ok && active[need]
		}
		if linear && previous != "" {
			ok = ok && active[previous]
		}
		active[id] = ok
		previous = id
		if ok {
			result = append(result, st)
		}
	}
	return result, nil
}
