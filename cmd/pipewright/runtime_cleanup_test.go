package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/deployattempt"
	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/target"
)

type cleanupTargetFixture struct {
	target.PinnedExecutor
	snapshot target.ConnectionSnapshot
	response string
	calls    [][]string
}

func (f *cleanupTargetFixture) Capture(context.Context, string) (target.ConnectionSnapshot, error) {
	return f.snapshot, nil
}
func (f *cleanupTargetFixture) ExecPinned(_ context.Context, _ target.ConnectionSnapshot, args []string, _ target.ExecutionLimits) (*target.LimitedResult, error) {
	f.calls = append(f.calls, args)
	return &target.LimitedResult{Stdout: f.response}, nil
}

func TestCleanupContainerRequiresSupersededStoppedIdentity(t *testing.T) {
	ctx := context.Background()
	db := storetest.OpenDB(t)
	fixture := &cleanupTargetFixture{snapshot: target.ConnectionSnapshot{Server: target.Server{ID: "fixture"}}}
	cleanup := runRuntimeCleanup{Attempts: deployattempt.New(db), Targets: fixture}
	id := strings.Repeat("d", 64)
	image := "sha256:" + strings.Repeat("c", 64)
	source := deployattempt.Source{RunID: "old", ProjectID: "p", Environment: "test"}
	old := deployattempt.Target{
		ID: "old-target", WorkloadKey: "fixture-workload", Source: source, CreatedAt: time.Unix(1, 0), Outcome: deployattempt.Succeeded,
		TargetInput: deployattempt.TargetInput{ServerID: "fixture", ContainerName: "service", ConnectionFingerprint: fixture.snapshot.Fingerprint(),
			ExpectedImage: deployattempt.ExpectedImage{Digest: image, Reference: image, DigestKind: deployattempt.DigestConfig, IdentitySource: deployattempt.IdentityScriptPreActivation, Platform: deployattempt.Platform{OS: "linux", Architecture: "amd64"}}},
		Receipts: []deployattempt.Receipt{{ActualImage: deployattempt.ActualImage{ContainerID: id, ConfigID: image, ContainerCreatedAt: "created", ContainerStartedAt: "started"}}},
	}
	insert := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	insert("INSERT INTO deployment_attempts(id,run_id,project_id,created_at,source_json) VALUES('new-attempt','new','p',2000,'{}')")
	newer := deployattempt.Target{ID: "new-target", WorkloadKey: old.WorkloadKey, CreatedAt: time.Unix(2, 0)}
	data, _ := json.Marshal(newer)
	insert("INSERT INTO deployment_attempt_targets(id,attempt_id,workload_key,created_at,outcome,target_json) VALUES('new-target','new-attempt',?,2000,'succeeded',?)", old.WorkloadKey, string(data))
	data, _ = json.Marshal(deployattempt.Receipt{ActualImage: deployattempt.ActualImage{ContainerID: strings.Repeat("e", 64)}})
	insert("INSERT INTO deployment_attempt_receipts(id,target_id,sequence,kind,created_at,receipt_json) VALUES('new-receipt','new-target',1,'succeeded',2000,?)", string(data))

	encode := func(status, owner string) string {
		data, _ := json.Marshal(map[string]string{"id": id, "image": image, "created": "created", "started": "started", "status": status, "run": owner, "target": "old-target", "server": "fixture"})
		return string(data)
	}
	for _, tc := range []struct {
		status, owner, want string
		calls               int
	}{
		{"running", "old", "retained", 1},
		{"exited", "other", "retained", 1},
		{"exited", "old", "removed", 2},
	} {
		fixture.calls = nil
		fixture.response = encode(tc.status, tc.owner)
		got, err := cleanup.instance(ctx, old, true)
		if err != nil || got.State != tc.want || len(fixture.calls) != tc.calls {
			t.Fatalf("%+v: %+v calls=%v err=%v", tc, got, fixture.calls, err)
		}
		if tc.want == "removed" && strings.Join(fixture.calls[1], " ") != "docker container rm "+id {
			t.Fatalf("unexpected removal %v", fixture.calls[1])
		}
	}
}
