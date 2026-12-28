package agentpool

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/huangchengsir/pipewright/internal/agentwire"
	"github.com/huangchengsir/pipewright/internal/maintenance"
	"github.com/huangchengsir/pipewright/internal/runretry"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

const (
	queueTimeout  = 2 * time.Minute
	offlineAfter  = 15 * time.Second
	leaseTimeout  = 45 * time.Second
	cancelTimeout = 15 * time.Second
)

type Task struct {
	ID             string `json:"id"`
	PolicyRevision int64  `json:"policyRevision"`
	RunID          string `json:"runId"`
	ProjectID      string `json:"projectId"`
	JobID          string `json:"jobId"`
	Pool           string `json:"pool"`
	State          string `json:"state"`
	Reason         string `json:"reason"`
	NodeID         string `json:"nodeId"`
	Attempt        int    `json:"attempt"`
	Cursor         int64  `json:"cursor"`
	Created        int64  `json:"created"`
	SourceDigest   string `json:"sourceDigest"`
	ResultDigest   string `json:"resultDigest,omitempty"`
	ExitCode       int    `json:"exitCode"`
}

func (t Task) terminal() bool {
	switch t.State {
	case "queued", "leased", "running", "canceling":
		return false
	}
	return true
}

// The lease, source, command, environment, live context and log callbacks
// never enter the metadata store. Only the owning worker can start the job.
type dispatch struct {
	Task
	policy   Policy
	messages chan packet
	done     chan struct{}
}
type packet struct {
	node     node
	req      agentwire.Request
	response chan agentwire.Response
}

func (s *Service) busy(id string) int {
	count := 0
	for _, d := range s.active {
		if d.NodeID == id {
			count++
		}
	}
	return count
}

// FIFO across matching jobs. A full or disconnected pool never blocks
// dispatch for a different pool. Tie-breakers prefer more spare slots.
func (s *Service) candidate(team string, nodes []node, n node) *dispatch {
	for _, id := range s.queue {
		d := s.active[id]
		if d.policy.Team != team || d.State != "queued" || !d.policy.matches(n) {
			continue
		}
		best, free := "", 0
		for _, other := range nodes {
			if other.State != "approved" || !d.policy.matches(other) || s.now().Sub(s.seen[other.ID]) > offlineAfter {
				continue
			}
			count := other.Slots - s.busy(other.ID)
			if count > free || count == free && count > 0 && s.busy(other.ID) < s.busy(best) {
				best, free = other.ID, count
			}
		}
		if best == n.ID {
			return d
		}
	}
	return nil
}

func (s *Service) contact(ctx context.Context, team string, n node, req agentwire.Request, out agentwire.Response) (agentwire.Response, error) {
	s.mu.Lock()
	s.seen[n.ID] = s.now()
	d := s.active[req.ID]
	if req.Action == "poll" {
		if n.State != "approved" || len(s.queue) == 0 || s.busy(n.ID) >= n.Slots {
			s.mu.Unlock()
			return out, nil
		}
		s.mu.Unlock()
		nodes, err := s.nodes(ctx, team)
		if err != nil {
			return out, err
		}
		s.mu.Lock()
		d = s.candidate(team, nodes, n)
		if d == nil {
			s.mu.Unlock()
			return out, nil
		}
	} else if d == nil || d.policy.Team != team || d.NodeID != n.ID {
		s.mu.Unlock()
		// A lost acknowledgment never grants permission to re-run the job.
		out.Cancel = true
		return out, nil
	}
	s.mu.Unlock()
	// Empty polls are heartbeats. During maintenance, skip new assignments
	// while continuing to accept logs, cancellation and completion receipts.
	if req.Action == "poll" {
		leave, err := maintenance.Enter(ctx, s.db, "agent_claim")
		if err != nil {
			return out, nil
		}
		defer leave()
	}
	p := packet{n, req, make(chan agentwire.Response, 1)}
	select {
	case <-d.done:
		out.Cancel = true
		return out, nil
	case <-ctx.Done():
		return out, ctx.Err()
	case d.messages <- p:
	}
	select {
	case res := <-p.response:
		return res, nil
	case <-ctx.Done():
		return out, ctx.Err()
	}
}

func (s *Service) blocked(ctx context.Context, p Policy) string {
	nodes, err := s.nodes(ctx, p.Team)
	if err != nil {
		return "unavailable"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	reason := "no_matching_node"
	for _, n := range nodes {
		if !p.matches(n) {
			continue
		}
		if n.State == "paused" && reason == "no_matching_node" {
			reason = "paused"
		}
		if n.State != "approved" {
			continue
		}
		if s.now().Sub(s.seen[n.ID]) > offlineAfter {
			if reason != "busy" {
				reason = "offline"
			}
			continue
		}
		if s.busy(n.ID) < n.Slots {
			return "waiting"
		}
		reason = "busy"
	}
	return reason
}

func (s *Service) verify(ctx context.Context, p Policy) error {
	if err := tenancy.VerifyExecution(ctx); err != nil {
		return err
	}
	current, err := s.Resolve(ctx, p.Project)
	if err != nil {
		return err
	}
	if p.Team != current.Team || p.Revision != current.Revision || current.Pool == "" || p.Pool != current.Pool || p.Platform != current.Platform || !slices.Equal(p.Labels, current.Labels) {
		return ErrChanged
	}
	return nil
}

// Execute is synchronous from the existing DAG worker's perspective. Loss of
// contact after start has unknown outcome; the script retry loop must stop.
func (s *Service) Execute(ctx context.Context, p Policy, runID string, attempt int, job agentwire.Job, workspace string, log func(string, string)) (agentwire.Result, error) {
	var result agentwire.Result
	if workspace == "" {
		return result, ErrInvalid
	}
	if err := job.Validate(); err != nil {
		return result, err
	}
	if err := s.verify(ctx, p); err != nil {
		return result, err
	}
	job.ID = uuid.NewString()
	job.Lease = agentwire.Token()
	nodeRef, _ := runretry.NodeFrom(ctx)
	t := Task{ID: job.ID, ProjectID: p.Project, Pool: p.Pool, State: "queued", Reason: s.blocked(ctx, p), RunID: runID, JobID: nodeRef.ExecutionJobID, Created: s.now().Unix(), Attempt: attempt, SourceDigest: job.Workspace.SHA256, ExitCode: -1, PolicyRevision: p.Revision}
	d := &dispatch{policy: p, messages: make(chan packet), done: make(chan struct{})}
	var rev int64
	persist := func() error {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		r, err := s.records.Put(c, p.Team, taskArea, "", t.ID, rev, t)
		if err != nil {
			return err
		}
		rev = r.Revision
		s.mu.Lock()
		d.Task = t
		s.mu.Unlock()
		return nil
	}
	if err := persist(); err != nil {
		return result, err
	}
	s.mu.Lock()
	s.queue = append(s.queue, t.ID)
	s.active[t.ID] = d
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.active, t.ID)
		s.queue = slices.DeleteFunc(s.queue, func(id string) bool { return id == t.ID })
		close(d.done)
		s.mu.Unlock()
	}()
	if log != nil {
		log("stdout", "Agent · "+p.Pool+" · "+t.Reason)
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	cancelSignal := ctx.Done()
	lastContact := s.now()
	var cancelAt time.Time
	finish := func(state, reason string, err error) (agentwire.Result, error) {
		t.State = state
		t.Reason = reason
		if persist() != nil {
			return agentwire.Result{}, runretry.ErrUnknown
		}
		return result, err
	}
	requestStop := func(reason string) {
		cancelSignal = nil
		cancelAt = s.now()
		t.State = "canceling"
		t.Reason = reason
		_ = persist()
	}
	for {
		select {
		case <-cancelSignal:
			if t.State != "running" {
				return finish("canceled", "", ctx.Err())
			}
			requestStop("cancel_requested")
		case <-ticker.C:
			if t.State == "queued" {
				reason := s.blocked(ctx, p)
				if reason == "no_matching_node" || s.now().Sub(time.Unix(t.Created, 0)) > queueTimeout {
					return finish("failed", reason, ErrChanged)
				}
				if reason != t.Reason {
					t.Reason = reason
					if err := persist(); err != nil {
						return result, err
					}
				}
			}
			if t.State == "canceling" {
				if s.now().Sub(cancelAt) > cancelTimeout {
					return finish("unknown", "lease_expired", runretry.ErrUnknown)
				}
				continue
			}
			if t.State != "queued" && s.now().Sub(lastContact) > leaseTimeout {
				if t.State == "leased" {
					return finish("failed", "lease_expired", ErrChanged)
				}
				return finish("unknown", "lease_expired", runretry.ErrUnknown)
			}
			if err := s.verify(ctx, p); err != nil {
				if t.State != "running" {
					return finish("failed", "permission_changed", err)
				}
				requestStop("permission_changed")
			}
		case msg := <-d.messages:
			req := msg.req
			out := agentwire.Response{State: msg.node.State, Slots: msg.node.Slots, Cancel: true}
			if req.Action == "poll" && t.State == "queued" {
				fresh, err := s.getNode(ctx, p.Team, msg.node.ID)
				if err != nil || fresh.State != "approved" || fresh.Revision != msg.node.Revision || s.verify(ctx, p) != nil {
					msg.response <- out
					continue
				}
				t.NodeID = msg.node.ID
				t.State = "leased"
				t.Reason = ""
				if err = persist(); err != nil {
					msg.response <- out
					return result, err
				}
				lastContact = s.now()
				out.Job = &job
				out.Cancel = false
				msg.response <- out
				continue
			}
			if req.ID != t.ID || msg.node.ID != t.NodeID || req.Lease != job.Lease {
				msg.response <- out
				continue
			}
			lastContact = s.now()
			switch req.Action {
			case "start":
				fresh, err := s.getNode(ctx, p.Team, msg.node.ID)
				if t.State == "leased" && err == nil && fresh.State == "approved" && fresh.Revision == msg.node.Revision && s.verify(ctx, p) == nil {
					t.State = "running"
					if persist() != nil {
						msg.response <- out
						return result, runretry.ErrUnknown
					}
					out.Cancel = false
				}
			case "update":
				if t.State == "running" && s.verify(ctx, p) == nil && validBatch(req, t.Cursor) {
					for i, line := range req.Lines {
						if req.Cursor+int64(i) < t.Cursor {
							continue
						}
						if log != nil {
							log(line.Stream, line.Text)
						}
						t.Cursor++
					}
					if len(req.Lines) > 0 && persist() != nil {
						msg.response <- out
						return result, runretry.ErrUnknown
					}
					out.Cancel = false
				}
			case "finish":
				if (t.State == "running" || t.State == "canceling") && req.Result != nil {
					result = *req.Result
					t.ExitCode = result.ExitCode
					state, reason := "succeeded", ""
					var err error
					switch {
					case result.Unknown:
						state, reason, err = "unknown", "execution_unknown", runretry.ErrUnknown
					case result.Canceled:
						state, err = "canceled", context.Canceled
					case t.State == "canceling" || ctx.Err() != nil:
						state, reason, err = "unknown", "cancel_unconfirmed", runretry.ErrUnknown
					case result.ExitCode != 0:
						state, err = "failed", errors.New("agent script failed")
					// Replace verifies the digest and safely extracts into staging.
					// Keep the lease running until the verified tree is installed.
					case req.Cursor != t.Cursor || s.verify(ctx, p) != nil || result.Workspace.Replace(ctx, workspace) != nil || ctx.Err() != nil:
						state, reason, err = "unknown", "unverified_output", runretry.ErrUnknown
					default:
						t.ResultDigest = result.Workspace.SHA256
					}
					r, e := finish(state, reason, err)
					out.Cancel = false
					msg.response <- out
					return r, e
				}
			}
			msg.response <- out
		}
	}
}

func validBatch(req agentwire.Request, cursor int64) bool {
	if req.Cursor < 0 || req.Cursor > cursor || len(req.Lines) > 64 {
		return false
	}
	for _, line := range req.Lines {
		if (line.Stream != "stdout" && line.Stream != "stderr") || len(line.Text) > agentwire.MaxLogLine || strings.ContainsAny(line.Text, "\r\n") {
			return false
		}
	}
	return true
}
