package integrationzone

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/vault"
)

func TestIntegrationZoneGitRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git is required for the local integration test")
	}
	ctx := context.Background()
	dir := t.TempDir()
	work, remote := filepath.Join(dir, "work"), filepath.Join(dir, "remote.git")
	if err := os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=Pipewright Test", "-c", "user.email=test@example.invalid", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
		cmd.Dir = work
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	file := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, name), []byte(content+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		git("add", name)
		git("commit", "-m", name)
	}
	git("init", "-b", "main")
	git("init", "--bare", remote)
	file("common.txt", "main")
	git("switch", "-c", "feature-a")
	file("a.txt", "a")
	git("switch", "-c", "feature-b", "main")
	file("b.txt", "b")
	git("switch", "-c", "conflict-a", "main")
	file("common.txt", "one")
	git("switch", "-c", "conflict-b", "main")
	file("common.txt", "two")
	git("push", remote, "--all")

	db := storetest.OpenDB(t)
	key := [32]byte{3}
	creds := vault.New(db, &key)
	projectService := project.New(db, creds, nil)
	credential, err := creds.Create(vault.CreateInput{Name: "synthetic", Type: "git_token", Secret: "fixture-token"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO projects (id,name,repo_url,default_branch,credential_id,created_at,updated_at)
		VALUES ('integration','Integration','https://192.0.2.1/example.git','main',?,'2025-01-01T00:00:00Z','2025-01-01T00:00:00Z')`, credential.ID)
	if err != nil {
		t.Fatal(err)
	}
	svc := New(db, projectService, creds)
	svc.open = func(ctx context.Context, _ string, _ transport.AuthMethod, names []string) (*checkout, error) {
		return fetch(ctx, remote, nil, names)
	}
	in := Input{Enabled: true, Base: "main", Target: "test_common", Branches: []string{"feature-a", "feature-b"}, AutoRebuild: true}
	apply := func() Zone {
		t.Helper()
		out, err := svc.Apply(ctx, "integration", in)
		if err != nil {
			t.Fatalf("apply %+v: %+v, %v", in, out, err)
		}
		in.Revision = out.Revision
		return out
	}
	first := apply()
	if first.Pending || !validHash(first.PublishedCommit) || len(first.SourceCommits) != 2 {
		t.Fatalf("first publish: %+v", first)
	}
	tree := func() string { return git("--git-dir", remote, "ls-tree", "--name-only", "refs/heads/test_common") }
	if got := tree(); !strings.Contains(got, "a.txt") || !strings.Contains(got, "b.txt") {
		t.Fatalf("joined tree: %s", got)
	}
	in.Branches = []string{"feature-b"}
	second := apply()
	if second.PublishedCommit == first.PublishedCommit || strings.Contains(tree(), "a.txt") || !strings.Contains(tree(), "b.txt") {
		t.Fatalf("departure: %+v, tree: %s", second, tree())
	}
	git("--git-dir", remote, "merge-base", "--is-ancestor", first.PublishedCommit, second.PublishedCommit)
	in.Branches = []string{"conflict-a", "conflict-b"}
	conflict := apply()
	if len(conflict.Conflicts) != 1 || conflict.Conflicts[0] != "common.txt" || conflict.PublishedCommit != second.PublishedCommit {
		t.Fatalf("conflict: %+v", conflict)
	}
	in.Branches = []string{"feature-b"}
	_ = apply()
	git("switch", "main")
	file("release.txt", "release")
	git("push", remote, "main")
	base := git("rev-parse", "main")
	_, err = db.Exec(`INSERT INTO pipeline_runs (id,project_id,status,trigger_type,trigger_branch,created_at,resolved_commit_sha)
		VALUES ('release','integration','success','manual','main','2025-01-01T00:00:00Z',?)`, base)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.AfterRelease(ctx, "release"); err != nil || strings.Contains(tree(), "release.txt") {
		t.Fatalf("build-only run published a release: %v", err)
	}
	_, err = db.Exec(`INSERT INTO deploy_targets (id,run_id,server_id,server_name,status,started_at,finished_at)
		VALUES ('deployment','release','fixture','fixture','success','2025-01-01T00:00:00Z','2025-01-01T00:00:01Z')`)
	if err != nil {
		t.Fatal(err)
	}
	file("unreleased.txt", "main advanced after deploy")
	git("push", remote, "main")
	if err := svc.AfterRelease(ctx, "release"); err != nil || !strings.Contains(tree(), "release.txt") {
		t.Fatalf("release rebuild: %v", err)
	}
	if strings.Contains(tree(), "unreleased.txt") {
		t.Fatal("release rebuild incorporated a later, undeployed commit")
	}
	if _, err := svc.Apply(ctx, "integration", in); !errors.Is(err, configstate.ErrConflict) {
		t.Fatalf("stale revision: %v", err)
	}
	state, err := svc.Get(ctx, "integration")
	if err != nil || state.BaseCommit != base || state.Pending {
		t.Fatalf("persisted state: %+v, %v", state, err)
	}
	git("push", remote, "+refs/heads/main:refs/heads/test_common")
	in.Revision = state.Revision
	if _, err := svc.Apply(ctx, "integration", in); !errors.Is(err, ErrRemoteMoved) {
		t.Fatalf("external advance: %v", err)
	}
}
