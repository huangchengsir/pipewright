package httpapi

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/huangchengsir/pipewright/internal/trigger"
)

type diagnosticFixture struct {
	trigger.Service
	reads    int
	previews int
}

func (d *diagnosticFixture) Deliveries(_ context.Context, project string, page int) (trigger.DeliveryPage, error) {
	if project != "p" || page != 2 {
		return trigger.DeliveryPage{}, trigger.ErrInvalidPreview
	}
	d.reads++
	return trigger.DeliveryPage{Items: []trigger.DeliveryRecord{{Event: "push", Outcome: "accepted"}}}, nil
}
func (d *diagnosticFixture) SimulatePush(_ context.Context, project string, in trigger.PushInput) (trigger.RuleResult, error) {
	if project != "p" || in.Branch != "main" {
		return trigger.RuleResult{}, trigger.ErrInvalidPreview
	}
	d.previews++
	return trigger.RuleResult{Outcome: "accepted", PathCheck: "match"}, nil
}
func TestTriggerDiagnosticsTransport(t *testing.T) {
	d := &diagnosticFixture{}
	r := chi.NewRouter()
	r.Get("/{id}/deliveries", triggerDiagnostics(d))
	r.Post("/{id}/simulate", triggerDiagnostics(d))
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", "/p/deliveries?page=2", "", 200},
		{"GET", "/p/deliveries?page=oops", "", 400},
		{"GET", "/p/deliveries?page=0", "", 422},
		{"POST", "/p/simulate", `{"branch":"main","files":["src/app"]}`, 200},
		{"POST", "/p/simulate", `{"branch":"main","extra":true}`, 400},
		{"POST", "/p/simulate", `{"branch":"main"}{}`, 400},
		{"POST", "/p/simulate", `{"branch":"main","files":["` + strings.Repeat("x", 65536) + `"]}`, 400},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %d", tc.path, w.Code)
		}
	}
	if d.reads != 1 || d.previews != 1 {
		t.Fatal(d.reads, d.previews)
	}
}
