package agentpool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/agentwire"
	"github.com/huangchengsir/pipewright/internal/maintenance"
	"github.com/huangchengsir/pipewright/internal/runretry"
	"github.com/huangchengsir/pipewright/internal/storetest"
)

func TestOrphanResetAndReconfigure(t *testing.T) {
	s := New(storetest.OpenDB(t), true)
	n, _ := enroll(t, s, team, "secret-pool")
	p := selectPool(t, s, "app", n)
	sql := func(q string) {
		t.Helper()
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	sql(`UPDATE delivery_records SET team_id='former' WHERE area='agent_policy'`)
	sql(`INSERT INTO project_runners(project_id,runner_server_id,created_at,updated_at) VALUES('app','unknown','old','old')`)
	if _, err := s.Resolve(t.Context(), p.Project); !errors.Is(err, ErrChanged) {
		t.Fatal("execution allowed")
	}
	statusOf := func() status { return mustHandle(t, s, team, p.Project, "status", input{}).(status) }
	current := statusOf()
	data, _ := json.Marshal(current)
	if !current.Orphaned || !current.CanReset || bytes.Contains(data, []byte(n.Pool)) || bytes.Contains(data, []byte("former")) {
		t.Fatal("orphan status")
	}
	reject := func(action string, in input) {
		t.Helper()
		b, _ := json.Marshal(in)
		if _, err := s.Handle(t.Context(), team, p.Project, action, b); err == nil {
			t.Fatal("unsafe reset")
		}
	}
	reject("clear", input{Revision: 1})
	reject("clear", input{Revision: 2, ResetOrphan: true})
	reject("configure", input{Revision: 1, Selection: n.Selection})
	sql(`INSERT INTO pipeline_runs(id,project_id,status,created_at) VALUES('job','app','running','old')`)
	reject("clear", input{Revision: 1, ResetOrphan: true})
	sql(`UPDATE pipeline_runs SET status='success' WHERE id='job'`)
	current = mustHandle(t, s, team, p.Project, "clear", input{Revision: 1, ResetOrphan: true}).(status)
	var count int
	if s.db.QueryRow("SELECT COUNT(*) FROM project_runners WHERE project_id='app'").Scan(&count) != nil || count != 0 || current.Orphaned || current.Revision != 2 || current.Pool != "" {
		t.Fatal("not explicitly reset to local")
	}
	sql(`UPDATE delivery_records SET team_id='former' WHERE area='agent_policy'`)
	if statusOf().Orphaned {
		t.Fatal("tombstone treated as active")
	}
	s.SetRuntimeAvailable(false)
	if statusOf().Enabled {
		t.Fatal("runtime currently unavailable")
	}
	reject("configure", input{Revision: 2, Selection: n.Selection})
	s.SetRuntimeAvailable(true)
	next := mustHandle(t, s, team, p.Project, "configure", input{Revision: 2, Selection: n.Selection}).(status)
	if next.Pool != n.Pool || next.Revision != 3 || next.Orphaned {
		t.Fatal("cleared policy prevented reconfiguration")
	}
	reject("clear", input{Revision: 3, ResetOrphan: true})
	sql(`INSERT INTO project_runners(project_id,runner_server_id,created_at,updated_at) VALUES('app','deleted','old','old')`)
	if !statusOf().Orphaned {
		t.Fatal("missing SSH not detected")
	}
	if pol, err := s.Resolve(t.Context(), p.Project); err != nil || pol.Pool != n.Pool {
		t.Fatal("missing SSH should not block current Agent")
	}
	reject("clear", input{Revision: 3})
	mustHandle(t, s, team, p.Project, "clear", input{Revision: 3, ResetOrphan: true})
}

type beforeBody struct {
	io.Reader
	before func()
}

func (r *beforeBody) Read(b []byte) (int, error) {
	if r.before != nil {
		fn := r.before
		r.before = nil
		fn()
	}
	return r.Reader.Read(b)
}
func TestRecheckDeviceAfterBody(t *testing.T) {
	s := New(storetest.OpenDB(t), true)
	n, key := enroll(t, s, team, "red")
	rotate := agentwire.Request{Action: "rotate", Platform: n.Platform, Fingerprint: agentwire.Token()}
	post(t, s, key, agentwire.Request{Action: "rotate", Platform: "linux/arm64", Fingerprint: agentwire.Token()}, 409)
	req := httptest.NewRequest("POST", "https://self/api/agent/v1", &beforeBody{bytes.NewBufferString(`{"Action":"finish"}`), func() { post(t, s, key, rotate, 200) }})
	req.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatal("old identity accepted")
	}
	pending, err := s.getNode(t.Context(), team, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	rotate.Fingerprint = agentwire.Token()
	if _, err = s.message(t.Context(), team, pending, rotate); err == nil {
		t.Fatal("pending rotation")
	}
}

func TestMaintenanceAllowsReceiptAndRejectsBadArchive(t *testing.T) {
	s := New(storetest.OpenDB(t), true)
	n, key := enroll(t, s, team, "red")
	p := selectPool(t, s, "app", n)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	workspace := filepath.Join(t.TempDir(), "job")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	inputArchive, err := agentwire.Pack(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	queued := make(chan struct{}, 1)
	go func() {
		_, err := s.Execute(ctx, p, "run", 1, agentwire.Job{Image: "test", Command: []string{"sh", "-c", "true"}, Workdir: "/workspace", Workspace: inputArchive}, workspace, func(string, string) { queued <- struct{}{} })
		done <- err
	}()
	select {
	case <-queued:
	case <-ctx.Done():
		t.Fatal("no queued task")
	}
	pair := mustHandle(t, s, team, "", "pair", input{Selection: n.Selection, Name: "pending", Slots: 1}).(Pairing)
	if err := maintenance.Fence(ctx, s.db, "before"); err != nil {
		t.Fatal(err)
	}
	post(t, s, pair.Code, agentwire.Request{Action: "enroll", Platform: n.Platform, Fingerprint: agentwire.Token()}, 503)
	if out := post(t, s, key, agentwire.Request{Action: "poll"}, 200); out.Job != nil {
		t.Fatal("new assignment during maintenance")
	}
	if err := maintenance.Unfence(ctx, s.db, "before"); err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, s, key)
	req := agentwire.Request{Action: "start", ID: job.ID, Lease: job.Lease}
	post(t, s, key, req, 200)
	rotate := agentwire.Request{Action: "rotate", Platform: n.Platform, Fingerprint: agentwire.Token()}
	post(t, s, key, rotate, 409)
	if err := maintenance.Fence(ctx, s.db, "maintenance"); err != nil {
		t.Fatal(err)
	}
	post(t, s, key, rotate, 503)
	post(t, s, key, agentwire.Request{Action: "poll"}, 200)
	req.Action = "update"
	if post(t, s, key, req, 200).Cancel {
		t.Fatal("heartbeat interrupted")
	}
	req.Action = "finish"
	payload := bytes.Repeat([]byte("invalid"), 512)
	req.Result = &agentwire.Result{Workspace: agentwire.Archive{Bytes: payload, SHA256: agentwire.Digest(payload)}}
	if post(t, s, key, req, 200).Cancel {
		t.Fatal("receipt not acknowledged")
	}
	if err = <-done; !errors.Is(err, runretry.ErrUnknown) {
		t.Fatal("invalid but correctly hashed tar succeeded")
	}
	tasks := mustHandle(t, s, team, "", "list", input{}).(Overview)
	if len(tasks.Tasks) != 1 || tasks.Tasks[0].State != "unknown" || tasks.Tasks[0].Reason != "unverified_output" || tasks.Tasks[0].ResultDigest != "" {
		t.Fatal("unsafe job outcome or leaked slot")
	}
	for _, node := range tasks.Nodes {
		if node.Busy != 0 {
			t.Fatal("leaked slot")
		}
	}
	entries, err := os.ReadDir(filepath.Dir(workspace))
	if err != nil || len(entries) != 1 {
		t.Fatal("staging directory leak")
	}
}
