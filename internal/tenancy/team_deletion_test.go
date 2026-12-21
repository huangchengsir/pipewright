package tenancy

import (
	"context"
	"errors"
	"testing"
)

func TestTeamDeletionRechecksCurrentOwnershipAndProtectsDefaultTeam(t *testing.T) {
	_, repository, admin := accountFixture(t)
	ctx := context.Background()
	defaultTeam, err := repository.CreateTeamAs(ctx, admin, "Default team")
	if err != nil {
		t.Fatal(err)
	}
	defaultID := defaultTeam.ID
	if _, err := repository.db.ExecContext(ctx, "UPDATE access_control SET default_team_id=? WHERE id=1", defaultID); err != nil {
		t.Fatal(err)
	}
	defaultPlan, err := repository.PreviewTeamDeletion(ctx, admin, defaultID)
	if err != nil || !defaultPlan.DefaultTeam || defaultPlan.CanDelete {
		t.Fatalf("default team plan: %+v, err=%v", defaultPlan, err)
	}
	if err := repository.DeleteTeamAs(ctx, admin, defaultID, defaultPlan.Name, defaultPlan.Revision); !errors.Is(err, ErrTeamInUse) {
		t.Fatalf("default team deletion: %v", err)
	}

	team, err := repository.CreateTeamAs(ctx, admin, "Temporary team")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.PreviewTeamDeletion(ctx, Actor{}, team.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unauthorized preview: %v", err)
	}
	plan, err := repository.PreviewTeamDeletion(ctx, admin, team.ID)
	if err != nil || !plan.CanDelete {
		t.Fatalf("empty team plan: %+v, err=%v", plan, err)
	}
	if err := repository.DeleteTeamAs(ctx, admin, team.ID, "Different team", plan.Revision); !errors.Is(err, ErrConflict) {
		t.Fatalf("invalid name confirmation: %v", err)
	}
	if _, err := repository.db.ExecContext(ctx, `INSERT INTO access_ownership(resource_kind,resource_id,tenant_id) VALUES('project','fixture-project',?)`, team.ID); err != nil {
		t.Fatal(err)
	}
	if err := repository.DeleteTeamAs(ctx, admin, team.ID, plan.Name, plan.Revision); !errors.Is(err, ErrTeamInUse) {
		t.Fatalf("team acquired a dependency after preview: %v", err)
	}
	if _, err := repository.db.ExecContext(ctx, `DELETE FROM access_ownership WHERE resource_kind='project' AND resource_id='fixture-project' AND tenant_id=?`, team.ID); err != nil {
		t.Fatal(err)
	}
	if err := repository.DeleteTeamAs(ctx, admin, team.ID, plan.Name, plan.Revision); err != nil {
		t.Fatalf("delete empty team: %v", err)
	}
	if _, err := repository.PreviewTeamDeletion(ctx, admin, team.ID); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("deleted team still present: %v", err)
	}
	teams, err := repository.Teams(ctx, admin)
	if err != nil || len(teams) != 1 || teams[0].ID != defaultID {
		t.Fatalf("unrelated team or administrator changed: teams=%+v, err=%v", teams, err)
	}
}
