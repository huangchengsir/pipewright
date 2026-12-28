package sandboxenv

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/auth"
	"github.com/huangchengsir/pipewright/internal/config"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/repocache"
	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/tenancy"
	"github.com/huangchengsir/pipewright/internal/vault"
	"github.com/huangchengsir/pipewright/internal/workspace"
)

type repositoryFixture struct{}

func (repositoryFixture) Probe(context.Context, string, string, string) (string, error) {
	return "main", nil
}
func (repositoryFixture) ListRefs(context.Context, string, string, string) (*repocache.Refs, error) {
	return &repocache.Refs{Branches: []repocache.Ref{{Name: "main", Commit: strings.Repeat("a", 40)}}, Tags: []repocache.Ref{{Name: "v1", Commit: strings.Repeat("b", 40)}}}, nil
}
func (repositoryFixture) ListCommits(context.Context, string, string, string, string, int) ([]repocache.Commit, error) {
	return []repocache.Commit{{SHA: strings.Repeat("a", 40)}}, nil
}

func workspaceHarness(t *testing.T) (*Service, Scope, input) {
	ctx := context.Background()
	db := storetest.OpenDB(t)
	key := [32]byte{1, 2, 3}
	creds := vault.New(db, &key)
	credential, e := creds.Create(vault.CreateInput{Name: "test", Type: vault.TypeGitToken, Secret: "fixture-only"})
	if e != nil {
		t.Fatal(e)
	}
	repo := repositoryFixture{}
	projects := project.New(db, creds, repo)
	w := workspace.New(db, projects)
	parent, e := w.CreateBusinessProject(ctx, "Retail")
	if e != nil {
		t.Fatal(e)
	}
	product, e := w.CreateProduct(ctx, parent.ID, "Shop")
	if e != nil {
		t.Fatal(e)
	}
	c := testScope()
	c.Team = "__single__"
	spec := &c.Templates[0]
	spec.Product = product.ID
	for i, name := range []string{"web", "api"} {
		app, e := w.CreateApplication(ctx, product.ID, project.CreateInput{Name: name, RepoURL: "https://example.test/" + name + ".git", CredentialID: credential.ID})
		if e != nil {
			t.Fatal(e)
		}
		spec.Services[i].Project = app.ApplicationID
	}
	c.Project = spec.Services[0].Project
	s := New("", db, projects, w, repo, creds, nil)
	s.scopes = []Scope{c}
	fake := &fake{}
	s.provider = func(context.Context, Target) (provider, error) { return fake, nil }
	in := input{Template: spec.ID, Name: "shop", Revision: c.view(*spec).Revision, Hours: 1, Request: "operation001", Refs: map[string]string{"api": "tag:v1"}}
	return s, c, in
}

func TestWorkspaceMembershipRecheckedAtConfirmation(t *testing.T) {
	s, c, in := workspaceHarness(t)
	first := launch(t, s, c, in)
	wait(t, s, c, first.ID, "ready")
	in.Request = "operation002"
	in.Digest = success(t, s, c, "preview", in).(Plan).Digest
	if _, e := s.work.AssignApplication(t.Context(), c.Templates[0].Services[1].Project, "", 1); e != nil {
		t.Fatal(e)
	}
	if _, e := invoke(s, c, "create", in); !errors.Is(e, tenancy.ErrForbidden) {
		t.Fatal("project removed after preview", e)
	}
	list := success(t, s, c, "list", input{}).(listing)
	if len(list.Templates) != 0 || len(list.Instances) != 0 {
		t.Fatal("exposed removed project")
	}
}

type revokingProvider struct {
	*fake
	onFirst func()
}

func (f *revokingProvider) remove(context.Context, string, Resource) error {
	f.removed = append(f.removed, "removed")
	if len(f.removed) == 1 {
		f.onFirst()
	}
	return nil
}

func TestLocalCleanupAuthorizationChecksAllApplications(t *testing.T) {
	s, c, _ := workspaceHarness(t)
	bg := t.Context()
	const password = "sandbox-source-fixture"
	if e := auth.NewService(s.db, nil).Bootstrap("fixture-owner", password); e != nil {
		t.Fatal(e)
	}
	repo := tenancy.NewRepository(s.db)
	if _, e := repo.ReconcileMode(bg, config.MultiTenantMode{Enabled: true, Explicit: true}, true); e != nil {
		t.Fatal(e)
	}
	owner, e := tenancy.NewAccounts(s.db).Login(bg, "fixture-owner", password)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.db.QueryRow("SELECT default_team_id FROM access_control WHERE id=1").Scan(&c.Team); e != nil {
		t.Fatal(e)
	}
	foreign, e := repo.CreateTeam(bg, "Unrelated")
	if e != nil {
		t.Fatal(e)
	}
	ctx := tenancy.WithActor(bg, owner.Actor, c.Team)
	template := c.view(c.Templates[0])
	peer := template.Services[1].Project
	v := state{Approval: template, Digest: digest(template), Binding: "provider", Instance: Instance{ID: "instance", Status: "ready", Provider: "docker", Resources: []Resource{{ID: "one"}, {ID: "two"}}}}
	e = configstate.WithWriteTxContext(ctx, s.db, func(tx context.Context, _ configstate.DBTX) error {
		if e := s.approve(tx, c, v); e != nil {
			return e
		}
		return s.save(tx, c, &v)
	})
	if e != nil {
		t.Fatal("approve", e)
	}
	job, e := s.automatic(bg, c, v)
	if e != nil {
		t.Fatal("load approval", e)
	}
	for _, id := range []string{c.Project, peer} {
		if e = tenancy.Check(job, s.db, "sandbox.cleanup", "project", id); e != nil {
			t.Fatal("missing cleanup", e)
		}
		if e = tenancy.Check(job, s.db, "sandbox.create", "project", id); !errors.Is(e, tenancy.ErrForbidden) {
			t.Fatal("scope includes create")
		}
	}
	v.Status = "cleaning"
	if e = s.save(job, c, &v); e != nil {
		t.Fatal(e)
	}
	ops := &revokingProvider{fake: &fake{}, onFirst: func() {
		if _, e = s.db.Exec("UPDATE access_ownership SET tenant_id=? WHERE resource_kind='project' AND resource_id=?", foreign, peer); e != nil {
			t.Fatal(e)
		}
	}}
	s.provider = func(context.Context, Target) (provider, error) { return ops, nil }
	s.remove(job, c, v)
	if len(ops.removed) != 1 {
		t.Fatalf("deleted %d resources after project transfer", len(ops.removed))
	}
	held := wait(t, s, c, v.ID, "retained")
	if held.Reason != "sandbox_forbidden" {
		t.Fatal(held.Reason)
	}
}
