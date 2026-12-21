package build

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/target"
)

func TestCommandLogStream(t *testing.T) {
	t.Setenv("PIPEWRIGHT_TEST_COMMAND_HELPER", "ordinary-output")
	var mu sync.Mutex
	lines := make(map[string][]string)
	code, err := (execCommander{}).Stream(context.Background(), os.Args[0], commandHelperArgs, "", func(stream, line string) {
		mu.Lock()
		defer mu.Unlock()
		lines[stream] = append(lines[stream], line)
	})
	var exit *exec.ExitError
	if code != 23 || !errors.As(err, &exit) || exit.ExitCode() != 23 {
		t.Fatalf("expected process exit status 23, got %d, %v", code, err)
	}
	if !slices.Equal(lines["stdout"], []string{"out", "", "stdout-tail"}) || !slices.Equal(lines["stderr"], []string{"err", "stderr-tail"}) {
		t.Fatalf("stream output: %v", lines)
	}
}

func TestCommandStartFailure(t *testing.T) {
	cmd := execCommander{}
	missing := filepath.Join(t.TempDir(), "missing-executable")
	callback := func(string, string) { t.Error("output callback on unstarted command") }
	code, err := cmd.Stream(context.Background(), missing, nil, "", callback)
	if code != -1 || !target.IsNotStarted(err) {
		t.Fatalf("missing executable: %d, %v", code, err)
	}
	if _, _, code, err = cmd.Run(context.Background(), missing, nil, ""); code != -1 || !target.IsNotStarted(err) {
		t.Fatalf("missing executable: %d, %v", code, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	code, err = cmd.Stream(ctx, os.Args[0], commandHelperArgs, "", callback)
	if code != -1 || !target.IsNotStarted(err) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled before launch: %d, %v", code, err)
	}
}

func TestCommandCancellationDrainsInheritedOutput(t *testing.T) {
	t.Setenv("PIPEWRIGHT_TEST_COMMAND_HELPER", "start-helper")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ready := make(chan string, 2)
	outcome := make(chan error, 1)
	go func() {
		_, err := (execCommander{}).Stream(ctx, os.Args[0], commandHelperArgs, "", func(stream, line string) {
			if line == "ready" {
				ready <- stream
			}
		})
		outcome <- err
	}()
	seen := make(map[string]bool)
	for len(seen) < 2 {
		select {
		case stream := <-ready:
			seen[stream] = true
		case err := <-outcome:
			t.Fatalf("command returned before readiness: %v", err)
		case <-ctx.Done():
			t.Fatal("output readiness timed out")
		}
	}
	if !seen["stdout"] || !seen["stderr"] {
		t.Fatalf("expected pre-cancel readiness on both streams: %v", seen)
	}
	cancel()
	select {
	case err := <-outcome:
		if err == nil || target.IsNotStarted(err) {
			t.Fatalf("running process cancellation: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("cancelled command did not finish within the pipe drain bound")
	}
}

func TestCommandLogWriterContinuesAfterLongLine(t *testing.T) {
	var lines []string
	writer := commandLogWriter{emit: func(line string) { lines = append(lines, line) }}
	text := strings.Repeat("a", maxCommandLogLine)
	if _, err := writer.Write([]byte(text + "\n" + text)); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("discarded-tail\nnext\n" + text + "discarded-at-eof")); err != nil {
		t.Fatal(err)
	}
	writer.flushTail()
	const placeholder = "[build: oversized log line omitted]"
	if !slices.Equal(lines, []string{text, placeholder, "next", placeholder}) {
		t.Fatal("expected full-size line, one placeholder per oversized line, and subsequent output")
	}
}

var commandHelperArgs = []string{"-test.run=^TestCommandHelperProcess$"}

func TestCommandHelperProcess(t *testing.T) {
	switch os.Getenv("PIPEWRIGHT_TEST_COMMAND_HELPER") {
	case "ordinary-output":
		fmt.Fprint(os.Stdout, "out\r\n\nstdout-tail")
		fmt.Fprint(os.Stderr, "err\nstderr-tail")
		os.Exit(23)
	case "start-helper":
		child := exec.Command(os.Args[0], commandHelperArgs...)
		child.Env = append(os.Environ(), "PIPEWRIGHT_TEST_COMMAND_HELPER=background-helper")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, "ready")
		fmt.Fprintln(os.Stderr, "ready")
		if err := child.Wait(); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	case "background-helper":
		time.Sleep(6 * time.Second)
		os.Exit(0)
	}
}
