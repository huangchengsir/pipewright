package pipeline

import (
	"context"
	"errors"
	"testing"

	"github.com/huangchengsir/pipewright/internal/auth"
	"github.com/huangchengsir/pipewright/internal/authz"
	"github.com/huangchengsir/pipewright/internal/config"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

func TestResourceUsagePreservesVerifiedVariableCopies(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	project := seedProject(t, db)
	_, err := db.Exec(`INSERT INTO variable_groups (id,name,vars_json,created_at,updated_at)
		VALUES('shared','Build inputs','[{"id":"original","key":"PROFILE","secret":false,"value":"test"}]','old','old')`)
	if err != nil {
		t.Fatal(err)
	}
	service := NewSettingsService(db, nil)
	in := SettingsInput{Build: DefaultSettings().Build}
	in.Build.Vars = []BuildVar{{Key: "PROFILE", Value: "test", SourceGroupID: "shared"}}
	in.Environments = []Environment{{Name: "Staging", EnvVars: []BuildVar{{Key: "PROFILE", Value: "test", SourceGroupID: "shared"}}}}
	saved, err := service.Save(ctx, project, in)
	if err != nil {
		t.Fatal(err)
	}
	results, err := ListResourceUsage(ctx, db, "variable_group", "shared", "staging", 0, 30)
	if err != nil || results.Total != 1 || len(results.Items) != 1 || results.Items[0].Location != "environment" {
		t.Fatalf("filtered environment: %#v %v", results, err)
	}
	results, err = ListResourceUsage(ctx, db, "variable_group", "shared", "", 1, 1)
	if err != nil || results.Total != 2 || len(results.Items) != 1 {
		t.Fatalf("page after filter: %#v %v", results, err)
	}
	// A legacy client sends the saved fields without the new optional marker.
	in.Build, in.Environments = saved.Build, saved.Environments
	in.Build.Vars[0].SourceGroupID = ""
	in.Environments[0].EnvVars[0].Value = "local override"
	saved, err = service.Save(ctx, project, in)
	if err != nil || saved.Build.Vars[0].SourceGroupID != "shared" || saved.Environments[0].EnvVars[0].SourceGroupID != "" {
		t.Fatalf("legacy roundtrip / edit: %#v %v", saved, err)
	}
	in.Build.Vars = append(saved.Build.Vars, BuildVar{Key: "UNRELATED", Value: "test", SourceGroupID: "shared"})
	if _, err = service.Save(ctx, project, in); !errors.Is(err, ErrInvalidVar) {
		t.Fatalf("mismatched variable accepted: %v", err)
	}
	results, err = ListResourceUsage(ctx, db, "variable_group", "shared", "", 0, 30)
	if err != nil || results.Total != 1 || len(results.Items) != 1 || results.Items[0].Location != "build" {
		t.Fatalf("final reference: %#v %v", results, err)
	}
}

func TestResourceUsageCountsOnlyAuthorizedProjectSources(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	visible, hidden := seedProject(t, db), seedProject(t, db)
	var credential string
	if err := db.QueryRow(`SELECT credential_id FROM projects WHERE id=?`, visible).Scan(&credential); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE projects SET credential_id=?,name=? WHERE id=?`, credential, "Private project", hidden); err != nil {
		t.Fatal(err)
	}
	if err := auth.NewService(db, nil).Bootstrap("admin", "usage-admin-password"); err != nil {
		t.Fatal(err)
	}
	repo := tenancy.NewRepository(db)
	if _, err := repo.ReconcileMode(ctx, config.MultiTenantMode{Enabled: true, Explicit: true}, true); err != nil {
		t.Fatal(err)
	}
	var team string
	if err := db.QueryRow(`SELECT default_team_id FROM access_control WHERE id=1`).Scan(&team); err != nil {
		t.Fatal(err)
	}
	accounts := tenancy.NewAccounts(db)
	admin, err := accounts.Login(ctx, "admin", "usage-admin-password")
	if err != nil {
		t.Fatal(err)
	}
	scope := authz.Scope{Kind: authz.ScopeSelected, ProjectIDs: []string{visible}}
	role, err := repo.SaveRole(ctx, admin.Actor, team, "", tenancy.RoleInput{
		Name: "Usage reader", Pages: []string{"page.vault", "page.projects", "page.pipeline"},
		Grants: []authz.Grant{
			{Action: "project.read", Scope: scope}, {Action: "pipeline.read", Scope: scope},
			{Action: "credential.metadata", Scope: authz.Scope{Kind: authz.ScopeTeam}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	initial, err := accounts.Create(ctx, admin.Actor, tenancy.CreateUserInput{Username: "usage-reader", DisplayName: "Usage reader",
		Assignments: []tenancy.MemberAssignment{{TeamID: team, RoleID: role.ID, Scope: authz.Scope{Kind: authz.ScopeTeam}}}})
	if err != nil {
		t.Fatal(err)
	}
	login, err := accounts.Login(ctx, "usage-reader", initial.Password)
	if err != nil {
		t.Fatal(err)
	}
	login, err = accounts.ChangePassword(ctx, login.Token, initial.Password, "usage-reader-password")
	if err != nil {
		t.Fatal(err)
	}
	reader := tenancy.WithActor(ctx, login.Actor, team)
	results, err := ListResourceUsage(reader, db, "credential", credential, "", 0, 30)
	if err != nil || results.Total != 1 || len(results.Items) != 1 || results.Items[0].ProjectID != visible {
		t.Fatalf("visibility: %#v %v", results, err)
	}
	results, err = ListResourceUsage(reader, db, "credential", credential, "Private project", 0, 30)
	if err != nil || results.Total != 0 {
		t.Fatalf("search count exposed hidden project: %#v %v", results, err)
	}
	if err = accounts.Logout(ctx, login.Token); err != nil {
		t.Fatal(err)
	}
	if _, err = ListResourceUsage(reader, db, "credential", credential, "", 0, 30); !errors.Is(err, tenancy.ErrForbidden) {
		t.Fatalf("revoked actor: %v", err)
	}
}

func TestResourceUsageFindsProjectRunnerAndServerCredential(t *testing.T) {
	db := testDB(t)
	project := seedProject(t, db)
	_, err := db.Exec(`INSERT INTO servers(id,name,host,port,user,credential_id,created_at,updated_at)
        SELECT 'runner-1','Build executor','192.0.2.1',22,'runner',credential_id,'old','old' FROM projects WHERE id=?`, project)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO project_runners(project_id,runner_server_id,created_at,updated_at) VALUES(?,'runner-1','old','old')`, project); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO pipeline_settings(project_id,build_json,environments_json,created_at,updated_at) VALUES(?,'[]','[]','old','old')`, project); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	page, err := ListResourceUsage(ctx, db, "server", "runner-1", "", 0, 30)
	if err != nil || page.Incomplete || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Location != "runner" || page.Items[0].ProjectID != project {
		t.Fatalf("runner references: %#v %v", page, err)
	}
	var credential string
	if err = db.QueryRow("SELECT credential_id FROM projects WHERE id=?", project).Scan(&credential); err != nil {
		t.Fatal(err)
	}
	page, err = ListResourceUsage(ctx, db, "credential", credential, "Build executor", 0, 30)
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].ServerID != "runner-1" || !page.Incomplete {
		t.Fatalf("server credential references: %#v %v", page, err)
	}
}
