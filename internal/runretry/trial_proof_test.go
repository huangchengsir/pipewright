package runretry

import (
	"errors"
	"testing"

	"github.com/huangchengsir/pipewright/internal/storetest"
)

func TestReusableNodeTrialProofRequiresAuthenticatedRealOutcome(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t, storetest.Open(t))
	if err := f.s.Settle(ctx, f.root); err != nil {
		t.Fatal(err)
	}
	// The fixture finishes nodes directly. Mark only A as having entered the
	// executor so that its genuine encrypted fixture checkpoint can be checked.
	if _, err := f.db.Exec("UPDATE run_retry_nodes SET owner_epoch='fixture' WHERE attempt_id=? AND node_key=?", f.root, f.nodes["a"].Key); err != nil {
		t.Fatal(err)
	}
	if err := f.s.VerifyExecutedJobs(ctx, f.root, []string{"a"}); err != nil {
		t.Fatalf("valid checkpoint rejected: %v", err)
	}
	if err := f.s.VerifyExecutedJobs(ctx, f.root, []string{"a", "c"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("skipped job was accepted: %v", err)
	}
	if _, err := f.db.Exec("UPDATE run_retry_nodes SET ciphertext=NULL WHERE attempt_id=? AND node_key=?", f.root, f.nodes["a"].Key); err != nil {
		t.Fatal(err)
	}
	if err := f.s.VerifyExecutedJobs(ctx, f.root, []string{"a"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("plain success flags were accepted: %v", err)
	}
}
