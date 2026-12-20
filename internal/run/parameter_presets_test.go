package run

import (
	"context"
	"errors"
	"testing"

	"github.com/huangchengsir/pipewright/internal/configstate"
)

func TestParameterPresetsApplyCurrentDefinitionsAndRevision(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	projectID := seedProject(t, db)
	svc := &parameterService{db: db}
	defs := []ParamDef{
		{Key: "PROFILE", Type: ParamTypeChoice, Options: []string{"fast", "full"}, AllowPreset: true},
		{Key: "DEPLOY", Type: ParamTypeBoolean},
		{Key: "NOTES", Type: ParamTypeString, AllowPreset: true},
		{Key: "WORKERS", Type: ParamTypeNumber, AllowPreset: true},
	}
	if _, err := svc.Save(ctx, projectID, defs); err != nil {
		t.Fatal(err)
	}
	for _, values := range []map[string]string{
		{"OTHER": "x"}, {"PROFILE": "unknown"}, {"DEPLOY": "true"},
		{"NOTES": "free text"}, {"WORKERS": "NaN"}, {"WORKERS": "Infinity"},
	} {
		input := ParameterPreset{Name: "Default", Values: values}
		if _, err := svc.SavePreset(ctx, projectID, input); !errors.Is(err, ErrInvalidParameterPreset) {
			t.Fatalf("invalid preset accepted: %v", err)
		}
	}
	version, err := configstate.ReadRevision(ctx, db, projectID)
	if err != nil {
		t.Fatal(err)
	}
	input := ParameterPreset{Name: "Default", Values: map[string]string{"PROFILE": "fast", "WORKERS": "3"}}
	mutation := &configstate.MutationResult{}
	id, err := svc.SavePreset(configstate.WithMutation(ctx, &version, true, mutation), projectID, input)
	if err != nil || id == "" || mutation.Successful != 1 {
		t.Fatalf("save: %s / %+v / %v", id, mutation, err)
	}
	if _, err := svc.SavePreset(ctx, projectID, input); !errors.Is(err, ErrParameterPresetNameTaken) {
		t.Fatalf("duplicate name: %v", err)
	}
	list, err := svc.ListPresets(ctx, projectID)
	if err != nil || len(list.Items) != 1 || list.Items[0].Values["PROFILE"] != "fast" || list.Items[0].NeedsReview {
		t.Fatalf("current definitions: %+v / %v", list, err)
	}
	if len(list.AllowedKeys) != 2 || list.AllowedKeys[0] != "PROFILE" || list.AllowedKeys[1] != "WORKERS" {
		t.Fatalf("allowed keys: %v", list.AllowedKeys)
	}
	stale := configstate.WithMutation(ctx, &version, true, &configstate.MutationResult{})
	if err := svc.DeletePreset(stale, projectID, id); !errors.Is(err, configstate.ErrConflict) {
		t.Fatalf("stale delete: %v", err)
	}
	defs[0].Options = []string{"full"}
	if _, err := svc.Save(ctx, projectID, defs); err != nil {
		t.Fatal(err)
	}
	list, err = svc.ListPresets(ctx, projectID)
	if err != nil || len(list.Items) != 1 || !list.Items[0].NeedsReview || list.Items[0].Values != nil {
		t.Fatalf("stale list: %+v / %v", list, err)
	}
	input.ID = id
	input.Values["PROFILE"] = "full"
	if updated, err := svc.SavePreset(ctx, projectID, input); err != nil || updated != id {
		t.Fatalf("replace stale preset: %s / %v", updated, err)
	}
	if err := svc.DeletePreset(ctx, projectID, id); err != nil {
		t.Fatal(err)
	}
	list, err = svc.ListPresets(ctx, projectID)
	if err != nil || len(list.Items) != 0 {
		t.Fatalf("deleted preset: %+v / %v", list, err)
	}
}
