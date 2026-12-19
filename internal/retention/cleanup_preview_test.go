package retention

import (
	"context"
	"testing"
	"time"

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
