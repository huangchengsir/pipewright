package sandboxenv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/deliverydb"
	"github.com/huangchengsir/pipewright/internal/maintenance"
	"github.com/huangchengsir/pipewright/internal/previewenv"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/repocache"
	"github.com/huangchengsir/pipewright/internal/target"
	"github.com/huangchengsir/pipewright/internal/tenancy"
	"github.com/huangchengsir/pipewright/internal/vault"
	"github.com/huangchengsir/pipewright/internal/workspace"
)

type Refs interface {
	ListRefs(context.Context, string, string, string) (*repocache.Refs, error)
	ListCommits(context.Context, string, string, string, string, int) ([]repocache.Commit, error)
}

type Service struct {
	db       *sql.DB
	checker  previewenv.PRStateChecker
	projects project.Service
	work     *workspace.Service
	servers  target.Service
	scopes   []Scope
	invalid  bool
	access   func(context.Context, Scope, Template, string) error
	resolve  func(context.Context, string, string) (string, error)
	provider func(context.Context, Target) (provider, error)
	now      func() time.Time
}

func New(path string, db *sql.DB, projects project.Service, work *workspace.Service, refs Refs, secrets vault.Vault, servers target.Service) *Service {
	cfg, e := loadConfig(path)
	s := &Service{db: db, projects: projects, work: work, servers: servers, scopes: cfg.Scopes, invalid: e != nil, now: func() time.Time { return time.Now().UTC().Truncate(time.Second) }}
	s.access = func(ctx context.Context, c Scope, t Template, action string) error {
		team, err := tenancy.ResourceNamespace(ctx, db)
		if err != nil || team != c.Team || tenancy.VerifyExecution(ctx) != nil {
			return tenancy.ErrForbidden
		}
		for id := range applicationIDs(c, t) {
			if tenancy.Check(ctx, db, "project.read", "project", id) != nil || tenancy.Check(ctx, db, "sandbox.read", "project", id) != nil || tenancy.Check(ctx, db, "sandbox."+action, "project", id) != nil {
				return tenancy.ErrForbidden
			}
			if current, err := projects.Get(ctx, id); err != nil || current.ID != id {
				return tenancy.ErrForbidden
			}
			if t.Product != "" {
				apps, err := work.ListApplications(ctx, workspace.ApplicationFilter{ApplicationID: id, ProductID: t.Product, IdentityOnly: true, Page: 1, PageSize: 1})
				if err != nil || len(apps.Items) != 1 || apps.Items[0].Project.ID != id || apps.Items[0].ProductID != t.Product {
					return tenancy.ErrForbidden
				}
			}
		}
		if c.Target.Server != "" && action != "read" && tenancy.Check(ctx, db, "server.use", "server", c.Target.Server) != nil {
			return tenancy.ErrForbidden
		}
		return nil
	}
	s.resolve = func(ctx context.Context, id, ref string) (string, error) {
		p, err := projects.Get(ctx, id)
		if err != nil || refs == nil || vault.AuthorizeUse(ctx, secrets, p.CredentialID) != nil {
			return "", tenancy.ErrForbidden
		}
		auth, release, err := vault.AcquireGitAuth(ctx, secrets, p.CredentialID)
		if err != nil {
			return "", errRef
		}
		defer release()
		names, err := refs.ListRefs(ctx, p.RepoURL, auth.Username, auth.Token)
		if err != nil || names == nil {
			return "", errRef
		}
		kind, branch, _ := strings.Cut(ref, ":")
		set := names.Branches
		if kind == "tag" {
			set = names.Tags
		}
		for _, r := range set {
			if r.Name != branch {
				continue
			}
			sha := r.Commit
			if kind == "tag" {
				// Peel annotated tags rather than treating the tag object's ID as a commit.
				log, e := refs.ListCommits(ctx, p.RepoURL, auth.Username, auth.Token, "refs/tags/"+branch, 1)
				if e != nil || len(log) != 1 {
					return "", errRef
				}
				sha = log[0].SHA
			}
			current, e := projects.Get(ctx, id)
			if e != nil || current.RepoURL != p.RepoURL || current.CredentialID != p.CredentialID || vault.AuthorizeUse(ctx, secrets, p.CredentialID) != nil {
				return "", tenancy.ErrForbidden
			}
			if commitRE.MatchString(sha) {
				return sha, nil
			}
		}
		return "", errRef
	}
	s.provider = func(ctx context.Context, t Target) (provider, error) {
		if t.Provider == "docker" {
			return dockerProvider(ctx, t, servers)
		}
		return kubernetesProvider(t)
	}
	return s
}

type input struct {
	PR       int               `json:"prNumber,omitempty"`
	Project  string            `json:"projectId"`
	Template string            `json:"templateId"`
	ID       string            `json:"id"`
	Revision int64             `json:"revision"`
	Name     string            `json:"name"`
	Hours    int               `json:"hours"`
	Refs     map[string]string `json:"refs"`
	Digest   string            `json:"digest"`
	Request  string            `json:"requestId"`
}
type Plan struct {
	PR int `json:"prNumber,omitempty"`
	Template
	Limits
	Environment string    `json:"name"`
	Digest      string    `json:"digest"`
	Expires     time.Time `json:"expiresAt"`
}
type Instance struct {
	PR         int        `json:"prNumber,omitempty"`
	ID         string     `json:"id"`
	Revision   int64      `json:"revision"`
	Name       string     `json:"name"`
	TemplateID string     `json:"templateId"`
	Provider   string     `json:"provider"`
	Entry      string     `json:"entry"`
	Services   []Node     `json:"services"`
	Resources  []Resource `json:"resources"`
	Status     string     `json:"status"`
	Reason     string     `json:"reason,omitempty"`
	Expires    time.Time  `json:"expiresAt"`
	Limits
}
type state struct {
	Repository string
	Team       string
	Project    string
	Instance
	Approval Template
	Binding  string
	Request  string
	Digest   string
	Deadline time.Time
	Started  time.Time
}
type listing struct {
	Enabled   bool       `json:"enabled"`
	Templates []Template `json:"templates"`
	Instances []Instance `json:"instances"`
}

const area = "sandbox"

func (s *Service) states(ctx context.Context, c Scope) ([]state, error) {
	rows, e := deliverydb.New(s.db).List(ctx, c.Team, area, c.Project)
	if e != nil {
		return nil, errUnavailable
	}
	list := make([]state, 0, len(rows))
	for _, r := range rows {
		var v state
		if json.Unmarshal(r.Payload, &v) != nil || v.ID != r.ID || v.Team != c.Team || v.Project != c.Project || v.Revision != r.Revision {
			return nil, errUnavailable
		}
		list = append(list, v)
	}
	return list, nil
}

func (s *Service) save(ctx context.Context, c Scope, v *state) error {
	next := *v
	next.Team = c.Team
	next.Project = c.Project
	next.Revision++
	_, e := deliverydb.New(s.db).Put(ctx, c.Team, area, c.Project, v.ID, v.Revision, next)
	if e != nil {
		return deliverydb.ErrConflict
	}
	v.Revision = next.Revision
	return nil
}

func (s *Service) Handle(ctx context.Context, team, projectID, action string, body json.RawMessage) (any, error) {
	var in input
	if s.invalid {
		return nil, errUnavailable
	}
	if decode(body, &in) != nil || in.Project != "" && in.Project != projectID {
		return nil, errInvalid
	}
	out := listing{Templates: []Template{}, Instances: []Instance{}}
	c := Scope{Team: team, Project: projectID}
	for _, scope := range s.scopes {
		if scope.Team == team && scope.Project == projectID {
			c = scope
			out.Enabled = true
			break
		}
	}
	if e := s.access(ctx, c, Template{}, "read"); e != nil {
		return nil, e
	}
	if !out.Enabled && action != "list" {
		return nil, errUnavailable
	}
	list, e := s.states(ctx, c)
	if e != nil {
		return nil, e
	}
	switch action {
	case "list":
		for _, m := range c.Templates {
			t := c.view(m)
			if s.access(ctx, c, t, "read") == nil {
				out.Templates = append(out.Templates, t)
			}
		}
		for _, v := range list {
			if s.access(ctx, c, v.Approval, "read") == nil {
				out.Instances = append(out.Instances, v.Instance)
			}
		}
		slices.SortFunc(out.Instances, func(a, b Instance) int { return b.Expires.Compare(a.Expires) })
		return out, nil
	case "preview", "create":
		if action == "create" {
			if !idRE.MatchString(in.Request) || len(in.Request) < 8 || len(in.Digest) != 64 {
				return nil, errInvalid
			}
			for _, v := range list {
				if v.Request == in.Request {
					if s.access(ctx, c, v.Approval, "create") != nil {
						return nil, tenancy.ErrForbidden
					}
					if v.Digest != in.Digest {
						return nil, deliverydb.ErrConflict
					}
					return v.Instance, nil
				}
			}
		}
		return s.plan(ctx, c, in, action == "create", list)
	case "renew", "cleanup":
		for _, v := range list {
			if v.ID != in.ID {
				continue
			}
			if e := s.access(ctx, c, v.Approval, action); e != nil {
				return nil, e
			}
			if in.Revision != v.Revision {
				return nil, deliverydb.ErrConflict
			}
			if action == "renew" {
				if v.Status != "ready" || !v.Expires.After(s.now()) || in.Hours < 1 || in.Hours > v.Approval.MaxHours {
					return nil, errInvalid
				}
				after := v.Expires.Add(time.Duration(in.Hours) * time.Hour)
				if after.After(v.Started.Add(time.Duration(v.Approval.MaxHours) * time.Hour)) {
					return nil, errInvalid
				}
				found := false
				for _, m := range c.Templates {
					if m.ID == v.TemplateID && c.view(m).Revision == v.Approval.Revision {
						found = true
					}
				}
				if !found {
					return nil, deliverydb.ErrConflict
				}
				v.Expires = after
				if e := s.transition(ctx, c, &v, "renew"); e != nil {
					return nil, e
				}
				return v.Instance, nil
			}
			return s.cleanup(ctx, c, v, false)
		}
		return nil, sql.ErrNoRows
	}
	return nil, errInvalid
}

func capacity(c Scope, list []state, add Limits) error {
	count := 0
	for _, v := range list {
		if v.Status != "removed" {
			add.add(v.Limits)
			count++
		}
	}
	if !add.fits(c.Budget) || count >= c.MaxInstances {
		return errQuota
	}
	return nil
}

func (s *Service) plan(ctx context.Context, c Scope, in input, create bool, list []state) (any, error) {
	var m Spec
	for _, spec := range c.Templates {
		if spec.ID == in.Template {
			m = spec
		}
	}
	if m.ID == "" || len(in.Name) > 100 || strings.TrimSpace(in.Name) == "" || strings.ContainsAny(in.Name, "\r\n\x00") || in.Hours < 1 || in.Hours > m.MaxHours {
		return nil, errInvalid
	}
	t := c.view(m)
	if e := s.access(ctx, c, t, "create"); e != nil {
		return nil, e
	}
	if e := s.access(ctx, c, t, "cleanup"); e != nil {
		return nil, e
	}
	if t.Revision != in.Revision {
		return nil, deliverydb.ErrConflict
	}
	repository, err := s.validatePR(ctx, c, in.PR)
	if err != nil {
		return nil, err
	}
	p := Plan{Template: t, Environment: in.Name, PR: in.PR}
	p.Services = slices.Clone(t.Services)
	used := 0
	for i, n := range p.Services {
		p.Limits.add(n.Limits)
		if n.Project == "" {
			continue
		}
		if ref, ok := in.Refs[n.Name]; ok {
			n.Ref = ref
			used++
		}
		if !validRef(n.Ref) {
			return nil, errRef
		}
		if n.Ref != "artifact" {
			sha, e := s.resolve(ctx, n.Project, n.Ref)
			if e != nil {
				return nil, e
			}
			if sha != n.Commit {
				image, ok := m.Services[i].Artifacts[sha]
				if !ok {
					return nil, errArtifact
				}
				n.Image = image
				n.Commit = sha
			}
		}
		p.Services[i] = n
	}
	if len(in.Refs) != used {
		return nil, errInvalid
	}
	if e := capacity(c, list, p.Limits); e != nil {
		return nil, e
	}
	ops, e := s.provider(ctx, c.Target)
	if e != nil {
		return nil, e
	}
	if e := ops.check(ctx, p.Services); e != nil {
		return nil, e
	}
	binding := ops.binding()
	p.Digest = digest([]any{c.Team, c.Project, c.Budget, c.MaxInstances, m, binding, p, in.Hours, repository})
	now := s.now()
	p.Expires = now.Add(time.Duration(in.Hours) * time.Hour)
	if e := s.access(ctx, c, t, "create"); e != nil {
		return nil, e
	}
	if !create {
		return p, nil
	}
	if in.Digest != p.Digest {
		return nil, deliverydb.ErrConflict
	}
	release, err := maintenance.Enter(ctx, s.db, "sandbox_provision")
	if err != nil {
		return nil, errUnavailable
	}
	v := state{Repository: repository, Instance: Instance{PR: in.PR, ID: uuid.NewString(), Name: p.Environment, Provider: t.Provider, TemplateID: t.ID, Services: p.Services, Resources: []Resource{}, Status: "creating", Expires: p.Expires, Limits: p.Limits},
		Approval: t, Binding: binding, Request: in.Request, Digest: p.Digest, Started: now, Deadline: now.Add(jobLimit + time.Minute)}
	e = configstate.WithWriteTxContext(ctx, s.db, func(tx context.Context, _ configstate.DBTX) error {
		if err := s.access(tx, c, t, "create"); err != nil {
			return err
		}
		db := deliverydb.New(s.db)
		// Fence concurrent reservations across processes before counting active rows.
		lock := digest([]string{"sandbox-limit", c.Team, c.Project})
		record, err := db.Get(tx, c.Team, "sandbox-limit", c.Project, lock)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return errUnavailable
		}
		if _, err = db.Put(tx, c.Team, "sandbox-limit", c.Project, lock, record.Revision, struct{}{}); err != nil {
			return deliverydb.ErrConflict
		}
		current, err := s.states(tx, c)
		if err != nil {
			return err
		}
		for _, existing := range current {
			if existing.Request == in.Request {
				return deliverydb.ErrConflict
			}
		}
		if err = capacity(c, current, v.Limits); err != nil {
			return err
		}
		if e := s.approve(tx, c, v); e != nil {
			return e
		}
		return s.save(tx, c, &v)
	})
	if e != nil {
		release()
		return nil, e
	}
	go func() { defer release(); s.provision(context.WithoutCancel(ctx), c, v, ops) }()
	return v.Instance, nil
}
