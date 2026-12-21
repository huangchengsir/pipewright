package retention

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/artifactstore"

	"github.com/huangchengsir/pipewright/internal/storetest"
)

func TestCleanupPreviewReportsEligibleActiveAndHeldWithoutDeletingAnything(t *testing.T) {
	db := storetest.OpenDB(t)
	service := NewService(db)
	ctx := context.Background()
	project := seedProject(t, db)
	now := time.Now().UTC()
	eligible := insertRun(t, db, project, "success", now.AddDate(0, 0, -45))
	held := insertRun(t, db, project, "success", now.AddDate(0, 0, -44))
	active := insertRun(t, db, project, "running", now.AddDate(0, 0, -43))
	recent := insertRun(t, db, project, "success", now.AddDate(0, 0, -7))
	mustExec(t, db, "INSERT INTO run_retry_refs(owner_attempt_id,producer_attempt_id,producer_node_key,object_key,purpose,created_at) VALUES(?,?,?,'node','recovery',0)", recent, held, "node")

	preview, err := service.PreviewCleanup(ctx, "", now.AddDate(0, 0, -30))
	if err != nil || len(preview.Runs) != 3 || preview.Truncated {
		t.Fatalf("cutoff preview: %+v, err=%v", preview, err)
	}
	if item := preview.Runs[0]; item.ID != eligible || !item.RecordEligible || item.RecordBlockedBy != "" {
		t.Fatalf("eligible run: %+v", item)
	}
	if item := preview.Runs[1]; item.ID != held || item.RecordEligible || item.RecordBlockedBy != "run_resource_hold" {
		t.Fatalf("held run: %+v", item)
	}
	if item := preview.Runs[2]; item.ID != active || item.RecordEligible || item.RecordBlockedBy != "run_active" {
		t.Fatalf("active run: %+v", item)
	}
	preview, err = service.PreviewCleanup(ctx, recent, time.Time{})
	if err != nil || len(preview.Runs) != 1 || preview.Runs[0].ID != recent {
		t.Fatalf("single run preview: %+v, err=%v", preview, err)
	}
	if count := countRuns(t, db); count != 4 {
		t.Fatalf("preview changed run records: count=%d", count)
	}
}

func TestCleanupRemovesOwnedJarPreservesSharedAndCanRepeat(t *testing.T) {
	db := storetest.OpenDB(t)
	dir := t.TempDir()
	artifacts, err := artifactstore.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(db).WithManualResources(artifacts, nil)
	project := seedProject(t, db)
	now := time.Now()
	old := insertRun(t, db, project, "success", now.Add(-48*time.Hour))
	recent := insertRun(t, db, project, "success", now.Add(-24*time.Hour))
	held := insertRun(t, db, project, "failed", now.Add(-time.Hour))
	addJar := func(runID, name, payload string) string {
		t.Helper()
		ref, size, err := artifacts.Put(strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `INSERT INTO run_artifacts(id,run_id,type,name,reference,size_bytes,metadata_json,created_at)
		 VALUES(?,?,'jar',?,?,?,'{"stored":true}',?)`, runID+"-"+name, runID, name, ref, size, now.UTC().Format(time.RFC3339))
		return ref
	}
	owned := addJar(old, "owned.jar", "owned jar bytes")
	shared := addJar(old, "shared.jar", "shared jar bytes")
	addJar(recent, "shared.jar", "shared jar bytes")
	pinned := addJar(held, "pinned.jar", "pinned jar bytes")
	mustExec(t, db, "INSERT INTO run_retry_refs(owner_attempt_id,producer_attempt_id,producer_node_key,object_key,purpose,created_at) VALUES(?,?,?,'node','recovery',0)", recent, held, "node")
	ctx := context.Background()
	preview, err := svc.PreviewCleanup(ctx, old, time.Time{})
	if err != nil || len(preview.Runs) != 1 || len(preview.Runs[0].Resources) != 2 ||
		preview.Runs[0].Resources[0].State != "eligible" || preview.Runs[0].Resources[1].Reason != "shared" {
		t.Fatalf("preview: %+v, %v", preview, err)
	}
	results, err := svc.Cleanup(ctx, []string{old, held})
	if err != nil || len(results) != 2 || !results[0].Deleted || results[1].Deleted ||
		results[1].BlockedBy != "run_resource_hold" || results[0].Resources[0].State != "removed" {
		t.Fatalf("apply: %+v, %v", results, err)
	}
	if artifacts.Has(owned) || !artifacts.Has(shared) || !artifacts.Has(pinned) || runExists(t, db, old) || !runExists(t, db, held) {
		t.Fatal("unexpected artifact or record cleanup")
	}
	repeat, err := svc.Cleanup(ctx, []string{old})
	if err != nil || len(repeat) != 1 || !repeat[0].Deleted || repeat[0].Resources[0].State != "removed" {
		t.Fatalf("repeated receipt: %+v, %v", repeat, err)
	}
}
