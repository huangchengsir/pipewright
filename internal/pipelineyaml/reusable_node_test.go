package pipelineyaml

import (
	"strings"
	"testing"
)

func TestReusableNodeProvenanceRoundTrip(t *testing.T) {
	doc := `version: 2
stages:
  - id: source
    name: Source
    kind: source
    jobs:
      - id: checkout
        name: Checkout
        type: git_source
  - id: build
    name: Build
    kind: build
    jobs:
      - id: compile
        name: Compile
        type: script
        reusableNode: {nodeId: 851027bb-088f-451a-a9d3-a1d53423c24e, version: 2}
        config: {command: npm ci}
`
	cfg, err := Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Marshal(cfg.Spec)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	if got := parsed.Spec.Stages[1].Jobs[0].ReusableNode; got == nil || got.Version != 2 || got.NodeID != "851027bb-088f-451a-a9d3-a1d53423c24e" {
		t.Fatalf("roundtrip source: %+v", got)
	}
	for _, bad := range []string{strings.Replace(doc, "version: 2}", "version: 0}", 1), strings.Replace(doc, "nodeId: 851027bb-088f-451a-a9d3-a1d53423c24e", "nodeId: other", 1)} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Fatal("accepted malformed reusable source")
		}
	}
}
