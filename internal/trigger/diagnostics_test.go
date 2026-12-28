package trigger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/huangchengsir/pipewright/internal/vault"
	"strings"
	"testing"
)

func TestDiagnosticsReadOnly(t *testing.T) {
	db, _ := testDB(t)
	ctx := context.Background()
	svc := New(db, vault.New(db, testMasterKey()))
	api := svc.(Diagnostics)
	p := seedProject(t, db)
	other := seedProject(t, db)
	if _, e := api.SimulatePush(ctx, p, PushInput{Branch: "main"}); !errors.Is(e, ErrNotFound) {
		t.Fatal(e)
	}
	var n int
	if e := db.QueryRow("SELECT COUNT(*) FROM pipeline_triggers").Scan(&n); e != nil || n != 0 {
		t.Fatal(n, e)
	}
	if _, e := svc.Get(ctx, p); e != nil {
		t.Fatal(e)
	}
	if _, e := svc.Save(ctx, p, SaveInput{Events: Events{Push: true}, BranchMappings: []BranchMapping{{BranchPattern: "release/*", Environment: "test"}, {BranchPattern: "release/2", Environment: "other"}}, PathFilters: []string{"backend/**"}, UnmatchedPolicy: PolicyRecord}); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct{ b, f, out, check string }{{"main", "api/a", IgnoredUnmatchedRecorded, "not_reached"}, {"release/2", "docs/guide.md", IgnoredPathNoMatch, "miss"}, {"release/2", "backend/a/b", OutcomeAccepted, "match"}, {"release/2", "", OutcomeAccepted, "unavailable"}} {
		in := PushInput{Branch: tc.b}
		if tc.f != "" {
			in.Files = []string{tc.f}
		}
		result, e := api.SimulatePush(ctx, p, in)
		if e != nil || result.Outcome != tc.out || result.PathCheck != tc.check || tc.check != "not_reached" && result.Pattern != "release/*" {
			t.Fatal(result, e)
		}
	}
	if _, e := api.SimulatePush(ctx, p, PushInput{Branch: "main", Files: make([]string, 101)}); !errors.Is(e, ErrInvalidPreview) {
		t.Fatal(e)
	}
	for _, table := range []string{"webhook_deliveries", "pipeline_runs"} {
		if e := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); e != nil || n != 0 {
			t.Fatal(n, e)
		}
	}
	rc := &Receiver{db: db}
	for i := 0; i < 12; i++ {
		project := p
		if i == 11 {
			project = other
		}
		id, _, e := rc.claim(ctx, project, fmt.Sprintf("private-id-%d", i), eventPush, fmt.Sprintf("release/%d", i), strings.Repeat("a", 40))
		if e != nil {
			t.Fatal(e)
		}
		rc.setOutcome(ctx, id, IgnoredPathNoMatch)
	}
	first, e := api.Deliveries(ctx, p, 1)
	if e != nil || len(first.Items) != 10 || !first.More {
		t.Fatal(first, e)
	}
	second, e := api.Deliveries(ctx, p, 2)
	if e != nil || len(second.Items) != 1 || second.More {
		t.Fatal(second, e)
	}
	all := append(first.Items, second.Items...)
	raw, _ := json.Marshal(all)
	if strings.Contains(string(raw), "private-id") || strings.Contains(string(raw), "release/11") {
		t.Fatal("delivery id or unrelated project exposed")
	}
	for _, r := range first.Items {
		if r.Branch == second.Items[0].Branch {
			t.Fatal("duplicate")
		}
	}
}
