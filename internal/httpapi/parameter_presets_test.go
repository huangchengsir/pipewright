package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/auth"
	"github.com/huangchengsir/pipewright/internal/authz"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

func TestParameterPresetHTTPRevisionAndCSRF(t *testing.T) {
	f, _, _, sess, _ := configHTTPFixture(t)
	svc := run.NewParameterService(f.db)
	if _, err := svc.Save(context.Background(), f.project, []run.ParamDef{
		{Key: "CHECK", Type: run.ParamTypeBoolean, AllowPreset: true},
	}); err != nil {
		t.Fatal(err)
	}
	handler := New(testWebFSAuth(), configSessionAuth{store: auth.NewSessionStore(f.db)},
		WithParameters(svc), WithConfigManagement(f.db, nil, false))
	path := "/api/projects/" + f.project + "/parameter-presets"
	fetch := configAdminRequest(handler, sess, http.MethodGet, path, "", "", false)
	if fetch.Code != 200 {
		t.Fatal(fetch.Code, fetch.Body.String())
	}
	revision := fetch.Header().Get("X-Config-Revision")
	if revision == "" {
		t.Fatal("missing list revision")
	}
	const valid = `{"name":"Default","values":{"CHECK":"true"}}`
	for _, tc := range []struct {
		revision string
		csrf     bool
		want     int
	}{
		{revision, false, 403}, {"", true, 428}, {"cfg-1", true, 409},
	} {
		out := configAdminRequest(handler, sess, http.MethodPut, path, valid, tc.revision, tc.csrf)
		if out.Code != tc.want {
			t.Fatal(out.Code, out.Body.String())
		}
	}
	invalid := configAdminRequest(handler, sess, http.MethodPut, path, `{"name":"Bad","values":{"CHECK":"unapproved-value"}}`, revision, true)
	if invalid.Code != 422 || strings.Contains(invalid.Body.String(), "unapproved-value") {
		t.Fatal(invalid.Code, invalid.Body.String())
	}
	saved := configAdminRequest(handler, sess, http.MethodPut, path, valid, revision, true)
	var result struct {
		ID string `json:"id"`
	}
	if saved.Code != 200 || json.Unmarshal(saved.Body.Bytes(), &result) != nil || result.ID == "" {
		t.Fatal(saved.Code, saved.Body.String())
	}
	next := saved.Header().Get("X-Config-Revision")
	if next == "" || next == revision {
		t.Fatal("preset write did not advance the project revision")
	}
	deleted := configAdminRequest(handler, sess, http.MethodDelete, path+"/"+result.ID, "", next, true)
	if deleted.Code != 200 || deleted.Header().Get("X-Config-Revision") == next {
		t.Fatal(deleted.Code, deleted.Body.String())
	}
}

func TestParameterPresetHTTPRunnerPermissionScope(t *testing.T) {
	f := newTenantAuxFixture(t)
	f.setGrants(true)
	if got := f.request("GET", "/api/projects/p/parameter-presets", ""); got.Code != 403 {
		t.Fatal("pipeline read only granted preset access", got.Code, got.Body.String())
	}
	f.grant(true, true)
	if got := f.request("GET", "/api/projects/p/parameter-presets", ""); got.Code != 200 {
		t.Fatal("editor could not list presets", got.Code, got.Body.String())
	}
	svc := run.NewParameterService(f.db)
	if _, err := svc.Save(f.ctx, "p", []run.ParamDef{{Key: "CHECK", Type: run.ParamTypeBoolean, AllowPreset: true}}); err != nil {
		t.Fatal(err)
	}
	version, err := configstate.ReadRevision(f.ctx, f.db, "p")
	if err != nil {
		t.Fatal(err)
	}
	edited := configstate.WithMutation(f.ctx, &version, true, &configstate.MutationResult{})
	if _, err := svc.(run.ParameterPresetService).SavePreset(edited, "p", run.ParameterPreset{
		Name: "Shared", Values: map[string]string{"CHECK": "true"},
	}); err != nil {
		t.Fatal("start permission should not be needed to manage presets", err)
	}
	if err := run.AuthorizeManualStart(f.ctx, run.New(f.db), "p"); !errors.Is(err, tenancy.ErrForbidden) {
		t.Fatal("preset management allowed a start", err)
	}
	ctx := context.Background()
	admin, err := tenancy.NewAccounts(f.db).Login(ctx, "admin", "auxiliary-admin-password")
	if err != nil {
		t.Fatal(err)
	}
	var team, id string
	var revision uint64
	if err := f.db.QueryRow("SELECT default_team_id FROM access_control WHERE id=1").Scan(&team); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow("SELECT id,revision FROM access_roles WHERE tenant_id=? AND name='Auxiliary'", team).Scan(&id, &revision); err != nil {
		t.Fatal(err)
	}
	scope := authz.Scope{Kind: authz.ScopeSelected, ProjectIDs: []string{"p"}}
	if _, err := tenancy.NewRepository(f.db).SaveRole(ctx, admin.Actor, team, id, tenancy.RoleInput{
		Name: "Auxiliary", ExpectedRevision: revision, Pages: []string{"page.runs"},
		Grants: []authz.Grant{{Action: "run.read", Scope: scope}, {Action: "run.start", Scope: scope}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/api/projects/p/parameter-presets", 200},
		{"GET", "/api/projects/outside/parameter-presets", 403},
		{"GET", "/api/projects/foreign/parameter-presets", 403},
		{"PUT", "/api/projects/p/parameter-presets", 403},
		{"DELETE", "/api/projects/p/parameter-presets/opaque-id", 403},
	} {
		got := f.request(tc.method, tc.path, `{"name":"Default","values":{"CHECK":"true"}}`)
		if got.Code != tc.want {
			t.Fatal(tc, got.Code, got.Body.String())
		}
	}
}
