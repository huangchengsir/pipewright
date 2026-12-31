package sandboxenv

import (
	"context"
	"encoding/json"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/deliverydb"
	"github.com/huangchengsir/pipewright/internal/previewenv"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

func (s *Service) WithPRChecker(checker previewenv.PRStateChecker) *Service {
	s.checker = checker
	return s
}

func (s *Service) transition(ctx context.Context, c Scope, v *state, action string) error {
	return configstate.WithWriteTxContext(ctx, s.db, func(tx context.Context, _ configstate.DBTX) error {
		if e := s.access(tx, c, v.Approval, action); e != nil {
			return e
		}
		return s.save(tx, c, v)
	})
}

func (s *Service) repository(ctx context.Context, id string) (string, string, error) {
	p, e := s.projects.Get(ctx, id)
	if e != nil {
		return "", "", tenancy.ErrForbidden
	}
	return digest([]string{p.ID, p.RepoURL, p.CredentialID}), p.CredentialID, nil
}

func (s *Service) validatePR(ctx context.Context, c Scope, number int) (string, error) {
	if number == 0 {
		return "", nil
	}
	if number < 0 || number > 2147483647 || s.checker == nil {
		return "", errInvalid
	}
	binding, _, e := s.repository(ctx, c.Project)
	if e != nil {
		return "", e
	}
	status, e := s.checker.State(ctx, c.Project, number)
	if e != nil || status != previewenv.PRStateOpen {
		return "", errRef
	}
	return binding, nil
}

func applicationIDs(c Scope, t Template) map[string]bool {
	ids := map[string]bool{c.Project: true}
	for _, n := range t.Services {
		if n.Project != "" {
			ids[n.Project] = true
		}
	}
	return ids
}

// All providers and trigger types share the same cleanup authorization. Each
// application must remain owned by the original team and visible to the actor.
func (s *Service) approve(ctx context.Context, c Scope, v state) error {
	if e := s.access(ctx, c, v.Approval, "cleanup"); e != nil {
		return e
	}
	var permissions []tenancy.AutomationPermission
	for id := range applicationIDs(c, v.Approval) {
		permissions = append(permissions, tenancy.AutomationPermission{Action: "sandbox.cleanup", ResourceID: id})
	}
	on, e := tenancy.Enabled(ctx, s.db)
	if e != nil {
		return tenancy.ErrForbidden
	}
	if on && v.Approval.Product != "" {
		p, e := s.work.GetProduct(ctx, v.Approval.Product)
		if e != nil {
			return tenancy.ErrForbidden
		}
		permissions = append(permissions, tenancy.AutomationPermission{Action: "product.read", ResourceID: p.ID}, tenancy.AutomationPermission{Action: "business_project.read", ResourceID: p.BusinessProjectID})
	}
	if c.Target.Server != "" {
		server, e := s.servers.Get(ctx, c.Target.Server)
		if e != nil {
			return tenancy.ErrForbidden
		}
		permissions = append(permissions, tenancy.AutomationPermission{Action: "server.use", ResourceID: server.ID}, tenancy.AutomationPermission{Action: "credential.use", ResourceID: server.CredentialID})
	}
	if v.PR > 0 {
		binding, cred, e := s.repository(ctx, c.Project)
		if e != nil || binding != v.Repository {
			return deliverydb.ErrConflict
		}
		if cred != "" {
			permissions = append(permissions, tenancy.AutomationPermission{Action: "credential.use", ResourceID: cred})
		}
	}
	return tenancy.ApproveAutomation(ctx, s.db, "sandbox", v.ID, c.Project, v.Digest, permissions)
}

func (s *Service) automatic(ctx context.Context, c Scope, v state) (context.Context, error) {
	job, err := tenancy.AutomationContext(ctx, s.db, "sandbox", v.ID, v.Digest, func(ctx context.Context, q configstate.DBTX) (string, error) {
		row, e := deliverydb.New(s.db).Get(configstate.WithTxContext(ctx, s.db, q), c.Team, area, c.Project, v.ID)
		var current state
		if e != nil || json.Unmarshal(row.Payload, &current) != nil || current.ID != v.ID || current.Team != c.Team || current.Project != c.Project ||
			current.Binding != v.Binding || current.PR != v.PR || current.Repository != v.Repository ||
			(current.Status != "ready" && current.Status != "failed" && current.Status != "cleaning") {
			return "", tenancy.ErrForbidden
		}
		return current.Digest, nil
	})
	if err != nil || s.access(job, c, v.Approval, "cleanup") != nil {
		return nil, tenancy.ErrForbidden
	}
	return job, nil
}

func (s *Service) closed(ctx context.Context, c Scope, v state) bool {
	if v.PR <= 0 || s.checker == nil {
		return false
	}
	before, _, e := s.repository(ctx, c.Project)
	if e != nil || before != v.Repository {
		return false
	}
	status, e := s.checker.State(ctx, c.Project, v.PR)
	if e != nil || !status.IsClosedOrMerged() {
		return false
	}
	after, _, e := s.repository(ctx, c.Project)
	return e == nil && after == before && tenancy.VerifyExecution(ctx) == nil
}
