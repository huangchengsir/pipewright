package build

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/dagrun"
	"github.com/huangchengsir/pipewright/internal/mask"
	"github.com/huangchengsir/pipewright/internal/pipeline"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/runretry"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/vault"
)

type nativeBuildCancelCommander struct{ Commander }

func (c nativeBuildCancelCommander) Stream(ctx context.Context, name string, args []string, stdin string, onLine func(string, string)) (int, error) {
	if len(args) > 0 && args[0] == "run" {
		args = append([]string{"run", "--pull=never", "--network=none", "--label", "io.pipewright.acceptance.run=pipewright-gh-253"}, args[1:]...)
	}
	return c.Commander.Stream(ctx, name, args, stdin, onLine)
}

func TestNativeBuildCancellationReleasesProject(t *testing.T) {
	image := nativeRetryReady(t)
	for _, dialect := range []store.Dialect{store.SQLite, store.MySQL} {
		t.Run(dialect.String(), func(t *testing.T) {
			st := storetest.OpenForDialect(t, dialect)
			repo, sha := nativeGitFixture(t)
			wait := nativeJob(image, "wait", "printf '%s\\n' GH253_STDOUT\nprintf '%s\\n' GH253_STDERR >&2\nsleep 45")
			wait.Type = "build_frontend"
			h := newRetryHarnessWithStore(t, st, retrySpec(wait), func(snap *runretry.Snapshot) {
				snap.CommitSHA = sha
				snap.RequestedRef = "master"
				snap.Trigger.Branch = "master"
				snap.Settings = map[string]any{}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			pipelines := pipeline.New(st.DB, pipeline.WithHistoryCipher(vault.New(st.DB, &[32]byte{17})))
			driver := &shellDriver{bin: "docker", cmdr: nativeBuildCancelCommander{execCommander{}}}
			h.b.driver = driver
			h.b.cloner = &nativeRetryCloner{repo: repo, sha: sha}
			runretry.WithResourceVerifier(driver.VerifyResource)(h.s)
			followUpJob := nativeJob(image, "next", "printf '%s\\n' GH253_NEXT_BUILD")
			followUpJob.Type = "build_frontend"
			loader := dagrun.SpecLoaderFunc(func(context.Context, string) (*pipeline.Config, error) {
				return &pipeline.Config{Spec: retrySpec(followUpJob)}, nil
			})
			runner := dagrun.New(loader, dagrun.WithStageExecutor(NewStageExecutor(h.b, nil)))
			runs := run.New(st.DB)
			pool := run.NewWorkerPool(runs, run.WithRunner(runner), run.WithRetryRuntime(h.s), run.WithLogMasker(mask.NewMasker()))
			stop := func() {
				stopContext, cancelStop := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancelStop()
				pool.Stop(stopContext)
			}
			t.Cleanup(stop)
			if _, err := st.DB.ExecContext(ctx, "UPDATE pipeline_runs SET status='queued', created_at=? WHERE id='root'", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
				t.Fatal(err)
			}
			pool.Start()
			if err := pool.Enqueue("root"); err != nil {
				t.Fatal(err)
			}

			var owned runretry.ResourceRecord
			var id string
			awaitNativeBuild(t, 25*time.Second, func() bool {
				running, err := runs.Get(ctx, "root")
				if err != nil || run.IsTerminal(running.Status) {
					t.Fatalf("build ended before cancellation: %v", err)
				}
				logs, err := runs.GetLogs(ctx, "root", 0)
				if err != nil {
					t.Fatal(err)
				}
				if !hasBuildLog(logs, "stdout", "GH253_STDOUT") || !hasBuildLog(logs, "stderr", "GH253_STDERR") {
					return false
				}
				records, err := h.s.Resources(ctx, "root")
				if err != nil {
					t.Fatal(err)
				}
				for _, record := range records {
					if !record.Ref.CreationPending {
						continue
					}
					out := nativeDocker(t, "container", "inspect", "--format", `{{.Id}} {{index .Config.Labels "io.pipewright.service.owner"}} {{.State.Running}}`, record.Ref.Name)
					parts := strings.Fields(out)
					if len(parts) == 3 && serviceObjectID.MatchString(parts[0]) && parts[1] == record.Ref.Owner && parts[2] == "true" {
						owned, id = record, parts[0]
						return true
					}
				}
				return false
			}, "wait for real running Docker container and logs on both streams")
			if err := configstate.CheckIdle(ctx, st.DB, "p1"); !errors.Is(err, configstate.ErrBusy) {
				t.Fatalf("configuration hold before cancellation: %v", err)
			}
			cancelStarted := time.Now()
			if _, err := runs.Cancel(ctx, "root"); err != nil {
				t.Fatal(err)
			}
			awaitNativeBuild(t, 20*time.Second, func() bool {
				finished, err := runs.Get(ctx, "root")
				if err != nil {
					t.Fatal(err)
				}
				if finished.Status == run.StatusSuccess {
					t.Fatal("canceled build unexpectedly finished successfully")
				}
				drained, err := h.s.ResourcesDrained(ctx, "root")
				if err != nil {
					t.Fatal(err)
				}
				idle := configstate.CheckIdle(ctx, st.DB, "p1")
				if idle != nil && !errors.Is(idle, configstate.ErrBusy) {
					t.Fatal(idle)
				}
				return finished.Status == run.StatusFailed && drained && idle == nil
			}, "user cancellation did not settle the run and release the project before shutdown")
			t.Logf("cancelled Docker build settled and released the project in %s", time.Since(cancelStarted).Round(time.Millisecond))
			cancelled, err := runs.Get(ctx, "root")
			if err != nil || cancelled.Status != run.StatusFailed || len(cancelled.Steps) != 1 || cancelled.Steps[0].Status != run.StatusFailed {
				t.Fatalf("canceled build and step did not settle: %v", err)
			}
			logs, err := runs.GetLogs(ctx, "root", 0)
			if err != nil || !hasBuildLog(logs, "stdout", "GH253_STDOUT") || !hasBuildLog(logs, "stderr", "GH253_STDERR") {
				t.Fatalf("pre-cancel logs lost: %v", err)
			}
			records, err := h.s.Resources(ctx, "root")
			if err != nil || len(records) != 1 || records[0].ID != owned.ID || records[0].Ref.ID != id || records[0].State != "drained" || records[0].Ref.CreationPending || records[0].Ref.CreationUnknown {
				t.Fatalf("exact resource drain not persisted: %v", err)
			}
			out, stderr, code, inspectErr := (execCommander{}).Run(ctx, "docker", []string{"container", "inspect", "--format", "{{.Id}}", id}, "")
			if !knownCLIExit(ctx, code, inspectErr) || code != 1 || strings.TrimSpace(out) != "" || !serviceMissing("container", id, stderr) {
				t.Fatal("Docker did not confirm absence of the exact canceled container")
			}
			if err := configstate.CheckIdle(ctx, st.DB, "p1"); err != nil {
				t.Fatalf("configuration hold after cancellation: %v", err)
			}

			stop()
			runs = run.New(st.DB)
			if n, err := runs.FailOrphanedRuns(ctx); n != 0 || err != nil {
				t.Fatalf("startup found stale runs after graceful cancellation: %d, %v", n, err)
			}
			saved, err := pipelines.Get(ctx, "p1")
			if err != nil {
				t.Fatal(err)
			}
			saved.Spec.Stages[0].Name = "Source after cancellation"
			saved, err = pipelines.Save(ctx, "p1", saved.Spec)
			if err != nil || saved.Spec.Stages[0].Name != "Source after cancellation" {
				t.Fatalf("save pipeline after cancellation: %v", err)
			}
			pool = run.NewWorkerPool(runs, run.WithRunner(runner), run.WithRetryRuntime(h.s), run.WithLogMasker(mask.NewMasker()))
			pool.Start()
			followUp, err := runs.Create(ctx, "p1", run.Trigger{Branch: "master"})
			if err != nil {
				t.Fatal(err)
			}
			if err := pool.Enqueue(followUp.ID); err != nil {
				t.Fatal(err)
			}
			awaitNativeBuild(t, 15*time.Second, func() bool {
				finished, err := runs.Get(ctx, followUp.ID)
				if err != nil || finished.Status == run.StatusFailed {
					t.Fatalf("next build failed: %v", err)
				}
				return finished.Status == run.StatusSuccess && configstate.CheckIdle(ctx, st.DB, "p1") == nil
			}, "wait for a new Docker build on the same project")
			logs, err = runs.GetLogs(ctx, followUp.ID, 0)
			if err != nil || !hasBuildLog(logs, "stdout", "GH253_NEXT_BUILD") {
				t.Fatalf("missing next-build Docker log: %v", err)
			}
			if err := project.New(st.DB, nil, nil).Delete(ctx, "p1"); err != nil {
				t.Fatalf("delete isolated project after cancellation: %v", err)
			}
			if _, err := runs.Get(ctx, "root"); !errors.Is(err, run.ErrNotFound) {
				t.Fatalf("canceled run still exists after project deletion: %v", err)
			}
		})
	}
}

func awaitNativeBuild(t *testing.T, timeout time.Duration, done func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if done() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal(message)
}

func hasBuildLog(lines []run.LogLine, stream, text string) bool {
	for _, line := range lines {
		if line.Stream == stream && line.Text == text {
			return true
		}
	}
	return false
}
