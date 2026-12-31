// Package delivery binds the authenticated scope to optional delivery services.
package delivery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

type Handler interface {
	Handle(context.Context, string, string, string, json.RawMessage) (any, error)
}
type Exporter interface {
	Handler
	Download(context.Context, string, string, json.RawMessage) (io.ReadCloser, string, error)
}
type Service struct {
	DB                   *sql.DB
	Agents, Environments Handler
	Offline              Exporter
}

var ErrInvalid = errors.New("invalid delivery action")

type rule struct {
	grant string
	admin bool
	write bool
}

var rules = map[string]rule{
	"agents/list":      {admin: true},
	"agents/pair":      {admin: true, write: true},
	"agents/approve":   {admin: true, write: true},
	"agents/revoke":    {admin: true, write: true},
	"agents/pause":     {admin: true, write: true},
	"agents/resume":    {admin: true, write: true},
	"agents/status":    {grant: "pipeline.read"},
	"agents/configure": {grant: "agent.use", write: true},
	"agents/clear":     {grant: "agent.use", write: true},
	"env/list":         {grant: "sandbox.read"},
	"env/preview":      {grant: "sandbox.create"},
	"env/create":       {grant: "sandbox.create", write: true},
	"env/renew":        {grant: "sandbox.renew", write: true},
	"env/cleanup":      {grant: "sandbox.cleanup", write: true},
	"offline/list":     {grant: "offline.read"},
	"offline/preview":  {grant: "offline.read"},
	"offline/create":   {grant: "offline.create", write: true},
	"offline/download": {grant: "offline.export", write: true},
	"offline/receipt":  {grant: "offline.receipt", write: true},
}

func IsWrite(area, action string) bool { return rules[area+"/"+action].write }
func (s *Service) authorize(ctx context.Context, project, area, action string) (string, error) {
	r, ok := rules[area+"/"+action]
	if !ok || strings.ContainsAny(area+action, "/\\") || r.admin != (project == "") || strings.TrimSpace(project) != project || len(project) > 64 || project == "-" {
		return "", ErrInvalid
	}
	principal, on, err := tenancy.CurrentPrincipal(ctx, s.DB)
	if err != nil {
		return "", err
	}
	team := "__single__"
	if on {
		team = principal.TenantID
		if team == "" || team == "__single__" || !principal.Active || r.admin && !principal.InstanceAdmin {
			return "", tenancy.ErrForbidden
		}
	}
	if r.admin {
		return team, tenancy.RequireInstanceAdministrator(ctx, s.DB)
	}
	grants := []string{"project.read", r.grant}
	if area == "agents" && r.write {
		grants = append(grants, "pipeline.edit")
	}
	for _, act := range grants {
		if err := tenancy.Check(ctx, s.DB, act, "project", project); err != nil {
			return "", err
		}
	}
	var id string
	if err := configstate.Queryer(ctx, s.DB).QueryRowContext(ctx, "SELECT id FROM projects WHERE id=?", project).Scan(&id); err != nil || id != project {
		return "", tenancy.ErrForbidden
	}
	return team, nil
}
func (s *Service) Execute(ctx context.Context, project, area, action string, body json.RawMessage) (any, error) {
	team, err := s.authorize(ctx, project, area, action)
	if err != nil {
		return nil, err
	}
	var h Handler
	switch area {
	case "agents":
		h = s.Agents
	case "env":
		h = s.Environments
	case "offline":
		h = s.Offline
	}
	if h == nil || action == "download" {
		return nil, ErrInvalid
	}
	return h.Handle(ctx, team, project, action, body)
}
func (s *Service) Download(ctx context.Context, project string, body json.RawMessage) (io.ReadCloser, string, error) {
	team, err := s.authorize(ctx, project, "offline", "download")
	if err != nil {
		return nil, "", err
	}
	if s.Offline == nil {
		return nil, "", ErrInvalid
	}
	return s.Offline.Download(ctx, team, project, body)
}

// Summary exposes counts only. It never emits credentials, URLs, manifests or node identities.
func (s *Service) Summary(ctx context.Context, project, area string) (any, error) {
	action := "list"
	if area == "agents" {
		action = "status"
	}
	result, err := s.Execute(ctx, project, area, action, json.RawMessage("{}"))
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	var data struct {
		Enabled, Configured, Orphaned bool
		Pool                          string
		Instances, Items              []json.RawMessage
	}
	if err = json.Unmarshal(b, &data); err != nil {
		return nil, err
	}
	if _, err = s.authorize(ctx, project, area, action); err != nil {
		return nil, err
	}
	switch area {
	case "agents":
		return map[string]any{"enabled": data.Enabled, "usesPool": data.Pool != "" || data.Orphaned, "requiresReset": data.Orphaned}, nil
	case "env":
		return map[string]any{"enabled": data.Enabled, "instances": len(data.Instances)}, nil
	default:
		return map[string]any{"configured": data.Configured, "deliveries": len(data.Items)}, nil
	}
}
