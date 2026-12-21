package trigger

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGitHubEventFiltersAndRefSelection(t *testing.T) {
	const repository = `"repository":{"full_name":"acme/shop"}`
	sha := strings.Repeat("a", 40)
	events := Events{Push: true, Tag: true, PullRequest: true, Release: true}
	for _, fixture := range []struct {
		name   string
		event  string
		fields string
		ref    string
	}{
		{"branch preserves slash", "push", `"ref":"refs/heads/feature/pay","after":"` + sha + `"`, "feature/pay"},
		{"tag", "push", `"ref":"refs/tags/v3.0.0","after":"` + sha + `"`, "v3.0.0"},
		{"deleted branch", "push", `"ref":"refs/heads/main","deleted":true,"after":"` + sha + `"`, ""},
		{"zero commit", "push", `"ref":"refs/heads/main","after":"` + strings.Repeat("0", 40) + `"`, ""},
		{"invalid branch", "push", `"ref":"refs/heads/../main","after":"` + sha + `"`, ""},
		{"GitHub release needs exact tag resolution", "release", `"action":"published","release":{"tag_name":"v3.0.0"}`, ""},
		{"same repository PR", "pull_request", `"action":"synchronize","pull_request":{"head":{"ref":"feature/pay","sha":"` + sha + `","repo":{"full_name":"acme/shop"}}}`, "feature/pay"},
		{"fork PR", "pull_request", `"action":"opened","pull_request":{"head":{"ref":"feature/pay","sha":"` + sha + `","repo":{"full_name":"fork/shop"}}}`, ""},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			var payload gitHubPayload
			if err := json.Unmarshal([]byte("{"+repository+","+fixture.fields+"}"), &payload); err != nil {
				t.Fatal(err)
			}
			got, subscribed, eligible := payload.event(fixture.event, events)
			if got.Branch != fixture.ref || eligible != (fixture.ref != "") || eligible != subscribed {
				t.Fatalf("ref=%q eligible=%v subscribed=%v", got.Branch, eligible, subscribed)
			}
		})
	}
}
