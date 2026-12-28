package agentpool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/agentwire"
	"github.com/huangchengsir/pipewright/internal/deliverydb"
	"github.com/huangchengsir/pipewright/internal/runretry"
	"github.com/huangchengsir/pipewright/internal/storetest"
)

const team = "__single__"

func mustHandle(t *testing.T, s *Service, owner, project, action string, in any) any {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.Handle(t.Context(), owner, project, action, raw)
	if err != nil {
		t.Fatalf("%s: %v", action, err)
	}
	return out
}
func post(t *testing.T, s *Service, key string, msg agentwire.Request, want int) agentwire.Response {
	t.Helper()
	b, _ := json.Marshal(msg)
	r := httptest.NewRequest("POST", "https://self/api/agent/v1", bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s: got %d, want %d", msg.Action, w.Code, want)
	}
	var reply agentwire.Response
	if want == 200 && json.Unmarshal(w.Body.Bytes(), &reply) != nil {
		t.Fatal("response")
	}
	return reply
}
func enroll(t *testing.T, s *Service, owner, pool string) (Node, string) {
	t.Helper()
	sel := Selection{Pool: pool, Platform: "linux/amd64", Labels: []string{"jdk"}}
	key := agentwire.Token()
	fingerprint := agentwire.Digest([]byte(key))
	pair := mustHandle(t, s, owner, "", "pair", input{Selection: sel, Name: "worker", Slots: 1}).(Pairing)
	req := agentwire.Request{Action: "enroll", Platform: sel.Platform, Fingerprint: fingerprint}
	post(t, s, pair.Code, req, 200)
	post(t, s, pair.Code, req, 401)
	key = pair.ID + "." + key
	if out := post(t, s, key, agentwire.Request{Action: "poll"}, 200); out.State != "pending" || out.Job != nil {
		t.Fatal("unapproved device")
	}
	n, err := s.getNode(t.Context(), owner, pair.ID)
	if err != nil {
		t.Fatal(err)
	}
	result := mustHandle(t, s, owner, "", "approve", input{ID: n.ID, Revision: n.Revision, Fingerprint: fingerprint}).(Node)
	return result, key
}
func selectPool(t *testing.T, s *Service, project string, n Node) Policy {
	t.Helper()
	_, err := s.db.Exec(`INSERT INTO credentials (id,name,type,scope,ciphertext,masked_value,created_at,updated_at) VALUES (?,?,'git_token','',X'00','m','2026-01-01','2026-01-01')`, project, project)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(`INSERT INTO projects (id,name,repo_url,default_branch,credential_id,created_at,updated_at) VALUES (?,?,'https://self/r','main',?,'2026-01-01','2026-01-01')`, project, project, project)
	if err != nil {
		t.Fatal(err)
	}
	return mustHandle(t, s, team, project, "configure", input{Selection: n.Selection}).(status).Policy
}

func TestEnrollmentAndPolicy(t *testing.T) {
	db := storetest.OpenDB(t)
	s := New(db, true)
	n, key := enroll(t, s, team, "red")
	other, otherKey := enroll(t, s, "another", "red")
	if n.ID == other.ID || key == otherKey {
		t.Fatal("identity collision")
	}
	out := mustHandle(t, s, team, "", "list", input{}).(Overview)
	if len(out.Nodes) != 1 || out.Nodes[0].State != "offline" {
		t.Fatal("scope or heartbeat")
	}
	p := selectPool(t, s, "app", n)
	if p.Version() != "1" {
		t.Fatal("version")
	}
	refs := map[string]string{"serverId": "ssh"}
	if Freeze(t.Context(), db, p.Project, refs) != nil || refs["serverId"] != "" || refs[Ref] != "1" {
		t.Fatal("snapshot")
	}
	disabled := New(db, false)
	if !errors.Is(disabled.Guard(true)(t.Context(), p.Project), ErrDisabled) || !errors.Is(s.Guard(false)(t.Context(), p.Project), ErrDisabled) {
		t.Fatal("execution fallback")
	}
	if err := disabled.Guard(false)(t.Context(), "legacy"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Handle(t.Context(), team, p.Project, "clear", json.RawMessage("{}")); !errors.Is(err, deliverydb.ErrConflict) {
		t.Fatal("stale revision")
	}
	cleared := mustHandle(t, disabled, team, p.Project, "clear", input{Revision: 1}).(status)
	if cleared.Pool != "" || cleared.Revision != 2 {
		t.Fatal("failed to disable")
	}
	rotated := agentwire.Token()
	post(t, s, key, agentwire.Request{Action: "rotate", Platform: n.Platform, Fingerprint: agentwire.Digest([]byte(rotated))}, 200)
	post(t, s, key, agentwire.Request{Action: "poll"}, 401)
	key = n.ID + "." + rotated
	if out := post(t, s, key, agentwire.Request{Action: "poll"}, 200); out.State != "pending" {
		t.Fatal("rotation requires reapproval")
	}
	n = mustHandle(t, s, team, "", "revoke", input{ID: n.ID, Revision: n.Revision + 1}).(Node)
	post(t, s, key, agentwire.Request{Action: "poll"}, 401)
}

func TestPairExpiresAndDoesNotExposeCode(t *testing.T) {
	s := New(storetest.OpenDB(t), true)
	pair := mustHandle(t, s, team, "", "pair", input{Selection: Selection{Pool: "red", Platform: "linux/amd64"}, Name: "agent", Slots: 2}).(Pairing)
	s.now = func() time.Time { return time.Unix(pair.ExpiresAt+1, 0) }
	post(t, s, pair.Code, agentwire.Request{Action: "enroll", Platform: "linux/amd64", Fingerprint: agentwire.Token()}, 409)
	out := mustHandle(t, s, team, "", "list", input{}).(Overview)
	data, _ := json.Marshal(out)
	_, secret, _ := strings.Cut(pair.Code, ".")
	if out.Nodes[0].State != "expired" || bytes.Contains(data, []byte(secret)) || bytes.Contains(data, []byte("codeHash")) {
		t.Fatal("pairing data")
	}
}
func waitJob(t *testing.T, s *Service, key string) *agentwire.Job {
	t.Helper()
	for i := 0; i < 150; i++ {
		if res := post(t, s, key, agentwire.Request{Action: "poll"}, 200); res.Job != nil {
			return res.Job
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no job")
	return nil
}

func TestPoolsLeasesCancellationAndRecovery(t *testing.T) {
	s := New(storetest.OpenDB(t), true)
	red, key := enroll(t, s, team, "red")
	blue, blueKey := enroll(t, s, team, "blue")
	_, foreign := enroll(t, s, "another", "red")
	a := selectPool(t, s, "one", red)
	b := selectPool(t, s, "two", blue)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	inputArchive, err := agentwire.Pack(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var logs []string
	queue := func(ctx context.Context, p Policy, log func(string, string)) <-chan error {
		done := make(chan error, 1)
		workspace := t.TempDir()
		go func() {
			_, err := s.Execute(ctx, p, "run", 1, agentwire.Job{Image: "test", Command: []string{"sh", "-c", "true"}, Workdir: "/workspace", Workspace: inputArchive}, workspace, log)
			done <- err
		}()
		return done
	}
	redDone := queue(ctx, a, func(_, line string) { logs = append(logs, line) })
	blueCtx, cancelBlue := context.WithCancel(ctx)
	defer cancelBlue()
	blueDone := queue(blueCtx, b, nil)
	red = mustHandle(t, s, team, "", "pause", input{ID: red.ID, Revision: red.Revision}).(Node)
	blueJob := waitJob(t, s, blueKey)
	if post(t, s, key, agentwire.Request{Action: "poll"}, 200).Job != nil || post(t, s, foreign, agentwire.Request{Action: "poll"}, 200).Job != nil {
		t.Fatal("paused or cross-team job")
	}
	mustHandle(t, s, team, "", "resume", input{ID: red.ID, Revision: red.Revision})
	job := waitJob(t, s, key)
	start := agentwire.Request{Action: "start", ID: job.ID, Lease: job.Lease}
	if !post(t, s, foreign, start, 200).Cancel || post(t, s, key, start, 200).Cancel || !post(t, s, key, start, 200).Cancel {
		t.Fatal("start replay or incorrect binding")
	}
	stop := agentwire.Request{Action: "start", ID: blueJob.ID, Lease: blueJob.Lease}
	if post(t, s, blueKey, stop, 200).Cancel {
		t.Fatal("failed to start parallel job")
	}
	restarted := New(s.db, true)
	tasks := mustHandle(t, restarted, team, "", "list", input{}).(Overview).Tasks
	if len(tasks) != 2 || tasks[0].State != "unknown" || tasks[1].State != "unknown" {
		t.Fatal("orphaned leases")
	}
	if !post(t, restarted, key, start, 200).Cancel {
		t.Fatal("controller restart accepted old lease")
	}
	start.Action = "update"
	start.Lines = []agentwire.Line{{Stream: "stdout", Text: "unique"}}
	for i := 0; i < 2; i++ {
		if post(t, s, key, start, 200).Cancel {
			t.Fatal("replayed log")
		}
	}
	start.Action = "finish"
	start.Result = &agentwire.Result{Workspace: inputArchive}
	start.Cursor = 1
	stale := start
	stale.Lease = "stale"
	if !post(t, s, key, stale, 200).Cancel || post(t, s, key, start, 200).Cancel || !post(t, s, key, start, 200).Cancel {
		t.Fatal("receipt replay")
	}
	if err = <-redDone; err != nil || len(logs) != 2 || logs[1] != "unique" {
		t.Fatalf("execution or log dedup: %v", err)
	}
	cancelBlue()
	stop.Action = "update"
	if !post(t, s, blueKey, stop, 200).Cancel {
		t.Fatal("cancellation")
	}
	stop.Action = "finish"
	stop.Result = &agentwire.Result{Canceled: true}
	post(t, s, blueKey, stop, 200)
	if err = <-blueDone; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestOfflineLeaseNotRetried(t *testing.T) {
	s := New(storetest.OpenDB(t), true)
	n, key := enroll(t, s, team, "red")
	p := selectPool(t, s, "one", n)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	workspace := t.TempDir()
	go func() {
		_, err := s.Execute(ctx, p, "run", 1, agentwire.Job{Image: "test", Command: []string{"sh", "-c", "true"}, Workdir: "/workspace"}, workspace, nil)
		done <- err
	}()
	job := waitJob(t, s, key)
	post(t, s, key, agentwire.Request{Action: "start", ID: job.ID, Lease: job.Lease}, 200)
	cancel()
	post(t, s, key, agentwire.Request{Action: "finish", ID: job.ID, Lease: job.Lease, Result: &agentwire.Result{Unknown: true}}, 200)
	if err := <-done; !errors.Is(err, runretry.ErrUnknown) {
		t.Fatal(err)
	}
}
