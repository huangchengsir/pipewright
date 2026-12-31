package sandboxenv

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/huangchengsir/pipewright/internal/maintenance"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/deliverydb"
	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

func testScope() Scope {
	node := Node{Name: "web", Project: "app", Commit: strings.Repeat("a", 40), Ref: "branch:main", Image: "registry.internal/app@sha256:" + strings.Repeat("b", 64), Port: 8080, Health: "/ready", Data: "/data", UID: 1001, Depends: []string{"db"}, Limits: Limits{100, 128, 64}}
	db := node
	db.Project = ""
	db.Commit = ""
	db.Ref = ""
	db.Name = "db"
	db.Depends = nil
	db.Health = "tcp"
	peer := node
	peer.Name = "api"
	peer.Project = "backend"
	spec := Spec{ID: "shop", Name: "Shop", Product: "product", Entry: "web", MaxHours: 48, Services: []Definition{{Node: node}, {Node: peer}, {Node: db}}}
	return Scope{Team: "team", Project: "app", Target: Target{Provider: "docker", Identity: "daemon"}, Budget: Limits{1000, 1024, 512}, MaxInstances: 2, Templates: []Spec{spec}}
}
func TestConfigValidation(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*Spec)
	}{
		{"ok", nil},
		{"cycle", func(m *Spec) { m.Services[2].Depends = []string{"api"} }},
		{"missing", func(m *Spec) { m.Services[0].Depends = []string{"cache"} }},
		{"duplicate", func(m *Spec) { m.Services[1].Name = "web" }},
		{"cross product", func(m *Spec) { m.Product = "" }},
		{"untrusted", func(m *Spec) { m.Services[0].Image = "image:latest" }},
		{"path", func(m *Spec) { m.Services[0].Data = "/data,source=/var/run/docker.sock" }},
		{"probe", func(m *Spec) { m.Services[0].Health = "/../admin" }},
		{"unversioned", func(m *Spec) { m.Services[1].Commit = "" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := testScope()
			if test.mutate != nil {
				test.mutate(&c.Templates[0])
			}
			b, _ := json.Marshal(Config{[]Scope{c}})
			path := filepath.Join(t.TempDir(), "config.json")
			if e := os.WriteFile(path, b, 0600); e != nil {
				t.Fatal(e)
			}
			_, e := loadConfig(path)
			if (e == nil) != (test.mutate == nil) {
				t.Fatalf("config err = %v", e)
			}
		})
	}
}

type fake struct {
	sync.Mutex
	created, removed []string
	failProbe        string
	shared           bool
}

func (f *fake) binding() string                     { return "provider" }
func (f *fake) check(context.Context, []Node) error { return nil }
func (f *fake) foundation(id string, _ []Node, _ string) []Resource {
	return []Resource{resource("network", id, "")}
}
func (f *fake) workload(id string, n Node) Resource {
	return resource("container", id+"-"+n.Name, n.Name)
}
func (f *fake) create(_ context.Context, id string, r Resource, _ Node, _ Limits) (string, error) {
	f.Lock()
	defer f.Unlock()
	f.created = append(f.created, r.Name)
	return digest([]string{id, r.Name}), nil
}
func (f *fake) ready(_ context.Context, _ string, _ Resource, n Node) (string, error) {
	if f.failProbe == n.Name {
		return "", errHealth
	}
	return "http://" + n.Name, nil
}
func (f *fake) remove(_ context.Context, id string, r Resource) error {
	f.Lock()
	defer f.Unlock()
	if r.ID != digest([]string{id, r.Name}) {
		return errIdentity
	}
	if f.shared && r.Service == "db" {
		return errShared
	}
	f.removed = append(f.removed, r.Name)
	return nil
}
func harness(t *testing.T) (*Service, *fake, Scope, input) {
	t.Helper()
	c := testScope()
	fake := &fake{}
	s := New("", storetest.OpenDB(t), nil, nil, nil, nil, nil)
	s.scopes = []Scope{c}
	s.provider = func(context.Context, Target) (provider, error) { return fake, nil }
	s.access = func(context.Context, Scope, Template, string) error { return nil }
	s.resolve = func(ctx context.Context, id, ref string) (string, error) {
		if ref != "branch:main" {
			return "", errRef
		}
		return strings.Repeat("a", 40), nil
	}
	return s, fake, c, input{Template: "shop", Name: "shop", Revision: c.view(c.Templates[0]).Revision, Hours: 12, Request: "request001"}
}
func invoke(s *Service, c Scope, action string, in input) (any, error) {
	b, _ := json.Marshal(in)
	return s.Handle(context.Background(), c.Team, c.Project, action, b)
}
func success(t *testing.T, s *Service, c Scope, action string, in input) any {
	t.Helper()
	v, e := invoke(s, c, action, in)
	if e != nil {
		t.Fatalf("%s: %v", action, e)
	}
	return v
}
func wait(t *testing.T, s *Service, c Scope, id, status string) Instance {
	t.Helper()
	until := time.Now().Add(8 * time.Second)
	var latest Instance
	for time.Now().Before(until) {
		rows, e := s.states(context.Background(), c)
		if e != nil {
			t.Fatal(e)
		}
		for _, r := range rows {
			if r.ID == id {
				latest = r.Instance
				if r.Status == status {
					return latest
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("wanted %s, latest %+v", status, latest)
	return latest
}
func launch(t *testing.T, s *Service, c Scope, in input) Instance {
	t.Helper()
	plan := success(t, s, c, "preview", in).(Plan)
	in.Digest = plan.Digest
	result := success(t, s, c, "create", in).(Instance)
	if success(t, s, c, "create", in).(Instance).ID != result.ID {
		t.Fatal("duplicate instance")
	}
	return result
}
func TestTwoTeamsAndCleanup(t *testing.T) {
	s, f, c, in := harness(t)
	other := c
	other.Team = "another"
	s.scopes = append(s.scopes, other)
	first := launch(t, s, c, in)
	second := launch(t, s, other, in)
	a := wait(t, s, c, first.ID, "ready")
	b := wait(t, s, other, second.ID, "ready")
	if a.ID == b.ID || len(a.Resources) != 4 || b.Resources[0].ID == a.Resources[0].ID || a.Resources[1].Service != "db" || a.Entry != "http://web" {
		t.Fatal("invalid environments", a, b)
	}
	if _, e := invoke(s, other, "cleanup", input{ID: a.ID, Revision: a.Revision}); e == nil {
		t.Fatal("cross team cleanup")
	}
	next := success(t, s, c, "renew", input{ID: a.ID, Revision: a.Revision, Hours: 12}).(Instance)
	if !next.Expires.Equal(a.Expires.Add(12 * time.Hour)) {
		t.Fatal(next.Expires)
	}
	if _, e := invoke(s, c, "cleanup", input{ID: a.ID, Revision: a.Revision}); !errors.Is(e, deliverydb.ErrConflict) {
		t.Fatal("stale cleanup", e)
	}
	f.shared = true
	success(t, s, c, "cleanup", input{ID: a.ID, Revision: next.Revision})
	held := wait(t, s, c, a.ID, "retained")
	if held.Reason != errShared.Error() || held.Entry != "" {
		t.Fatal(held)
	}
	f.Lock()
	f.shared = false
	f.Unlock()
	success(t, s, c, "cleanup", input{ID: a.ID, Revision: held.Revision})
	wait(t, s, c, a.ID, "removed")
	f.Lock()
	defer f.Unlock()
	if !slices.Equal(f.removed, []string{prefix(a.ID) + "-web", prefix(a.ID) + "-api", prefix(a.ID) + "-db", prefix(a.ID)}) {
		t.Fatal(f.removed)
	}
	instances := success(t, s, other, "list", input{}).(listing).Instances
	if len(instances) != 1 || instances[0].Status != "ready" {
		t.Fatal(instances)
	}
}
func TestPreflightDoesNotReserveOnFailure(t *testing.T) {
	s, f, c, in := harness(t)
	in.Refs = map[string]string{"web": "branch:missing"}
	if _, e := invoke(s, c, "preview", in); !errors.Is(e, errRef) {
		t.Fatal(e)
	}
	in.Refs = nil
	in.Digest = success(t, s, c, "preview", in).(Plan).Digest
	s.resolve = func(context.Context, string, string) (string, error) { return strings.Repeat("e", 40), nil }
	if _, e := invoke(s, c, "create", in); !errors.Is(e, errArtifact) {
		t.Fatal(e)
	}
	in.Refs = map[string]string{"web": "artifact", "api": "artifact"}
	if _, e := invoke(s, c, "create", in); !errors.Is(e, deliverydb.ErrConflict) {
		t.Fatal(e)
	}
	s.scopes[0].Budget.CPU = 1
	if _, e := invoke(s, c, "preview", in); !errors.Is(e, errQuota) {
		t.Fatal(e)
	}
	s.access = func(_ context.Context, _ Scope, v Template, _ string) error {
		if v.Product != "" {
			return tenancy.ErrForbidden
		}
		return nil
	}
	if _, e := invoke(s, c, "create", in); !errors.Is(e, tenancy.ErrForbidden) {
		t.Fatal(e)
	}
	list := success(t, s, c, "list", input{}).(listing)
	if len(list.Templates)+len(list.Instances)+len(f.created) != 0 {
		t.Fatal(list)
	}
}
func TestFailedDependencyAndExpiry(t *testing.T) {
	s, f, c, in := harness(t)
	f.failProbe = "db"
	v := launch(t, s, c, in)
	failed := wait(t, s, c, v.ID, "failed")
	if len(failed.Resources) != 2 || failed.Reason != errHealth.Error() {
		t.Fatal(failed)
	}
	s.now = func() time.Time { return failed.Expires }
	s.sweep(context.Background())
	wait(t, s, c, v.ID, "removed")
}
func TestUnknownWorkAfterRestart(t *testing.T) {
	s, f, c, _ := harness(t)
	v := state{Instance: Instance{ID: "orphan", Status: "creating", Resources: []Resource{resource("network", "orphan", "")}}, Binding: f.binding()}
	if e := s.save(context.Background(), c, &v); e != nil {
		t.Fatal(e)
	}
	s.sweep(context.Background())
	held := wait(t, s, c, v.ID, "retained")
	success(t, s, c, "cleanup", input{ID: v.ID, Revision: held.Revision})
	wait(t, s, c, v.ID, "retained")
	if len(f.removed) != 0 {
		t.Fatal(f.removed)
	}
}

func TestConcurrentReservationAndLeaseCAS(t *testing.T) {
	s, _, c, in := harness(t)
	c.MaxInstances = 1
	s.scopes = []Scope{c}
	plan := success(t, s, c, "preview", in).(Plan)
	in.Digest = plan.Digest
	type result struct {
		value any
		err   error
	}
	run := func(a, b string, left, right input) result {
		t.Helper()
		ready := make(chan struct{})
		results := make(chan result, 2)
		calls := []struct {
			action string
			args   input
		}{{a, left}, {b, right}}
		for _, call := range calls {
			go func() { <-ready; v, e := invoke(s, c, call.action, call.args); results <- result{v, e} }()
		}
		close(ready)
		one, two := <-results, <-results
		if one.err != nil {
			one, two = two, one
		}
		if one.err != nil || two.err == nil {
			t.Fatalf("wanted single winner, got %v and %v", one.err, two.err)
		}
		if !errors.Is(two.err, deliverydb.ErrConflict) && !errors.Is(two.err, errQuota) {
			t.Fatalf("unexpected loser %v", two.err)
		}
		return one
	}
	other := in
	other.Request = "request002"
	v := run("create", "create", in, other).value.(Instance)
	active := wait(t, s, c, v.ID, "ready")
	req := input{ID: active.ID, Revision: active.Revision, Hours: 1}
	won := run("renew", "cleanup", req, req).value.(Instance)
	if won.Status == "cleaning" {
		wait(t, s, c, won.ID, "removed")
	} else if !won.Expires.Equal(active.Expires.Add(time.Hour)) {
		t.Fatal(won)
	}
}

func TestDocsConfig(t *testing.T) {
	body, e := os.ReadFile("../../docs/sandbox-environments.md")
	if e != nil {
		t.Fatal(e)
	}
	_, sample, ok := strings.Cut(string(body), "```json")
	if !ok {
		t.Fatal("missing config example")
	}
	sample, _, _ = strings.Cut(sample, "```")
	path := filepath.Join(t.TempDir(), "sample.json")
	if e = os.WriteFile(path, []byte(sample), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = loadConfig(path); e != nil {
		t.Fatal(e)
	}
}

func TestMaintenanceBlocksSandboxMutations(t *testing.T) {
	s, _, c, in := harness(t)
	ctx := context.Background()
	in.Digest = success(t, s, c, "preview", in).(Plan).Digest
	if e := maintenance.Drain(ctx, s.db, "migration"); e != nil {
		t.Fatal(e)
	}
	if _, e := invoke(s, c, "create", in); e == nil {
		t.Fatal("provision during drain")
	}
	if rows, e := s.states(ctx, c); e != nil || len(rows) > 0 {
		t.Fatal(e)
	}
	if e := maintenance.Unfence(ctx, s.db, "migration"); e != nil {
		t.Fatal(e)
	}
	created := launch(t, s, c, in)
	ready := wait(t, s, c, created.ID, "ready")
	if e := maintenance.Drain(ctx, s.db, "migration"); e != nil {
		t.Fatal(e)
	}
	if _, e := invoke(s, c, "cleanup", input{ID: ready.ID, Revision: ready.Revision}); e == nil {
		t.Fatal("cleanup during drain")
	}
	wait(t, s, c, ready.ID, "ready")
}
