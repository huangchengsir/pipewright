package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/auth"
	"github.com/huangchengsir/pipewright/internal/authz"
	"github.com/huangchengsir/pipewright/internal/config"
	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/target"
	"github.com/huangchengsir/pipewright/internal/tenancy"
	"github.com/huangchengsir/pipewright/internal/terminalhttp"
	"github.com/huangchengsir/pipewright/internal/vault"
)

func TestRealTeamSSHAssignmentAndTerminal(t *testing.T) {
	path := os.Getenv("PIPEWRIGHT_TEST_TEAM_SSH_JSON")
	if path == "" {
		t.Skip("isolated SSH fixture not supplied")
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal("cannot open isolated SSH fixture")
	}
	defer file.Close()
	var fixture struct {
		Host, User, HostKey, PrivateKey string
		Port                            int
	}
	if json.NewDecoder(file).Decode(&fixture) != nil || fixture.Host != "127.0.0.1" ||
		fixture.Port < 1 || fixture.Port > 65535 || fixture.User == "" ||
		strings.EqualFold(strings.TrimSpace(fixture.User), "root") ||
		fixture.HostKey == "" || fixture.PrivateKey == "" {
		t.Fatal("invalid isolated SSH fixture")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	db := storetest.OpenDB(t)
	v := vault.New(db, testMasterKey())
	credential, err := v.Create(vault.CreateInput{Name: "Isolated SSH", Type: vault.TypeSSHKey, Secret: fixture.PrivateKey})
	if err != nil {
		t.Fatal("cannot save SSH fixture credential")
	}
	targets := target.New(db, v, nil)
	server, err := targets.Create(ctx, target.CreateInput{Name: "Isolated runner", Host: fixture.Host, Port: fixture.Port, User: fixture.User, CredentialID: credential.ID})
	if err != nil {
		t.Fatal("cannot register SSH fixture server")
	}

	const adminPassword = "local-fixture-admin-password"
	if err := auth.NewService(db, nil).Bootstrap("admin", adminPassword); err != nil {
		t.Fatal(err)
	}
	repo := tenancy.NewRepository(db)
	mode, err := repo.ReconcileMode(ctx, config.MultiTenantMode{Enabled: true, Explicit: true}, true)
	if err != nil {
		t.Fatal(err)
	}
	var team string
	if err := db.QueryRowContext(ctx, `SELECT default_team_id FROM access_control WHERE id=1`).Scan(&team); err != nil {
		t.Fatal(err)
	}
	accounts := tenancy.NewAccounts(db)
	admin, err := accounts.Login(ctx, "admin", adminPassword)
	if err != nil {
		t.Fatal(err)
	}
	var grants []authz.Grant
	for _, action := range []string{"server.inspect", "server.use", "credential.metadata", "credential.use", "server.terminal", "container.inspect"} {
		grants = append(grants, authz.Grant{Action: action, Scope: authz.Scope{Kind: authz.ScopeTeam}})
	}
	role, err := repo.SaveRole(ctx, admin.Actor, team, "", tenancy.RoleInput{
		Name: "Isolated SSH operator", Pages: []string{"page.servers", "page.vault", "page.containers"}, Grants: grants, RequiresSelectedBinding: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	binding := authz.Scope{Kind: authz.ScopeSelected, ResourceRefs: []authz.ResourceRef{
		{Kind: "server", ID: server.ID}, {Kind: "credential", ID: credential.ID},
	}}
	temp, err := accounts.Create(ctx, admin.Actor, tenancy.CreateUserInput{
		Username: "operator", DisplayName: "SSH operator",
		Assignments: []tenancy.MemberAssignment{{TeamID: team, RoleID: role.ID, Scope: binding}},
	})
	if err != nil {
		t.Fatal(err)
	}
	employee, err := accounts.Login(ctx, "operator", temp.Password)
	if err != nil {
		t.Fatal(err)
	}
	employee, err = accounts.ChangePassword(ctx, employee.Token, temp.Password, "local-fixture-operator-password")
	if err != nil {
		t.Fatal(err)
	}

	manager := terminalhttp.New()
	t.Cleanup(manager.Close)
	router := New(testWebFSAuth(), tenancy.NewAuthenticator(accounts, mode.Epoch),
		WithTenancyAccounts(accounts), WithTenancyRepository(repo), WithVault(v), WithServers(targets), WithTerminalHTTP(manager))
	request := func(session tenancy.Session, method, url string, body any, status int) []byte {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal("invalid fixture request")
		}
		r := httptest.NewRequest(method, url, bytes.NewReader(raw)).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Pipewright-Team", team)
		r.Header.Set(headerCsrf, session.CSRFToken)
		r.AddCookie(&http.Cookie{Name: cookieSession, Value: session.Token})
		r.AddCookie(&http.Cookie{Name: cookieCsrf, Value: session.CSRFToken})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s status: got %d, want %d", method, url, w.Code, status)
		}
		if bytes.Contains(w.Body.Bytes(), []byte(fixture.PrivateKey)) || bytes.Contains(w.Body.Bytes(), []byte("PRIVATE KEY-----")) {
			t.Fatal("private SSH key leaked in response")
		}
		return w.Body.Bytes()
	}

	base := "/api/servers/" + server.ID
	assignment := base + "/execution-assignment"
	request(admin, "PUT", assignment, map[string]string{"hostKey": fixture.HostKey}, http.StatusOK)
	var assigned struct {
		Assignment executionAssignmentDTO
	}
	if json.Unmarshal(request(admin, "GET", assignment, nil, http.StatusOK), &assigned) != nil ||
		assigned.Assignment.TeamID != team || assigned.Assignment.HostKey != fixture.HostKey {
		t.Fatal("assigned host fingerprint mismatch")
	}

	var probe serverTestDTO
	if json.Unmarshal(request(employee, "POST", base+"/test", nil, http.StatusOK), &probe) != nil ||
		!probe.OK || strings.TrimSpace(probe.Output) == "" {
		t.Fatal("employee SSH probe did not return host output")
	}

	var opened struct{ ID string }
	terminal := base + "/terminal/sessions"
	body := map[string]string{"requestId": "isolated-team-ssh-terminal", "shell": "/bin/sh"}
	if json.Unmarshal(request(employee, "POST", terminal, body, http.StatusOK), &opened) != nil || opened.ID == "" {
		t.Fatal("employee SSH terminal did not start")
	}
	session := terminal + "/" + opened.ID
	command := "printf 'pw-%s-%s\\n' 'team' 'ssh-ok'\nexit 0\n"
	encoded := base64.StdEncoding.EncodeToString([]byte(command))
	request(employee, "POST", session+"/input", map[string]any{"seq": 1, "data": encoded}, http.StatusNoContent)
	var output bytes.Buffer
	var after int64
	for ctx.Err() == nil {
		var page struct {
			Data   string
			Next   int64
			Closed bool
		}
		url := session + "?after=" + strconv.FormatInt(after, 10)
		if json.Unmarshal(request(employee, "GET", url, nil, http.StatusOK), &page) != nil || page.Next < after {
			t.Fatal("invalid SSH terminal output cursor")
		}
		data, err := base64.StdEncoding.DecodeString(page.Data)
		if err != nil {
			t.Fatal("invalid SSH terminal output")
		}
		output.Write(data)
		after = page.Next
		if strings.Contains(output.String(), "pw-team-ssh-ok") || page.Closed {
			break
		}
	}
	if !strings.Contains(output.String(), "pw-team-ssh-ok") || strings.Contains(output.String(), "PRIVATE KEY-----") {
		t.Fatal("fixed PTY output missing or private key exposure detected")
	}
	request(employee, "DELETE", session, nil, http.StatusNoContent)
}
