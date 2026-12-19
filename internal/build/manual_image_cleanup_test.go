package build

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/runretry"
)

func TestCleanupRemovesOnlyVerifiedUnsharedImageByID(t *testing.T) {
	id := "sha256:" + strings.Repeat("a", 64)
	tag := "pipewright/test:release-0123456789abcdef"
	proof := runretry.ImageRef{
		Ref: tag, ImageID: id, RuntimeID: fmt.Sprintf("%x", sha256.Sum256([]byte("docker\x00fixture"))),
		ConfigSHA: fmt.Sprintf("%x", sha256.Sum256([]byte("{}"))),
	}
	for _, test := range []struct {
		name        string
		tags        string
		digests     string
		inUse       string
		wantRemoval bool
	}{
		{"owned", fmt.Sprintf("%q", tag), "", "", true},
		{"containerd local digest", fmt.Sprintf("%q", tag), fmt.Sprintf("%q", "docker.io/pipewright/test@"+id), "", true},
		{"foreign digest", fmt.Sprintf("%q", tag), fmt.Sprintf("%q", "registry.invalid/test@"+id), "", false},
		{"shared tag", fmt.Sprintf("%q,%q", tag, "other:stable"), "", "", false},
		{"container uses image", fmt.Sprintf("%q", tag), "", "container", false},
		{"tag changed", fmt.Sprintf("%q", "other:stable"), "", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := newFakeCommander()
			cmd.script("info", fakeCmd{stdoutLines: []string{"fixture"}})
			cmd.script("image", fakeCmd{stdoutLines: []string{fmt.Sprintf(`{"Id":%q,"Config":{},"RepoTags":[%s],"RepoDigests":[%s]}`, id, test.tags, test.digests)}})
			cmd.script("container", fakeCmd{stdoutLines: []string{test.inUse}})
			b := &Builder{driver: &shellDriver{bin: "docker", cmdr: cmd}}
			removed, err := b.RemoveUnsharedCheckpointImage(context.Background(), proof)
			if err != nil || removed != test.wantRemoval {
				t.Fatalf("removed=%v, err=%v", removed, err)
			}
			deleted := false
			for _, call := range cmd.execs {
				if len(call.args) >= 2 && call.args[0] == "image" && call.args[1] == "rm" {
					deleted = true
					if strings.Join(call.args, " ") != "image rm --no-prune "+id {
						t.Fatalf("unexpected Docker deletion: %v", call.args)
					}
				}
			}
			if deleted != test.wantRemoval {
				t.Fatalf("Docker deletion called=%v", deleted)
			}
		})
	}
}
