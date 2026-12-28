package build

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/target"
)

type reportTarget struct {
	fakeRemoteTarget
	files      map[string]string
	calls      int
	failures   int
	disconnect bool
}

func (f *reportTarget) Exec(ctx context.Context, id string, cmd []string) (*target.ExecResult, error) {
	if len(cmd) > 1 && cmd[0] == "docker" && cmd[1] == "run" {
		f.calls++
		if f.disconnect {
			return nil, io.ErrUnexpectedEOF
		}
		if f.calls <= f.failures {
			return &target.ExecResult{ExitCode: 1}, nil
		}
	}
	return f.fakeRemoteTarget.Exec(ctx, id, cmd)
}
func (f *reportTarget) ExecStream(ctx context.Context, id string, cmd []string) (io.ReadCloser, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	name := cmd[len(cmd)-1]
	data, ok := f.files[name]
	if !ok {
		return nil, io.EOF
	}
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "./" + path.Base(name), Size: int64(len(data))}); err != nil {
		return nil, err
	}
	if _, err := tw.Write([]byte(data)); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return io.NopCloser(&buf), nil
}
func TestRemoteReportAndRetry(t *testing.T) {
	for _, tc := range []struct {
		name, xml, cov string
		failures       int
		disconnect     bool
		want           error
		calls, saved   int
	}{
		{"pass", junitPass, "0.95", 0, false, nil, 1, 1},
		{"missing_coverage", junitPass, "", 0, false, ErrQualityGate, 1, 1},
		{"below", junitPass, "0.55", 0, false, ErrQualityGate, 1, 1},
		{"missing", "", "", 0, false, ErrQualityGate, 1, 1},
		{"malformed", "<wrong", "", 0, false, ErrQualityGate, 1, 1},
		{"failed", junitFail, "0.95", 0, false, ErrQualityGate, 1, 1},
		{"retry", junitPass, "0.95", 1, false, nil, 2, 1},
		{"unknown", junitPass, "0.95", 0, true, ErrBuildFailed, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tgt := &reportTarget{files: map[string]string{}, failures: tc.failures, disconnect: tc.disconnect}
			if tc.xml != "" {
				tgt.files["reports/test.xml"] = tc.xml
			}
			if tc.cov != "" {
				tgt.files["reports/cov.xml"] = "<coverage line-rate=\"" + tc.cov + "\"/>"
			}
			sink := &fakeReportSink{}
			stage := reportStage(map[string]any{"testReport": "junit", "reportPath": "reports/test.xml", "coverageReport": "cobertura", "coveragePath": "reports/cov.xml", "gateMaxFailures": "0", "gateMinCoverage": "80", "retries": "1"})
			exec := NewStageExecutorWithRunner(newRemoteTestBuilder(&recordingDriver{}), sink, fakeRunnerLookup{"srv"}, tgt)
			err := exec(context.Background(), &run.Run{ID: "run-1", ProjectID: "p1", Trigger: run.Trigger{Branch: "main"}}, stage, &fakeReporter{})
			if (tc.name == "missing" || tc.name == "malformed") && (len(sink.saved) != 1 || sink.saved[0].Format != "junit_unavailable" || sink.saved[0].GatePassed || sink.saved[0].Coverage != -1) {
				t.Fatal("missing evidence must not look like a passing report")
			}
			if !errors.Is(err, tc.want) || tgt.calls != tc.calls || len(sink.saved) != tc.saved {
				t.Fatalf("err=%v attempts=%d saved=%d", err, tgt.calls, len(sink.saved))
			}
		})
	}
}
func TestRemoteReportUnsafePaths(t *testing.T) {
	for _, name := range []string{"../a", "/a", "a/../x", "a\\b", "a*", "a[1]", "a\nb"} {
		_, err := readRemoteReport(context.Background(), &reportTarget{files: map[string]string{name: junitPass}}, "srv", "/tmp/work", name)
		if err == nil {
			t.Fatal(name)
		}
	}
	c := &reportCapture{spec: &reportSpec{reportPath: "test.xml"}}
	c.fetch(context.Background(), &reportTarget{files: map[string]string{"test.xml": junitPass}}, "srv", "/tmp/work")
	if b, _ := c.read("test.xml"); !strings.Contains(string(b), "testsuites") {
		t.Fatal("missing capture")
	}
	c.fetch(context.Background(), &reportTarget{}, "srv", "/tmp/work")
	if _, err := c.read("test.xml"); err == nil {
		t.Fatal("stale capture")
	}
}

type deadlineTarget struct {
	fakeRemoteTarget
	owner         string
	runs, removes int
	foreign       bool
	cancel        context.CancelFunc
}

func (f *deadlineTarget) Exec(ctx context.Context, id string, cmd []string) (*target.ExecResult, error) {
	if len(cmd) < 2 || cmd[0] != "docker" {
		return f.fakeRemoteTarget.Exec(ctx, id, cmd)
	}
	full := strings.Repeat("a", 64)
	switch cmd[1] {
	case "run":
		f.runs++
		if f.runs == 1 {
			for _, arg := range cmd {
				if strings.HasPrefix(arg, serviceOwnerLabel+"=") {
					f.owner = strings.TrimPrefix(arg, serviceOwnerLabel+"=")
				}
			}
			if f.cancel != nil {
				f.cancel()
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
	case "inspect":
		if f.removes > 0 {
			return &target.ExecResult{ExitCode: 1, Stderr: "Error: No such container: " + full}, nil
		}
		owner := f.owner
		if f.foreign {
			owner = "another"
		}
		return &target.ExecResult{Stdout: full + " " + owner}, nil
	case "rm":
		if cmd[len(cmd)-1] != full {
			return nil, io.ErrUnexpectedEOF
		}
		f.removes++
	}
	return &target.ExecResult{}, nil
}
func TestRemoteAttemptDeadlineNeedsDrain(t *testing.T) {
	for _, tc := range []struct {
		name              string
		foreign, canceled bool
		runs, removes     int
		want              error
	}{
		{"confirmed", false, false, 2, 1, nil}, {"foreign", true, false, 1, 0, ErrBuildFailed}, {"cancel", false, true, 1, 1, run.ErrCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tgt := &deadlineTarget{foreign: tc.foreign}
			if tc.canceled {
				tgt.cancel = cancel
			}
			exec := NewStageExecutorWithRunner(newRemoteTestBuilder(&recordingDriver{}), nil, fakeRunnerLookup{"srv"}, tgt)
			stage := reportStage(map[string]any{"timeoutSeconds": "1", "retries": "1"})
			err := exec(ctx, &run.Run{ID: "attempt", ProjectID: "p1"}, stage, &fakeReporter{})
			if !errors.Is(err, tc.want) || tgt.runs != tc.runs || tgt.removes != tc.removes {
				t.Fatalf("error=%v runs=%d removed=%d", err, tgt.runs, tgt.removes)
			}
		})
	}
}
