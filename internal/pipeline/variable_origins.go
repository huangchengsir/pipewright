package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

var ErrVariableGroupCopyChanged = fmt.Errorf("%w: the copied variable group changed", ErrInvalidVar)

func sameVariableCopy(a, b BuildVar) bool {
	return a.Key == b.Key && a.Secret == b.Secret && a.Value == b.Value && a.CredentialID == b.CredentialID
}

func (s *settingsService) admitVariableGroupCopies(ctx context.Context, q configstate.DBTX, before *Settings, build *BuildConfig, envs []Environment, steps []PipelineStep) error {
	groups := map[string][]BuildVar{}
	verify := func(id string, candidate BuildVar) error {
		possible, exists := groups[id]
		if !exists {
			if err := tenancy.Check(ctx, s.db, "variable_group.read", "variable_group", id); err != nil {
				return err
			}
			var raw string
			err := q.QueryRowContext(ctx, `SELECT vars_json FROM variable_groups WHERE id=?`, id).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrVariableGroupCopyChanged
			}
			if err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(raw), &possible); err != nil {
				return fmt.Errorf("%w: could not read source variables", ErrInvalidVar)
			}
			groups[id] = possible
		}
		if !slices.ContainsFunc(possible, func(origin BuildVar) bool { return sameVariableCopy(candidate, origin) }) {
			return ErrVariableGroupCopyChanged
		}
		return nil
	}
	preserve := func(old, incoming []BuildVar) error {
		byID := make(map[string]BuildVar, len(old))
		for _, variable := range old {
			byID[variable.ID] = variable
		}
		for i := range incoming {
			current := &incoming[i]
			prior, known := byID[current.ID]
			if known && (current.SourceGroupID == "" || current.SourceGroupID == prior.SourceGroupID) {
				current.SourceGroupID = ""
				if sameVariableCopy(prior, *current) {
					current.SourceGroupID = prior.SourceGroupID
				}
				continue
			}
			if current.SourceGroupID != "" {
				if err := verify(current.SourceGroupID, *current); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := preserve(before.Build.Vars, build.Vars); err != nil {
		return err
	}
	envByID := make(map[string][]BuildVar, len(before.Environments))
	for _, env := range before.Environments {
		envByID[env.ID] = env.EnvVars
	}
	for i := range envs {
		if err := preserve(envByID[envs[i].ID], envs[i].EnvVars); err != nil {
			return err
		}
	}
	for i := range steps {
		for j := range steps[i].Env {
			steps[i].Env[j].SourceGroupID = ""
		}
	}
	return nil
}

func (s *settingsService) filterVariableGroupOrigins(ctx context.Context, settings *Settings) error {
	allowed := map[string]bool{}
	filter := func(vars []BuildVar) error {
		for i := range vars {
			id := vars[i].SourceGroupID
			if id == "" {
				continue
			}
			ok, decided := allowed[id]
			if !decided {
				err := tenancy.Check(ctx, s.db, "variable_group.read", "variable_group", id)
				if err != nil && !errors.Is(err, tenancy.ErrForbidden) {
					return err
				}
				ok = err == nil
				allowed[id] = ok
			}
			if !ok {
				vars[i].SourceGroupID = ""
			}
		}
		return nil
	}
	if err := filter(settings.Build.Vars); err != nil {
		return err
	}
	for _, env := range settings.Environments {
		if err := filter(env.EnvVars); err != nil {
			return err
		}
	}
	return nil
}
