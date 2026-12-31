package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/agentpool"
	"github.com/huangchengsir/pipewright/internal/agentwire"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/delivery"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/runner"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

func TestAgentRunRequiresSeparateProjectGrant(t *testing.T) {
	f := newCompilerFixture(t, nil)
	f.compiler.runners = runner.New(f.db, nil)
	svc := agentpool.New(f.db, true)
	deliverySvc := delivery.Service{DB: f.db, Agents: svc}
	admin := func(project, action string, v any) any {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out, err := deliverySvc.Execute(f.admin, project, "agents", action, raw)
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		return out
	}
	if _, err := deliverySvc.Execute(f.publisher, "", "agents", "list", json.RawMessage("{}")); !errors.Is(err, tenancy.ErrForbidden) {
		t.Fatal("publisher read pool devices")
	}
	selection := agentpool.Selection{Pool: "builders", Platform: "linux/amd64"}
	pair := admin("", "pair", agentpool.Node{Selection: selection, Name: "agent", Slots: 1}).(agentpool.Pairing)
	data, _ := json.Marshal(agentwire.Request{Action: "enroll", Platform: selection.Platform, Fingerprint: agentwire.Token()})
	req := httptest.NewRequest("POST", "https://self/api/agent/v1", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+pair.Code)
	out := httptest.NewRecorder()
	svc.ServeHTTP(out, req)
	if out.Code != 200 {
		t.Fatal("enrollment failed")
	}
	n := admin("", "list", struct{}{}).(agentpool.Overview).Nodes[0]
	admin("", "approve", n)
	before, err := tenancy.ProjectExecutionDigest(f.admin, f.db, f.project)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.compiler.Prepare(f.publisher, f.project, run.Trigger{}); err != nil {
		t.Fatal("enrollment changed existing run", err)
	}
	admin(f.project, "configure", selection)
	after, err := tenancy.ProjectExecutionDigest(f.admin, f.db, f.project)
	if err != nil || before == after {
		t.Fatal("automation approvals still valid after pool change")
	}
	err = configstate.WithWriteTxContext(f.admin, f.db, func(ctx context.Context, _ configstate.DBTX) error {
		return tenancy.ApproveProjectAutomation(ctx, f.db, "trigger", f.project, f.project, after)
	})
	if err != nil {
		t.Fatal(err)
	}
	var body string
	if err = f.db.QueryRow("SELECT permissions_json FROM access_automation_authorizations WHERE source_kind='trigger' AND source_id=?", f.project).Scan(&body); err != nil || !strings.Contains(body, "agent.use") {
		t.Fatal("automation missing agent grant", err)
	}
	if _, err := f.compiler.Prepare(f.publisher, f.project, run.Trigger{}); !errors.Is(err, tenancy.ErrForbidden) {
		t.Fatalf("missing agent.use accepted: %v", err)
	}
	p, err := f.compiler.Prepare(f.admin, f.project, run.Trigger{})
	if err != nil {
		t.Fatal(err)
	}
	frozen := p.Value.(preparedRunAccess)
	if frozen.snapshot.RunnerRefs[agentpool.Ref] != "1" {
		t.Fatal("unfrozen pool")
	}
	for _, grant := range frozen.permissions {
		if grant.Action == "agent.use" && grant.ResourceID == f.project {
			return
		}
	}
	t.Fatal("worker would lose the grant")
}

func TestAgentPolicyAfterTeamActivation(t *testing.T) {
	f := newCompilerFixture(t, nil)
	svc := agentpool.New(f.db, true)
	d := delivery.Service{DB: f.db, Agents: svc}
	id := agentwire.Digest([]byte("agent-policy/" + f.project))
	_, err := f.db.Exec(`INSERT INTO delivery_records(record_id,team_id,area,project_id,revision,payload) VALUES(?,'__single__','agent_policy',?,1,?)`, id, f.project, `{"pool":"previous-team","platform":"linux/amd64"}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(`INSERT INTO project_runners(project_id,runner_server_id,created_at,updated_at) VALUES(?,'former-server','old','old')`, f.project); err != nil {
		t.Fatal(err)
	}
	view, err := d.Execute(f.admin, f.project, "agents", "status", json.RawMessage("{}"))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(view)
	if !bytes.Contains(data, []byte(`"orphaned":true`)) || !bytes.Contains(data, []byte(`"canReset":true`)) || bytes.Contains(data, []byte("previous-team")) {
		t.Fatal("invalid management view")
	}
	legacy, err := runner.New(f.db, nil).Get(f.admin, f.project)
	if err != nil || legacy.RunnerServerID != "" {
		t.Fatal("stale runner data exposed")
	}
	reset := json.RawMessage(`{"revision":1,"resetOrphan":true}`)
	if _, err := d.Execute(f.publisher, f.project, "agents", "clear", reset); !errors.Is(err, tenancy.ErrForbidden) {
		t.Fatal("unprivileged reset")
	}
	if _, err := svc.Resolve(f.admin, f.project); !errors.Is(err, agentpool.ErrChanged) {
		t.Fatal("execution fallback")
	}
	if _, err := d.Execute(f.admin, f.project, "agents", "clear", reset); err != nil {
		t.Fatal(err)
	}
	if p, err := svc.Resolve(f.admin, f.project); err != nil || p.Pool != "" || p.Revision != 2 || p.Team == "__single__" {
		t.Fatal("reset was not persisted for the current team")
	}
}
