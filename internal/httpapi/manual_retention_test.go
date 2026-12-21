package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/artifactstore"
	"github.com/huangchengsir/pipewright/internal/auth"
	"github.com/huangchengsir/pipewright/internal/retention"
	"github.com/huangchengsir/pipewright/internal/storetest"
)

func TestCleanupHTTPRequiresSessionCSRFAndConfirmation(t *testing.T) {
	db := storetest.OpenDB(t)
	ctx := context.Background()
	authn := auth.NewService(db, nil)
	if err := authn.Bootstrap("admin", "fixture-password"); err != nil {
		t.Fatal(err)
	}
	art, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ref, size, err := art.Put(strings.NewReader("fixture JAR bytes"))
	if err != nil {
		t.Fatal(err)
	}
	execute := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	execute(`INSERT INTO credentials(id,name,type,scope,ciphertext,masked_value,created_at,updated_at)
		VALUES('credential','fixture','git_token','',X'00','masked','old','old')`)
	execute(`INSERT INTO projects(id,name,repo_url,default_branch,credential_id,created_at,updated_at)
		VALUES('project','fixture','https://git.example.invalid/fixture.git','main','credential','old','old')`)
	execute(`INSERT INTO pipeline_runs(id,project_id,status,trigger_type,created_at)
		VALUES('run-fixture','project','success','manual','2025-01-01T00:00:00Z')`)
	execute(`INSERT INTO run_artifacts(id,run_id,type,name,reference,size_bytes,metadata_json,created_at)
		VALUES('jar-fixture','run-fixture','jar','fixture.jar',?,?,'{"stored":true}','2025-01-01T00:00:00Z')`, ref, size)
	router := New(testWebFSAuth(), authn, WithRetention(retention.NewService(db).WithManualResources(art, nil)))
	login := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"admin","password":"fixture-password"}`))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(login, request)
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d", login.Code)
	}
	requestWith := func(method, path, body string, session, csrf bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if session {
			for _, cookie := range login.Result().Cookies() {
				req.AddCookie(cookie)
				if csrf && cookie.Name == cookieCsrf {
					req.Header.Set(headerCsrf, cookie.Value)
				}
			}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	body := `{"runIds":["run-fixture"],"confirmed":true}`
	actual := []int{
		requestWith("POST", "/api/retention/cleanup", body, false, false).Code,
		requestWith("POST", "/api/retention/cleanup", body, true, false).Code,
		requestWith("POST", "/api/retention/cleanup", `{"runIds":["run-fixture"]}`, true, true).Code,
		requestWith("GET", "/api/retention/cleanup-preview?runId=run-fixture", "", true, false).Code,
	}
	if actual[0] != 401 || actual[1] != 403 || actual[2] != 400 || actual[3] != 200 || !art.Has(ref) {
		t.Fatalf("cleanup authorization and preview: %v", actual)
	}
	done := requestWith("POST", "/api/retention/cleanup", body, true, true)
	var receipt struct{ Runs []retention.CleanupResult }
	if done.Code != 200 || json.Unmarshal(done.Body.Bytes(), &receipt) != nil ||
		len(receipt.Runs) != 1 || !receipt.Runs[0].Deleted || art.Has(ref) {
		t.Fatalf("cleanup: %d %s", done.Code, done.Body.String())
	}
}
