package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/agentwire"
)

func TestOutboundClientWithLostAckAndCancellation(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		var mu sync.Mutex
		var events []string
		starts, updates := 0, 0
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if r.Header.Get("Authorization") != "Bearer node.test" || r.URL.Path != "/api/agent/v1" || r.TLS == nil {
				t.Error("protocol")
				w.WriteHeader(401)
				return
			}
			var req agentwire.Request
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.ID != "job" || req.Lease != "lease" {
				t.Error("identity")
				w.WriteHeader(401)
				return
			}
			events = append(events, req.Action)
			switch req.Action {
			case "start":
				starts++
			case "update":
				updates++
				if !cancel && updates == 1 {
					w.WriteHeader(503)
					return
				}
				if !cancel && (req.Cursor != 0 || len(req.Lines) != 1) {
					t.Error("cursor replay")
				}
			case "finish":
				if req.Result == nil || req.Result.Canceled != cancel || (!cancel && req.Cursor != 1) {
					t.Error("receipt")
				}
			}
			_ = json.NewEncoder(w).Encode(agentwire.Response{Cancel: req.Action == "update" && cancel})
		}))
		ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
		c := client{http: server.Client(), identity: identity{server.URL, "node", "test"}, execute: func(ctx context.Context, _ agentwire.Job, ch chan<- agentwire.Line) agentwire.Result {
			ch <- agentwire.Line{Stream: "stdout", Text: "hello"}
			if cancel {
				<-ctx.Done()
			}
			return agentwire.Result{Canceled: ctx.Err() != nil}
		}}
		c.work(ctx, agentwire.Job{ID: "job", Lease: "lease", Image: "alpine", Workdir: "/workspace", Command: []string{"sh", "-c", "true"}})
		stop()
		server.Close()
		mu.Lock()
		if starts != 1 || !slices.Contains(events, "finish") || !cancel && updates != 2 {
			t.Errorf("unexpected events %v", events)
		}
		mu.Unlock()
	}
}

func TestDockerRestrictionsAndIdentity(t *testing.T) {
	args := createArgs(agentwire.Job{Image: "alpine", Env: []string{"KEY=sensitive"}, Command: []string{"sh", "-c", "true"}, Memory: "1g", CPU: "1"}, "/test")
	for _, want := range []string{"--network=none", "--pull=never", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--memory=1g", "--cpus=1", "--pids-limit=256", "type=bind,src=/test,dst=/pw-source,readonly"} {
		if !slices.Contains(args, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(strings.Join(args, " "), "sensitive") {
		t.Fatal("environment in CLI")
	}
	for _, bad := range []string{"http://self", "https://user@self", "https://self/?key=test", "https://self/path"} {
		if err := run(t.Context(), bad, "identity", false); err != errConfig {
			t.Fatal("invalid URL")
		}
	}
}

// Requires a dedicated, pre-provisioned Linux Agent host. Never pulls images.
func TestLinuxAgentContainer(t *testing.T) {
	image := os.Getenv("PIPEWRIGHT_AGENT_TEST_IMAGE")
	if runtime.GOOS != "linux" || image == "" {
		t.Skip("set PIPEWRIGHT_AGENT_TEST_IMAGE to a preloaded image on a Linux Agent")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "input"), []byte("agent"), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := agentwire.Pack(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	lines := make(chan agentwire.Line, 100)
	res := executeDocker(ctx, agentwire.Job{Workspace: a, Image: image, Workdir: "/workspace", Command: []string{"sh", "-c", "set -e\ntest ! -e /var/run/docker.sock\ncp input output"}}, lines)
	if res.Unknown || res.Canceled || res.ExitCode != 0 {
		t.Fatalf("container failed, exit %d", res.ExitCode)
	}
	output := t.TempDir()
	if err := res.Workspace.Extract(ctx, output); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(output, "output")); err != nil || string(data) != "agent" {
		t.Fatal("missing output")
	}
}
