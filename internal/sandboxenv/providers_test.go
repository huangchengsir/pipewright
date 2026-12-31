package sandboxenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/previewenv"
	"github.com/huangchengsir/pipewright/internal/project"
)

func TestDockerRemovalRequiresIdentity(t *testing.T) {
	owner := "pw-id"
	id := strings.Repeat("a", 64)
	old := resource("container", "old-name", "web")
	old.ID = id
	for _, same := range []bool{false, true} {
		deleted := false
		d := &docker{run: func(ctx context.Context, args ...string) (string, error) {
			if args[len(args)-1] != id {
				t.Fatalf("mutable target %v", args)
			}
			if args[2] == "inspect" {
				if !same {
					return strings.Repeat("b", 64) + " " + owner, nil
				}
				return id + " " + owner, nil
			}
			deleted = true
			return "", nil
		}}
		e := d.remove(context.Background(), owner, old)
		if deleted != same || (e == nil) != same {
			t.Fatal(same, deleted, e)
		}
	}
}
func TestDockerVolumeAndStorageChecks(t *testing.T) {
	owner := "pw-123"
	r := resource("volume", owner+"-web", "web")
	vol := volume{Name: r.Name, CreatedAt: "2026-12-01", Driver: "local", Labels: map[string]string{ownerLabel: owner, "pipewright.receipt": "receipt"}, Options: map[string]string{"type": "tmpfs"}}
	r.ID = digest(vol)
	shared := true
	d := &docker{run: func(ctx context.Context, args ...string) (string, error) {
		if args[1] == "ps" {
			if shared {
				return "other", nil
			}
			return "", nil
		}
		if args[2] == "inspect" {
			v, _ := json.Marshal(vol)
			return string(v), nil
		}
		t.Fatalf("unexpected write %v", args)
		return "", nil
	}}
	if e := d.remove(context.Background(), owner, r); !errors.Is(e, errShared) {
		t.Fatal(e)
	}
	shared = false
	vol.Labels["pipewright.receipt"] = "replacement"
	if e := d.remove(context.Background(), owner, r); !errors.Is(e, errIdentity) {
		t.Fatal(e)
	}
}
func TestDockerUsesDedicatedNetworkAndPreloadedImage(t *testing.T) {
	ctx := context.Background()
	owner := "pw-123"
	n := testScope().Templates[0].Services[0].Node
	r := resource("volume", owner+"-web", "web")
	v := volume{Name: r.Name, CreatedAt: "created", Driver: "local", Labels: map[string]string{ownerLabel: owner, "pipewright.receipt": "uuid"}, Options: map[string]string{"type": "tmpfs"}}
	r.ID = digest(v)
	net := resource("network", owner, "")
	net.ID = strings.Repeat("b", 64)
	ctx = context.WithValue(ctx, receiptsKey{}, []Resource{net, r})
	id := strings.Repeat("c", 64)
	d := &docker{run: func(_ context.Context, args ...string) (string, error) {
		switch args[1] {
		case "volume":
			body, _ := json.Marshal(v)
			return string(body), nil
		case "ps":
			return "", nil
		case "create":
			for _, flag := range []string{"--pull=never", "--read-only", "--cap-drop=ALL", net.ID, n.Image, "type=volume,source=" + r.Name + ",target=/data,volume-nocopy"} {
				if !slices.Contains(args, flag) {
					t.Fatalf("missing %s: %v", flag, args)
				}
			}
			return id, nil
		case "start":
			if args[2] != id {
				t.Fatal(args)
			}
			return id, nil
		case "container":
			return id + " " + owner + " true " + owner + " 172.19.0.3", nil
		case "-q":
			if args[0] != "curl" || args[len(args)-1] != "http://172.19.0.3:8080/ready" {
				t.Fatal(args)
			}
			return "200", nil
		default:
			t.Fatal(args)
			return "", nil
		}
	}}
	w := d.workload(owner, n)
	var e error
	w.ID, e = d.create(ctx, owner, w, n, n.Limits)
	if e != nil || w.ID != id {
		t.Fatal(e, w)
	}
	if url, e := d.ready(ctx, owner, w, n); e != nil || url != "http://172.19.0.3:8080" {
		t.Fatal(e, url)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestKubePolicyAndPreconditions(t *testing.T) {
	owner := "pw-123"
	n := testScope().Templates[0].Services[0].Node
	token := filepath.Join(t.TempDir(), "token")
	if e := os.WriteFile(token, []byte("fixture"), 0600); e != nil {
		t.Fatal(e)
	}
	k := &kube{target: Target{Provider: "kubernetes", Identity: "cluster", Cluster: &Cluster{URL: "https://test.invalid", Token: token, Ingress: "ingress"}}}
	isolated := false
	deleted := false
	k.client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		body := `{"metadata":{"uid":"same","resourceVersion":"43","labels":{"pipewright.sandbox":"pw-123"}}}`
		status := 200
		if req.URL.Path == "/api/v1/namespaces/kube-system" {
			stamp := "disabled"
			if isolated {
				stamp = "enforced"
			}
			body = fmt.Sprintf(`{"metadata":{"uid":"cluster","labels":{"pipewright.io/sandbox-isolation":"%s"}}}`, stamp)
		} else if req.Method == "DELETE" {
			var data struct {
				Preconditions struct{ UID, ResourceVersion string }
			}
			if e := json.NewDecoder(req.Body).Decode(&data); e != nil || data.Preconditions.UID != "same" || data.Preconditions.ResourceVersion != "43" {
				t.Fatal("preconditions missing")
			}
			deleted = true
		} else if deleted {
			status = 404
			body = ""
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	ctx := context.Background()
	if e := k.check(ctx, []Node{n}); e == nil {
		t.Fatal("cluster isolation was not verified")
	}
	isolated = true
	if e := k.check(ctx, []Node{n}); e != nil {
		t.Fatal(e)
	}
	pod := k.workload(owner, n)
	manifest, e := k.manifest(owner, pod, n, n.Limits)
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(manifest)
	for _, required := range []string{`"runAsNonRoot":true`, `"imagePullPolicy":"Never"`, `"automountServiceAccountToken":false`, `"emptyDir"`, `"allowPrivilegeEscalation":false`} {
		if !strings.Contains(string(raw), required) {
			t.Fatal(required)
		}
	}
	pod.ID = "changed"
	if e := k.remove(ctx, owner, pod); !errors.Is(e, errIdentity) || deleted {
		t.Fatal("deleted replacement")
	}
	pod.ID = "same"
	if e := k.remove(ctx, owner, pod); e != nil || !deleted {
		t.Fatal(e)
	}
}

// An operator must explicitly select a dedicated disposable provider. Never
// use the production configuration path or enable this test by default.
func TestProviderIntegration(t *testing.T) {
	path := os.Getenv("PIPEWRIGHT_SANDBOX_TEST_CONFIG")
	if path == "" || os.Getenv("PIPEWRIGHT_SANDBOX_TEST_DISPOSABLE") != "yes" {
		t.Skip("dedicated disposable test provider is not configured")
	}
	cfg, e := loadConfig(path)
	if e != nil || len(cfg.Scopes) != 1 {
		t.Fatal("invalid test config")
	}
	c := cfg.Scopes[0]
	if c.Target.Server != "" || c.Team != "integration" || len(c.Templates) != 1 {
		t.Fatal("use a dedicated local Docker or Kubernetes integration scope")
	}
	spec := c.Templates[0]
	for _, n := range spec.Services {
		if n.Project != "" && n.Ref != "artifact" {
			t.Fatal("integration only uses preloaded artifacts")
		}
	}
	s, _, _, _ := harness(t)
	s.scopes = cfg.Scopes
	s.provider = New("", s.db, nil, nil, nil, nil, nil).provider
	in := input{Template: spec.ID, Revision: c.view(spec).Revision, Name: "integration", Hours: 1, Request: "request001"}
	first := integrationLaunch(t, s, c, in)
	if os.Getenv("PIPEWRIGHT_SANDBOX_TEST_TWO_TEAMS") != "yes" {
		return
	}
	if c.Target.Provider != "docker" {
		t.Fatal("two-team write test requires Docker")
	}
	other := c
	other.Team = "integration-second"
	s.scopes = append(s.scopes, other)
	second := integrationLaunch(t, s, other, in)
	if first.ID == second.ID || first.Resources[0].ID == second.Resources[0].ID {
		t.Fatal("identical networks")
	}
	probe := func(v Instance, write bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		d, e := s.provider(ctx, c.Target)
		if e != nil || d.check(ctx, nil) != nil {
			t.Fatal("daemon changed")
		}
		for _, r := range v.Resources {
			if r.Kind != "container" || r.Service != spec.Entry {
				continue
			}
			for _, n := range v.Services {
				if n.Name != r.Service {
					continue
				}
				if _, e = d.ready(ctx, prefix(v.ID), r, n); e != nil {
					t.Fatal(e)
				}
				marker := n.Data + "/pw-isolation-" + first.ID
				if write {
					if _, e = local(ctx, "docker", "exec", r.ID, "touch", marker); e != nil {
						t.Fatal("marker write", e)
					}
				}
				flags := []string{"docker", "exec", r.ID, "test"}
				if !write {
					flags = append(flags, "!")
				}
				if _, e = local(ctx, append(flags, "-e", marker)...); e != nil {
					t.Fatal("marker isolation", e)
				}
				return
			}
		}
		t.Fatal("missing entry")
	}
	probe(first, true)
	probe(second, false)
	integrationCleanup(t, s, c, first.ID)
	probe(second, false)
}

func integrationLaunch(t *testing.T, s *Service, c Scope, in input) Instance {
	t.Helper()
	v := launch(t, s, c, in)
	t.Cleanup(func() { integrationCleanup(t, s, c, v.ID) })
	deadline := time.Now().Add(jobLimit + time.Minute)
	for time.Now().Before(deadline) {
		rows, e := s.states(context.Background(), c)
		if e != nil || len(rows) != 1 || rows[0].ID != v.ID {
			t.Fatal("unexpected ledger")
		}
		switch rows[0].Status {
		case "ready":
			return rows[0].Instance
		case "failed", "retained":
			t.Fatal(rows[0].Reason)
		}
		time.Sleep(time.Second)
	}
	t.Fatal("manual verification required", v.ID)
	return Instance{}
}
func integrationCleanup(t *testing.T, s *Service, c Scope, id string) {
	t.Helper()
	deadline := time.Now().Add(jobLimit + time.Minute)
	for time.Now().Before(deadline) {
		rows, e := s.states(context.Background(), c)
		if e != nil || len(rows) != 1 || rows[0].ID != id {
			t.Fatal("unexpected ledger")
		}
		cur := rows[0]
		switch cur.Status {
		case "ready", "failed":
			if cur.Status == "failed" {
				t.Error(cur.Reason)
			}
			success(t, s, c, "cleanup", input{ID: id, Revision: cur.Revision})
			deadline = time.Now().Add(jobLimit + time.Minute)
		case "removed":
			return
		case "retained":
			t.Fatal("manual verification required", cur.Reason)
		}
		time.Sleep(time.Second)
	}
	t.Fatal("manual verification required", id)
}

type repoProject struct {
	project.Service
	repo string
}

func (p *repoProject) Get(_ context.Context, id string) (*project.Project, error) {
	return &project.Project{ID: id, RepoURL: p.repo}, nil
}

type checker struct{ status previewenv.PRState }

func (c *checker) State(context.Context, string, int) (previewenv.PRState, error) {
	return c.status, nil
}
func TestPRCleanupRequiresConfirmedMatchingRepo(t *testing.T) {
	s, _, scope, in := harness(t)
	p := &repoProject{repo: "https://test.invalid/a/b"}
	s.projects = p
	check := &checker{status: previewenv.PRStateOpen}
	s.WithPRChecker(check)
	in.PR = 23
	v := launch(t, s, scope, in)
	wait(t, s, scope, v.ID, "ready")
	check.status = previewenv.PRStateUnknown
	s.sweep(context.Background())
	wait(t, s, scope, v.ID, "ready")
	check.status = previewenv.PRStateMerged
	p.repo = "https://test.invalid/changed"
	s.sweep(context.Background())
	wait(t, s, scope, v.ID, "ready")
	p.repo = "https://test.invalid/a/b"
	s.sweep(context.Background())
	wait(t, s, scope, v.ID, "removed")
}
