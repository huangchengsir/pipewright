package tenancy

import (
	"context"
	"database/sql"
	"errors"

	"github.com/huangchengsir/pipewright/internal/configstate"
)

var (
	ErrTeamNotFound = errors.New("tenancy: team not found")
	ErrTeamInUse    = errors.New("tenancy: team still has dependencies")
)

type TeamDeletionPlan struct {
	TeamView
	DefaultTeam         bool `json:"defaultTeam"`
	Members             int  `json:"members"`
	Projects            int  `json:"projects"`
	OwnedResources      int  `json:"ownedResources"`
	EnvironmentBindings int  `json:"environmentBindings"`
	ExecutionNodes      int  `json:"executionNodes"`
	ExecutionGrants     int  `json:"executionGrants"`
	ReleaseRecords      int  `json:"releaseRecords"`
	CanDelete           bool `json:"canDelete"`
}

func teamDeletionPlan(ctx context.Context, q configstate.DBTX, id string) (TeamDeletionPlan, error) {
	var plan TeamDeletionPlan
	var defaultTeam int
	err := q.QueryRowContext(ctx, `SELECT t.id,t.name,t.revision,
		CASE WHEN c.default_team_id=t.id THEN 1 ELSE 0 END,
		(SELECT COUNT(*) FROM access_members WHERE tenant_id=t.id AND enabled=1),
		(SELECT COUNT(*) FROM access_ownership WHERE tenant_id=t.id AND resource_kind='project'),
		(SELECT COUNT(*) FROM access_ownership WHERE tenant_id=t.id AND resource_kind NOT IN ('role','member','project')),
		(SELECT COUNT(*) FROM access_environments WHERE tenant_id=t.id),
		(SELECT COUNT(*) FROM access_execution_nodes WHERE tenant_id=t.id),
		(SELECT COUNT(*) FROM access_run_authorizations WHERE tenant_id=t.id)+
		(SELECT COUNT(*) FROM access_automation_authorizations WHERE tenant_id=t.id)+
		(SELECT COUNT(*) FROM mcp_tokens WHERE owner_team_id=t.id),
		(SELECT COUNT(*) FROM product_release_batches WHERE tenant_id=t.id)+
		(SELECT COUNT(*) FROM product_release_previews WHERE tenant_id=t.id)
		FROM access_teams t CROSS JOIN access_control c WHERE c.id=1 AND t.id=?`, id).
		Scan(&plan.ID, &plan.Name, &plan.Revision, &defaultTeam, &plan.Members, &plan.Projects,
			&plan.OwnedResources, &plan.EnvironmentBindings, &plan.ExecutionNodes, &plan.ExecutionGrants, &plan.ReleaseRecords)
	if errors.Is(err, sql.ErrNoRows) {
		return TeamDeletionPlan{}, ErrTeamNotFound
	}
	if err != nil {
		return TeamDeletionPlan{}, err
	}
	plan.DefaultTeam = defaultTeam != 0
	plan.CanDelete = !plan.DefaultTeam && plan.Members == 0 && plan.Projects == 0 &&
		plan.OwnedResources == 0 && plan.EnvironmentBindings == 0 && plan.ExecutionNodes == 0 &&
		plan.ExecutionGrants == 0 && plan.ReleaseRecords == 0
	return plan, nil
}

func (r *Repository) PreviewTeamDeletion(ctx context.Context, actor Actor, id string) (TeamDeletionPlan, error) {
	var plan TeamDeletionPlan
	err := configstate.WithReadTx(ctx, r.db, func(q configstate.DBTX) error {
		if _, err := verifyActor(ctx, q, actor, true); err != nil {
			return err
		}
		var err error
		plan, err = teamDeletionPlan(ctx, q, id)
		return err
	})
	return plan, err
}

// DeleteTeamAs removes an unused team and its local authorization scaffolding.
// User accounts and all business resources are excluded from the mutation.
func (r *Repository) DeleteTeamAs(ctx context.Context, actor Actor, id, confirmedName string, expectedRevision uint64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockControl(ctx, tx); err != nil {
		return err
	}
	if _, err = verifyActor(ctx, tx, actor, true); err != nil {
		return err
	}
	plan, err := teamDeletionPlan(ctx, tx, id)
	if err != nil {
		return err
	}
	if plan.Name != confirmedName || plan.Revision != expectedRevision {
		return ErrConflict
	}
	if !plan.CanDelete {
		return ErrTeamInUse
	}
	for _, statement := range []string{
		"DELETE FROM access_bindings WHERE tenant_id=?",
		"DELETE FROM access_role_seeds WHERE tenant_id=?",
		"DELETE FROM access_ownership WHERE tenant_id=? AND resource_kind IN ('role','member')",
		"DELETE FROM access_members WHERE tenant_id=? AND enabled=0",
		"DELETE FROM access_roles WHERE tenant_id=?",
		"DELETE FROM access_teams WHERE id=?",
	} {
		if _, err = tx.ExecContext(ctx, statement, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
