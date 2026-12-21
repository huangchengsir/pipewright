package integrationzone

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

var (
	ErrGitUnavailable = errors.New("integration zone: Git 2.38 or newer is required")
	ErrRepository     = errors.New("integration zone: repository operation failed")
	ErrRemoteMoved    = errors.New("integration zone: remote branch advanced")
)

type checkout struct {
	dir         string
	repo        *git.Repository
	auth        transport.AuthMethod
	releaseAuth func()
}

func (c *checkout) close() {
	if c.releaseAuth != nil {
		c.releaseAuth()
	}
	_ = os.RemoveAll(c.dir)
}

func fetch(ctx context.Context, url string, auth transport.AuthMethod, names []string) (*checkout, error) {
	dir, err := os.MkdirTemp("", "pipewright-integration-")
	if err != nil {
		return nil, ErrRepository
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	repo, err := git.PlainInit(dir, true)
	if err != nil {
		return nil, ErrRepository
	}
	remote, err := repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{url}})
	if err != nil {
		return nil, ErrRepository
	}
	refs, err := remote.ListContext(ctx, &git.ListOptions{Auth: auth})
	if err != nil {
		return nil, ErrRepository
	}
	wanted := make(map[plumbing.ReferenceName]bool, len(names))
	for _, name := range names {
		wanted[plumbing.NewBranchReferenceName(name)] = true
	}
	var specs []config.RefSpec
	for _, ref := range refs {
		if wanted[ref.Name()] && ref.Type() == plumbing.HashReference {
			name := ref.Name().String()
			specs = append(specs, config.RefSpec(name+":"+name))
			delete(wanted, ref.Name())
		}
	}
	if len(specs) == 0 || remote.FetchContext(ctx, &git.FetchOptions{Auth: auth, RefSpecs: specs, Tags: git.NoTags}) != nil {
		return nil, ErrRepository
	}
	ok = true
	return &checkout{dir: dir, repo: repo, auth: auth}, nil
}

func (c *checkout) branch(name string) string {
	ref, err := c.repo.Reference(plumbing.NewBranchReferenceName(name), true)
	if err != nil {
		return ""
	}
	return ref.Hash().String()
}

func (c *checkout) git(ctx context.Context, args ...string) ([]byte, error) {
	params := append([]string{"--git-dir", c.dir, "-c", "core.hooksPath=" + os.DevNull}, args...)
	cmd := exec.CommandContext(ctx, "git", params...)
	cmd.Dir = c.dir
	for _, item := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(item), "GIT_") {
			cmd.Env = append(cmd.Env, item)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=Pipewright",
		"GIT_AUTHOR_EMAIL=integration@pipewright.local", "GIT_COMMITTER_NAME=Pipewright",
		"GIT_COMMITTER_EMAIL=integration@pipewright.local")
	return cmd.Output()
}

func (c *checkout) candidate(ctx context.Context, base, previous string, sources []string) (string, []string, error) {
	current := base
	for _, source := range sources {
		out, err := c.git(ctx, "merge-tree", "--write-tree", "--name-only", "-z", current, source)
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			fields := bytes.Split(out, []byte{0})
			if len(fields) < 3 || !validHash(string(fields[0])) {
				return "", nil, ErrRepository
			}
			paths := make([]string, 0)
			for _, field := range fields[1:] {
				if len(field) == 0 || len(paths) == 100 {
					break
				}
				paths = append(paths, string(field))
			}
			if len(paths) == 0 {
				return "", nil, ErrRepository
			}
			return "", paths, nil
		}
		if err != nil {
			if errors.As(err, &exit) && exit.ExitCode() == 129 || errors.Is(err, exec.ErrNotFound) {
				return "", nil, ErrGitUnavailable
			}
			return "", nil, ErrRepository
		}
		tree := strings.TrimSpace(strings.TrimRight(string(out), "\x00"))
		if !validHash(tree) {
			return "", nil, ErrRepository
		}
		if current == source {
			continue
		}
		current, err = c.commit(ctx, tree, current, source)
		if err != nil {
			return "", nil, err
		}
	}
	out, err := c.git(ctx, "rev-parse", current+"^{tree}")
	tree := strings.TrimSpace(string(out))
	if err != nil || !validHash(tree) {
		return "", nil, ErrRepository
	}
	if previous == "" || previous == current {
		return current, nil, nil
	}
	oldTree, err := c.git(ctx, "rev-parse", previous+"^{tree}")
	if err != nil {
		return "", nil, ErrRepository
	}
	if strings.TrimSpace(string(oldTree)) == tree {
		return previous, nil, nil
	}
	head, err := c.commit(ctx, tree, previous, current)
	return head, nil, err
}

func (c *checkout) commit(ctx context.Context, tree string, parents ...string) (string, error) {
	args := []string{"commit-tree", tree, "-m", "Update Pipewright integration branch"}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	out, err := c.git(ctx, args...)
	head := strings.TrimSpace(string(out))
	if err != nil || !validHash(head) {
		return "", ErrRepository
	}
	return head, nil
}

func (c *checkout) publish(ctx context.Context, target, previous, candidate string) error {
	if previous == candidate {
		return nil
	}
	remote, err := c.repo.Remote("origin")
	if err != nil {
		return ErrRepository
	}
	targetRef := plumbing.NewBranchReferenceName(target)
	opts := &git.PushOptions{Auth: c.auth}
	if previous == "" {
		// A zero tracking ref explicitly leases creation against an absent target.
		tracking := plumbing.ReferenceName("refs/remotes/origin/" + target)
		if c.repo.Storer.SetReference(plumbing.NewHashReference(tracking, plumbing.ZeroHash)) != nil ||
			c.repo.Storer.SetReference(plumbing.NewHashReference(targetRef, plumbing.NewHash(candidate))) != nil {
			return ErrRepository
		}
		opts.RefSpecs = []config.RefSpec{config.RefSpec(targetRef.String() + ":" + targetRef.String())}
		opts.ForceWithLease = &git.ForceWithLease{RefName: targetRef}
	} else {
		opts.RefSpecs = []config.RefSpec{config.RefSpec(candidate + ":" + targetRef.String())}
		opts.RequireRemoteRefs = []config.RefSpec{config.RefSpec(previous + ":" + targetRef.String())}
	}
	err = remote.PushContext(ctx, opts)
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return ErrRepository
	}
	return nil
}
