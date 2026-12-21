package library

import (
	"context"
	"errors"
	"testing"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/pipeline"
)

func TestCustomNodeRolloutPreservesSnapshotAndLocalChanges(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	nodes := NewCustomNodeService(db)
	versions := nodes.(CustomNodeVersions)
	service := pipeline.New(db)
	rollout := NewCustomNodeRollout(db, service, nodes)
	v1 := CustomNodeInput{Name: "common", NodeType: "build", Summary: "Old", Config: map[string]any{"newField": "before", "local": "default", "shared": "old", "structured": map[string]any{"path": "before"}}}
	node, err := nodes.Create(ctx, v1)
	if err != nil {
		t.Fatal(err)
	}
	projects := []string{seedProject(t, db), seedProject(t, db)}
	for i, p := range projects {
		spec := sampleSpec()
		job := &spec.Stages[1].Jobs[0]
		job.ReusableNode = &pipeline.ReusableNodeSource{NodeID: node.ID, Version: 1}
		job.Config = map[string]any{"newField": "before", "local": "custom", "shared": "old", "structured": `{"path":"before"}`}
		job.Summary = "Old"
		if i != 0 {
			job.Config["shared"] = "local-conflict"
		}
		spec.Stages[1].Jobs = append(spec.Stages[1].Jobs, pipeline.Job{ID: "next", Name: "Next", Type: "script", Needs: []string{job.ID}})
		if _, err = service.Save(ctx, p, spec); err != nil {
			t.Fatal(err)
		}
	}
	if err = nodes.Delete(ctx, node.ID); !errors.Is(err, ErrCustomNodeInUse) {
		t.Fatalf("in-use delete: %v", err)
	}
	v2 := CustomNodeInput{Name: "common", NodeType: "build", Summary: "New", Config: map[string]any{"newField": "after", "local": "default", "shared": "new", "structured": map[string]any{"path": "after"}}}
	draft, err := nodes.Update(ctx, node.ID, v2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = versions.PublishVersion(ctx, node.ID, 1, draftStamp(node.UpdatedAt)); !errors.Is(err, configstate.ErrConflict) {
		t.Fatalf("stale draft published: %v", err)
	}
	version, err := versions.PublishVersion(ctx, node.ID, 1, draftStamp(draft.UpdatedAt))
	if err != nil || version.Version != 2 {
		t.Fatalf("publish: %+v %v", version, err)
	}
	old, err := versions.GetVersion(ctx, node.ID, 1)
	if err != nil || old.Config["newField"] != "before" {
		t.Fatalf("v1 changed: %+v %v", old, err)
	}
	previews, _, err := rollout.List(ctx, node.ID, 2, "")
	if err != nil || len(previews) != 2 {
		t.Fatalf("preview: %+v %v", previews, err)
	}
	ok, conflict := previews[0], previews[1]
	if ok.ProjectID != projects[0] {
		ok, conflict = conflict, ok
	}
	if !ok.CanApply || conflict.CanApply || len(conflict.Jobs[0].Conflicts) != 1 {
		t.Fatalf("plans: %+v %+v", ok, conflict)
	}
	if err = rollout.Apply(ctx, conflict.ProjectID, node.ID, 2, conflict.Revision); !errors.Is(err, ErrRolloutConflict) {
		t.Fatalf("conflict apply: %v", err)
	}
	spec, jobIDs, err := rollout.TrialSpec(ctx, ok.ProjectID, node.ID, 2, ok.Revision)
	if err != nil || len(jobIDs) != 1 || jobIDs[0] != "j2" {
		t.Fatalf("trial: %+v %v", jobIDs, err)
	}
	job := spec.Stages[1].Jobs[0]
	if job.Config["newField"] != "after" || job.Config["local"] != "custom" || job.ReusableNode.Version != 2 {
		t.Fatalf("candidate: %+v", job)
	}
	if structured, ok := job.Config["structured"].(map[string]any); !ok || structured["path"] != "after" {
		t.Fatal("an unchanged structured value inserted by the canvas was not upgraded")
	}
	stored, err := service.Get(ctx, ok.ProjectID)
	if err != nil || stored.Spec.Stages[1].Jobs[0].ReusableNode.Version != 1 {
		t.Fatalf("trial mutated saved pipeline: %v", err)
	}
	if err = rollout.Apply(ctx, ok.ProjectID, node.ID, 2, ok.Revision-1); !errors.Is(err, configstate.ErrConflict) {
		t.Fatalf("stale apply: %v", err)
	}
	if err = rollout.Apply(ctx, ok.ProjectID, node.ID, 2, ok.Revision); err != nil {
		t.Fatal(err)
	}
	stored, err = service.Get(ctx, ok.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	jobs := stored.Spec.Stages[1].Jobs
	if jobs[0].ReusableNode.Version != 2 || jobs[0].ID != "j2" || jobs[0].Config["local"] != "custom" || jobs[1].Needs[0] != "j2" {
		t.Fatalf("adopted: %+v", jobs)
	}
	if err = rollout.Apply(ctx, ok.ProjectID, node.ID, 1, ok.Revision+1); err != nil {
		t.Fatal(err)
	}
	stored, err = service.Get(ctx, ok.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if got := stored.Spec.Stages[1].Jobs[0]; got.ReusableNode.Version != 1 || got.Config["newField"] != "before" || got.Config["local"] != "custom" {
		t.Fatalf("rollback: %+v", got)
	}
}
