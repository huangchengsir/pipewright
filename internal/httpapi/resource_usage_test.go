package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/pipeline"
)

func TestResourceUsageHTTP(t *testing.T) {
	fixture, _, handler, session, _ := configHTTPFixture(t)
	var credential string
	if err := fixture.db.QueryRow("SELECT credential_id FROM projects WHERE id=?", fixture.project).Scan(&credential); err != nil {
		t.Fatal(err)
	}
	path := "/api/resource-usage/credential/" + credential
	if res := configAdminRequest(handler, nil, http.MethodGet, path, "", "", false); res.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status = %d", res.Code)
	}
	for _, tc := range []struct {
		path string
		code int
	}{
		{path + "?page=0", http.StatusBadRequest},
		{path + "?q=" + strings.Repeat("x", 101), http.StatusBadRequest},
		{"/api/resource-usage/credential/missing", http.StatusNotFound},
		{"/api/resource-usage/unknown/" + credential, http.StatusNotFound},
		{path, http.StatusOK},
	} {
		res := configAdminRequest(handler, session, http.MethodGet, tc.path, "", "", false)
		if res.Code != tc.code {
			t.Fatalf("%s status = %d, want %d: %s", tc.path, res.Code, tc.code, res.Body.String())
		}
		if tc.code != http.StatusOK {
			continue
		}
		var page pipeline.ResourceUsagePage
		if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Items) == 0 || page.Total != len(page.Items) || page.Items[0].Location != "repository" {
			t.Fatalf("unexpected reference page: %#v", page)
		}
		if strings.Contains(res.Body.String(), "SECRET") || strings.Contains(res.Body.String(), "private-script") {
			t.Fatal("response included raw configuration")
		}
	}
}
