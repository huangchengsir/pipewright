package pipeline

import "testing"

func TestHistoryReportsReusableNodeVersionWithoutShowingSourceID(t *testing.T) {
	job := func(version int64) Spec {
		return Spec{Stages: []Stage{{ID: "build", Jobs: []Job{{
			ID: "compile", Type: "script", Config: map[string]any{"commands": "npm test"},
			ReusableNode: &ReusableNodeSource{NodeID: "private-library-identifier", Version: version},
		}}}}}
	}
	changes := diffHistory(job(1), job(2))
	if len(changes) != 1 || changes[0].ID != "compile" || len(changes[0].Fields) != 1 ||
		changes[0].Fields[0] != "references" || len(changes[0].Details) != 0 {
		t.Fatalf("incorrectly projected version-only change: %+v", changes)
	}
}
