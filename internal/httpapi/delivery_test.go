package httpapi

import (
	"context"
	"encoding/json"
	"github.com/huangchengsir/pipewright/internal/agentpool"
	"github.com/huangchengsir/pipewright/internal/auth"
	"github.com/huangchengsir/pipewright/internal/config"
	"github.com/huangchengsir/pipewright/internal/delivery"
	"github.com/huangchengsir/pipewright/internal/offline"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/sandboxenv"
	"github.com/huangchengsir/pipewright/internal/tenancy"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDeliveryEndpoints(t *testing.T) {
	st := testStoreAuth(t)
	svc := auth.NewService(st.DB, nil)
	if err := svc.Bootstrap("admin", "testpass"); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO credentials (id,name,type,scope,ciphertext,masked_value,created_at,updated_at) VALUES ('p','p','git_token','',X'00','m','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
		`INSERT INTO projects (id,name,repo_url,default_branch,credential_id,created_at,updated_at) VALUES ('p','p','https://self/r','main','p','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
	} {
		if _, err := st.DB.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	agents := agentpool.New(st.DB, true)
	env := sandboxenv.New("", st.DB, project.New(st.DB, nil, nil), nil, nil, nil, nil)
	offlineSvc := offline.New(st.DB, nil, t.TempDir(), nil, func(context.Context, string) error { return nil })
	service := &delivery.Service{DB: st.DB, Agents: agents, Environments: env, Offline: offlineSvc}
	router := New(testWebFSAuth(), svc, WithDelivery(service, agents))
	var cookies []*http.Cookie
	team := ""
	call := func(path, body string, csrf bool, want int) string {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if team != "" {
			req.Header.Set("X-Pipewright-Team", team)
		}
		for _, c := range cookies {
			req.AddCookie(c)
			if csrf && c.Name == cookieCsrf {
				req.Header.Set(headerCsrf, c.Value)
			}
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s: %d want %d", path, res.Code, want)
		}
		if path == "auth/login" {
			cookies = res.Result().Cookies()
		}
		return res.Body.String()
	}
	const listing = `{"payload":{}}`
	const project = `{"projectId":"p","payload":{}}`
	const login = `{"username":"admin","password":"testpass"}`
	call("delivery/agents/list", listing, false, 401)
	call("auth/login", login, false, 200)
	call("delivery/agents/list", listing, false, 403)
	call("agent/v1", listing, true, 403)
	call("delivery/agents/list", project, true, 400)
	call("delivery/agents/list", `{"team":"other","payload":{}}`, true, 400)
	call("delivery/agents/status", `{"projectId":"gone","payload":{}}`, true, 403)
	call("delivery/agents/status", project, true, 200)
	call("delivery/env/list", project, true, 200)
	call("delivery/offline/list", project, true, 200)
	call("delivery/agents/unknown", listing, true, 400)
	body := call("delivery/agents/pair", `{"payload":{"name":"ci","pool":"ci","platform":"linux/amd64","slots":2}}`, true, 200)
	var pair agentpool.Pairing
	if json.Unmarshal([]byte(body), &pair) != nil || pair.Code == "" {
		t.Fatal("missing pairing response")
	}
	list := call("delivery/agents/list", listing, true, 200)
	if !strings.Contains(list, pair.ID) || strings.Contains(list, pair.Code) {
		t.Fatal("incorrect pairing projection")
	}
	for _, area := range []string{"agents", "offline", "env"} {
		if _, err := service.Summary(context.Background(), "p", area); err != nil {
			t.Fatal(area, err)
		}
	}
	repo := tenancy.NewRepository(st.DB)
	ctx := context.Background()
	mode, err := repo.ReconcileMode(ctx, config.MultiTenantMode{Enabled: true, Explicit: true}, true)
	if err != nil {
		t.Fatal(err)
	}
	accounts := tenancy.NewAccounts(st.DB)
	admin, err := accounts.Login(ctx, "admin", "testpass")
	if err != nil {
		t.Fatal(err)
	}
	team, err = repo.CreateTeam(ctx, "team")
	if err != nil {
		t.Fatal(err)
	}
	router = New(testWebFSAuth(), tenancy.NewAuthenticator(accounts, mode.Epoch), WithTenancyAccounts(accounts), WithDelivery(service, agents))
	cookies = nil
	call("auth/login", login, false, 200)
	if strings.Contains(call("delivery/agents/list", listing, true, 200), pair.ID) {
		t.Fatal("cross-team leak")
	}
	employee, err := accounts.Create(ctx, admin.Actor, tenancy.CreateUserInput{Username: "test-alice", DisplayName: "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	cookies = nil
	creds, _ := json.Marshal(map[string]string{"username": "test-alice", "password": employee.Password})
	call("auth/login", string(creds), false, 200)
	password, _ := json.Marshal(map[string]string{"currentPassword": employee.Password, "newPassword": "updated-employee-password"})
	call("access/self/password", string(password), true, 200)
	cookies = nil
	call("auth/login", `{"username":"test-alice","password":"updated-employee-password"}`, false, 200)
	call("delivery/agents/list", listing, true, 403)
	for _, path := range []string{"agents/configure", "env/list", "env/renew", "env/cleanup", "env/create", "offline/list", "offline/download", "offline/create", "offline/receipt"} {
		call("delivery/"+path, project, true, 403)
	}
}
