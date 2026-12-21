package runretry

import (
	"context"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

// VerifyExecutedJobs authenticates the frozen execution outcomes for every
// matrix cell of the requested jobs. Mutable status and reused checkpoints
// cannot attest that a pilot actually ran.
func (s *Service) VerifyExecutedJobs(ctx context.Context, runID string, jobIDs []string) error {
	if len(jobIDs) == 0 {
		return ErrInvalid
	}
	if err := tenancy.Check(ctx, s.db, "run.read", "run", runID); err != nil {
		return err
	}
	return configstate.WithReadTxContext(ctx, s.db, func(tx context.Context, _ configstate.DBTX) error {
		l, err := s.load(tx, runID)
		if err != nil {
			return err
		}
		if l.active != "" || l.sourceConflict {
			return ErrBlocked
		}
		records, err := s.records(tx, runID)
		if err != nil {
			return err
		}
		matched := make(map[string]bool, len(jobIDs))
		for _, id := range jobIDs {
			matched[id] = false
		}
		for _, node := range l.graph.Nodes {
			if _, wanted := matched[node.JobID]; !wanted || node.ControlKey != "" {
				continue
			}
			r := records[node.Key]
			if r.origin != "executed" || r.owner == "" || r.source != runID || r.status != "success" || len(r.cipher) == 0 {
				return ErrUnavailable
			}
			outcome, err := s.outcome(tx, l, node, r)
			if err != nil || outcome.ExecutionMode != "real" || !outcome.Complete || outcome.ExternalOutcome == "unknown" {
				return ErrUnavailable
			}
			matched[node.JobID] = true
		}
		for _, found := range matched {
			if !found {
				return ErrUnavailable
			}
		}
		return nil
	})
}
