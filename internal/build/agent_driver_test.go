package build

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/agentpool"
	"github.com/huangchengsir/pipewright/internal/agentwire"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/runner"
	"github.com/huangchengsir/pipewright/internal/storetest"
)

func TestAgentBuildScriptDispatch(t *testing.T) {
	db := storetest.OpenDB(t)
	for _, q := range []string{
		`INSERT INTO credentials (id,name,type,scope,ciphertext,masked_value,created_at,updated_at) VALUES ('cred','test','git_token','',X'00','m','2026-01-01','2026-01-01')`,
		`INSERT INTO projects (id,name,repo_url,default_branch,credential_id,created_at,updated_at) VALUES ('p1','test','https://self/r','main','cred','2026-01-01','2026-01-01')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s := agentpool.New(db, true)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	handle := func(project, action string, data any) any {
		buf, _ := json.Marshal(data)
		out, err := s.Handle(ctx, "__single__", project, action, buf)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	send := func(key string, r agentwire.Request) agentwire.Response {
		data, _ := json.Marshal(r)
		req := httptest.NewRequest("POST", "https://self/api/agent/v1", bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		var res agentwire.Response
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Cancel {
			t.Fatalf("agent action %s: status %d", r.Action, w.Code)
		}
		return res
	}
	key := agentwire.Token()
	fingerprint := agentwire.Digest([]byte(key))
	pair := handle("", "pair", agentpool.Node{Selection: agentpool.Selection{Pool: "red", Platform: "linux/amd64"}, Name: "build", Slots: 1}).(agentpool.Pairing)
	send(pair.Code, agentwire.Request{Action: "enroll", Fingerprint: fingerprint, Platform: "linux/amd64"})
	key = pair.ID + "." + key
	n := handle("", "list", struct{}{}).(agentpool.Overview).Nodes[0]
	handle("", "approve", n)
	legacy := runner.New(db, nil)
	if _, err := legacy.Save(ctx, "p1", "ssh-id"); err != nil {
		t.Fatal(err)
	}
	local := &recordingDriver{}
	b := newRemoteTestBuilder(local)
	WithAgentPool(s)(b)
	target := &fakeRemoteTarget{}
	executor := NewStageExecutorWithRunner(b, nil, legacy, target)
	job := scriptJob("build", "alpine", "echo test > result.jar")
	job.ID = "job1"
	job.Config["artifactPath"] = "result.jar"
	stage := scriptStage(job)
	r := &run.Run{ID: "run1", ProjectID: "p1", Trigger: run.Trigger{Branch: "main"}}
	if err := executor(ctx, r, stage, &fakeReporter{}); err != nil || len(target.cmds) == 0 {
		t.Fatalf("SSH before pool selection: %v", err)
	}
	original := len(target.cmds)
	handle("p1", "configure", n.Selection)
	if _, err := legacy.Save(ctx, "p1", ""); err == nil {
		t.Fatal("legacy selection overwritten")
	}
	rep := &fakeReporter{}
	done := make(chan error, 1)
	go func() { done <- executor(ctx, r, stage, rep) }()
	var assigned *agentwire.Job
	for attempt := 0; attempt < 100; attempt++ {
		assigned = send(key, agentwire.Request{Action: "poll"}).Job
		if assigned != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if assigned == nil {
		t.Fatal("dispatch")
	}
	raw, _ := json.Marshal(assigned)
	if bytes.Contains(raw, []byte(gitTokenSecret)) || bytes.Contains(assigned.Workspace.Bytes, []byte(gitTokenSecret)) || !strings.Contains(strings.Join(assigned.Command, " "), "result.jar") {
		t.Fatal("job isolation")
	}
	start := agentwire.Request{Action: "start", ID: assigned.ID, Lease: assigned.Lease}
	send(key, start)
	dir := t.TempDir()
	if err := assigned.Workspace.Extract(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "README.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "result.jar"), []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	output, err := agentwire.Pack(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	start.Action = "finish"
	start.Result = &agentwire.Result{Workspace: output}
	send(key, start)
	if err := <-done; err != nil || len(rep.arts) != 1 || rep.arts[0].Type != "jar" {
		t.Fatalf("artifact response: %v, count %d", err, len(rep.arts))
	}
	WithAgentPool(agentpool.New(db, false))(b)
	if err := executor(ctx, r, stage, &fakeReporter{}); err == nil || local.callCount != 0 || len(target.cmds) != original {
		t.Fatal("silent fallback")
	}
}
