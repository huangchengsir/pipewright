package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/agentwire"
)

var containerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func createArgs(j agentwire.Job, dir string) []string {
	uid := fmt.Sprintf("%d:%d", os.Geteuid(), os.Getegid())
	return []string{"create", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=256",
		"--memory=" + j.Memory, "--memory-swap=" + j.Memory, "--cpus=" + j.CPU, "--user=" + uid,
		"--mount", "type=bind,src=" + dir + ",dst=/pw-source,readonly",
		"--tmpfs", "/tmp:rw,nosuid,nodev,size=64m,mode=1777",
		"--tmpfs", "/workspace:rw,nosuid,nodev,size=256m,mode=1777",
		"--log-driver=none", "--entrypoint=",
		j.Image, "sleep", "7200"}
}

// Only the immutable input is bind-mounted. Temporary files and workspace
// writes consume bounded tmpfs, and the job never receives the agent's socket,
// identity or environment. Every Docker operation targets the full created ID.
func executeDocker(ctx context.Context, job agentwire.Job, lines chan<- agentwire.Line) (result agentwire.Result) {
	result.ExitCode = -1
	if runtime.GOOS != "linux" || os.Geteuid() == 0 || job.Validate() != nil {
		return result
	}
	base, err := os.MkdirTemp("", "pw-agent-*")
	if err != nil {
		return result
	}
	defer os.RemoveAll(base)
	source := filepath.Join(base, "source")
	if strings.ContainsAny(source, ",\"\r\n") || os.Mkdir(source, 0700) != nil || job.Workspace.Extract(ctx, source) != nil {
		return result
	}
	// The private parent stays 0700. A rootless daemon can map the
	// container UID differently from the owner of this read-only mount.
	if err = filepath.WalkDir(source, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.IsDir() || info.Mode()&0100 != 0 {
			return os.Chmod(path, 0755)
		}
		return os.Chmod(path, 0644)
	}); err != nil {
		return result
	}
	env := filepath.Join(base, "env")
	if os.WriteFile(env, []byte(strings.Join(job.Env, "\n")), 0600) != nil {
		return result
	}
	create := exec.CommandContext(ctx, "docker", createArgs(job, source)...)
	raw, err := create.Output()
	id := strings.TrimSpace(string(raw))
	if err != nil || !containerID.MatchString(id) {
		emit(ctx, lines, "stderr", "Agent: Docker create failed; check local image and sandbox capabilities")
		return result
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 8*time.Second)
		defer stop()
		if exec.CommandContext(cleanup, "docker", "rm", "-f", "-v", id).Run() != nil {
			result.Unknown = true
		} else if ctx.Err() != nil {
			result.Canceled = true
		}
	}()
	if exec.CommandContext(ctx, "docker", "start", id).Run() != nil || exec.CommandContext(ctx, "docker", "exec", id, "cp", "-R", "/pw-source/.", "/workspace").Run() != nil {
		emit(ctx, lines, "stderr", "Agent: cannot initialize isolated workspace")
		return result
	}
	args := append([]string{"exec", "--workdir", job.Workdir, "--env-file", env, id}, job.Command...)
	cmd := exec.CommandContext(ctx, "docker", args...)
	stdout := &logWriter{ctx: ctx, lines: lines, stream: "stdout"}
	stderr := &logWriter{ctx: ctx, lines: lines, stream: "stderr"}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = 2 * time.Second
	err = cmd.Run()
	stdout.flush()
	stderr.flush()
	if err != nil {
		if cmd.ProcessState != nil {
			result.ExitCode = cmd.ProcessState.ExitCode()
		}
		if result.ExitCode < 0 && ctx.Err() == nil {
			result.Unknown = true
		}
		return result
	}
	// Stream the archive through a hard cap. Never let Docker unpack onto the host.
	result.Unknown = true
	archive := exec.CommandContext(ctx, "docker", "exec", id, "tar", "-cf", "-", "-C", "/workspace", ".")
	pipe, err := archive.StdoutPipe()
	if err != nil || archive.Start() != nil {
		return result
	}
	data, err := io.ReadAll(io.LimitReader(pipe, agentwire.MaxWorkspace+1))
	_ = pipe.Close()
	if archive.Wait() != nil || err != nil || len(data) > agentwire.MaxWorkspace {
		return result
	}
	result.Workspace = agentwire.Archive{Bytes: data, SHA256: agentwire.Digest(data)}
	result.Unknown = false
	result.ExitCode = 0
	return result
}

func emit(ctx context.Context, out chan<- agentwire.Line, stream, text string) {
	select {
	case out <- agentwire.Line{Stream: stream, Text: text}:
	case <-ctx.Done():
	}
}

type logWriter struct {
	ctx      context.Context
	lines    chan<- agentwire.Line
	stream   string
	pending  []byte
	overflow bool
}

func (w *logWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part, rest, newline := bytes.Cut(p, []byte{'\n'})
		if len(part) > agentwire.MaxLogLine-len(w.pending) {
			w.overflow = true
		}
		if !w.overflow {
			w.pending = append(w.pending, part...)
		}
		if newline {
			w.flush()
		}
		p = rest
	}
	return n, nil
}

func (w *logWriter) flush() {
	if w.overflow {
		emit(w.ctx, w.lines, w.stream, "[agent: oversized line omitted]")
	} else if len(w.pending) > 0 {
		emit(w.ctx, w.lines, w.stream, strings.ReplaceAll(string(w.pending), "\r", ""))
	}
	w.pending = nil
	w.overflow = false
}
