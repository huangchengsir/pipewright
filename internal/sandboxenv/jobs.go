package sandboxenv

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/huangchengsir/pipewright/internal/deliverydb"
	"github.com/huangchengsir/pipewright/internal/maintenance"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

const jobLimit = 12 * time.Minute

type Resource struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	ID      string `json:"id"`
	Service string `json:"service,omitempty"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
}

type provider interface {
	binding() string
	check(context.Context, []Node) error
	foundation(string, []Node, string) []Resource
	workload(string, Node) Resource
	create(context.Context, string, Resource, Node, Limits) (string, error)
	ready(context.Context, string, Resource, Node) (string, error)
	remove(context.Context, string, Resource) error
}

func prefix(id string) string { return "pw-" + strings.ReplaceAll(id, "-", "") }
func resource(kind, name, service string) Resource {
	return Resource{Kind: kind, Name: name, Service: service, Status: "pending"}
}
func reason(err error) string {
	for _, v := range []error{errInvalid, errIdentity, errHealth, errShared, errUnknown, errUnavailable, errArtifact, errQuota} {
		if errors.Is(err, v) {
			return v.Error()
		}
	}
	if errors.Is(err, tenancy.ErrForbidden) {
		return "sandbox_forbidden"
	}
	return errUnknown.Error()
}

type guardKey struct{}
type receiptsKey struct{}

func received(ctx context.Context, kind, name string) (Resource, error) {
	records, _ := ctx.Value(receiptsKey{}).([]Resource)
	for _, r := range records {
		if r.Kind == kind && r.Name == name && r.ID != "" {
			return r, nil
		}
	}
	return Resource{}, errIdentity
}

func guard(ctx context.Context) error {
	if ctx.Err() != nil {
		return errUnknown
	}
	if check, ok := ctx.Value(guardKey{}).(func() error); ok {
		return check()
	}
	return nil
}

func (s *Service) provision(parent context.Context, c Scope, v state, ops provider) {
	ctx, cancel := context.WithTimeout(parent, jobLimit)
	defer cancel()
	approval := v.Approval
	ctx = context.WithValue(ctx, guardKey{}, func() error { return s.access(ctx, c, approval, "create") })
	var mu sync.Mutex
	var entry string
	owner := prefix(v.ID)
	budget := v.Limits
	nodes := map[string]Node{}
	for _, n := range v.Services {
		nodes[n.Name] = n
	}
	// An intent reaches storage before any mutation. Unknown receipts are never
	// reconstructed from a matching name, even after a process restart.
	start := func(r Resource, probe bool) error {
		if e := guard(ctx); e != nil {
			return e
		}
		mu.Lock()
		i := len(v.Resources)
		v.Resources = append(v.Resources, r)
		e := s.save(parent, c, &v)
		receipts := slices.Clone(v.Resources[:i])
		mu.Unlock()
		if e != nil {
			return e
		}
		node := nodes[r.Service]
		r.ID, e = ops.create(context.WithValue(ctx, receiptsKey{}, receipts), owner, r, node, budget)
		if e == nil && r.ID == "" {
			e = errUnknown
		}
		r.Status = "created"
		if e != nil {
			r.Status = "unknown"
			r.Reason = reason(e)
		}
		mu.Lock()
		v.Resources[i] = r
		saveErr := s.save(parent, c, &v)
		mu.Unlock()
		if saveErr != nil {
			return saveErr
		}
		if e != nil || !probe {
			return e
		}
		endpoint, e := ops.ready(ctx, owner, r, node)
		r.Status = "ready"
		if e != nil {
			r.Status = "failed"
			r.Reason = reason(e)
		}
		mu.Lock()
		defer mu.Unlock()
		if e == nil && r.Service == v.Approval.Entry {
			entry = endpoint
		}
		v.Resources[i] = r
		if saveErr = s.save(parent, c, &v); saveErr != nil {
			return saveErr
		}
		return e
	}
	execute := func() error {
		waves, e := layers(v.Services)
		if e != nil {
			return e
		}
		for _, r := range ops.foundation(owner, v.Services, v.Approval.Entry) {
			if e = start(r, false); e != nil {
				return e
			}
		}
		for _, wave := range waves {
			results := make(chan error, len(wave))
			for _, node := range wave {
				go func() { results <- start(ops.workload(owner, node), true) }()
			}
			var first error
			for range wave {
				if outcome := <-results; outcome != nil && first == nil {
					first = outcome
				}
			}
			if first != nil {
				return first
			}
		}
		if entry == "" {
			return errHealth
		}
		return guard(ctx)
	}
	if e := execute(); e != nil {
		v.Status = "failed"
		v.Reason = reason(e)
		v.Entry = ""
	} else {
		v.Entry = entry
		v.Status = "ready"
	}
	_ = s.save(parent, c, &v)
}

func (s *Service) cleanup(ctx context.Context, c Scope, v state, system bool) (any, error) {
	switch v.Status {
	case "ready", "failed", "retained":
	default:
		return nil, deliverydb.ErrConflict
	}
	release, err := maintenance.Enter(ctx, s.db, "sandbox_cleanup")
	if err != nil {
		return nil, errUnavailable
	}
	v.Resources = slices.Clone(v.Resources)
	v.Status = "cleaning"
	v.Reason = ""
	v.Entry = ""
	v.Deadline = s.now().Add(jobLimit + time.Minute)
	var e error
	if system {
		e = s.save(ctx, c, &v)
	} else {
		e = s.transition(ctx, c, &v, "cleanup")
	}
	if e != nil {
		release()
		return nil, e
	}
	output := v.Instance
	output.Resources = slices.Clone(v.Resources)
	go func() { defer release(); s.remove(context.WithoutCancel(ctx), c, v) }()
	return output, nil
}

func (s *Service) remove(parent context.Context, c Scope, v state) {
	ctx, cancel := context.WithTimeout(parent, jobLimit)
	defer cancel()
	ctx = context.WithValue(ctx, guardKey{}, func() error { return s.access(ctx, c, v.Approval, "cleanup") })
	execute := func() error {
		if e := guard(ctx); e != nil {
			return e
		}
		ops, e := s.provider(ctx, c.Target)
		if e != nil {
			return e
		}
		if ops.binding() != v.Binding {
			return errIdentity
		}
		if e = ops.check(ctx, nil); e != nil {
			return e
		}
		if verifier, ok := ops.(interface {
			verify(context.Context, string, []Resource) error
		}); ok {
			if e = verifier.verify(ctx, prefix(v.ID), v.Resources); e != nil {
				return e
			}
		}
		// Withdraw the entrance first, then reverse the dependency graph.
		order := make([]int, 0, len(v.Resources))
		for i := len(v.Resources) - 1; i >= 0; i-- {
			r := v.Resources[i]
			if r.Service == v.Approval.Entry && (r.Kind == "container" || r.Kind == "services") {
				order = append([]int{i}, order...)
			} else {
				order = append(order, i)
			}
		}
		for _, i := range order {
			r := &v.Resources[i]
			if r.Status == "removed" {
				continue
			}
			if e = guard(ctx); e != nil {
				return e
			}
			if r.ID == "" {
				e = errUnknown
			} else {
				e = ops.remove(context.WithValue(ctx, receiptsKey{}, v.Resources), prefix(v.ID), *r)
			}
			if e != nil {
				r.Status = "retained"
				r.Reason = reason(e)
				return e
			}
			r.Status = "removed"
			r.Reason = ""
			if e = s.save(parent, c, &v); e != nil {
				return e
			}
		}
		return nil
	}
	if e := execute(); e != nil {
		v.Status = "retained"
		v.Reason = reason(e)
	} else {
		v.Status = "removed"
	}
	_ = s.save(parent, c, &v)
}

// Only configured scopes participate. No scan of legacy preview records or
// provider-wide orphan cleanup is performed.
func (s *Service) Run(ctx context.Context) {
	if len(s.scopes) == 0 {
		return
	}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		s.sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
func (s *Service) sweep(ctx context.Context) {
	release, err := maintenance.Enter(ctx, s.db, "sandbox_sweep")
	if err != nil {
		return
	}
	defer release()
	for _, c := range s.scopes {
		list, e := s.states(ctx, c)
		if e != nil {
			continue
		}
		for _, v := range list {
			switch v.Status {
			case "creating", "cleaning":
				if !s.now().Before(v.Deadline) {
					v.Status = "retained"
					v.Entry = ""
					v.Reason = errUnknown.Error()
					_ = s.save(ctx, c, &v)
				}
			case "failed", "ready":
				expired := !s.now().Before(v.Expires)
				if !expired && v.PR == 0 {
					continue
				}
				job, e := s.automatic(ctx, c, v)
				if e != nil {
					if expired {
						v.Status = "retained"
						v.Reason = "sandbox_forbidden"
						v.Entry = ""
						_ = s.save(ctx, c, &v)
					}
					continue
				}
				if expired || s.closed(job, c, v) {
					_, _ = s.cleanup(job, c, v, true)
				}
			}
		}
	}
}
