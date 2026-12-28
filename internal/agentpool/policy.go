// Package agentpool schedules isolated script jobs on explicitly enrolled
// workers. Existing local and SSH selections are never changed by enrollment.
package agentpool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/huangchengsir/pipewright/internal/agentwire"
	"github.com/huangchengsir/pipewright/internal/authz"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/deliverydb"
	"github.com/huangchengsir/pipewright/internal/runretry"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

const (
	policyArea = "agent_policy"
	nodeArea   = "agent_node"
	taskArea   = "agent_task"
	Ref        = "agentPolicy"
)

var (
	ErrDisabled    = errors.New("agent pool disabled or real DAG executor unavailable")
	ErrChanged     = errors.New("agent policy changed or unavailable; confirm the build location")
	ErrUnsupported = errors.New("agent runtime unsupported on selected platform")
	ErrInvalid     = errors.New("invalid agent request")
	nameRE         = regexp.MustCompile(`^[\pL\pN][\pL\pN_.-]{0,62}$`)
)

type Service struct {
	db                 *sql.DB
	records            *deliverydb.Store
	enabled            bool
	runtimeUnavailable atomic.Bool
	identityMu         sync.RWMutex
	mu                 sync.Mutex
	seen               map[string]time.Time
	active             map[string]*dispatch
	queue              []string
	now                func() time.Time
}

func New(db *sql.DB, enabled bool) *Service {
	return &Service{db: db, records: deliverydb.New(db), enabled: enabled, seen: map[string]time.Time{}, active: map[string]*dispatch{}, now: time.Now}
}

// SetRuntimeAvailable prevents selecting a pool on a controller with only
// the stub or legacy runner. Registration and administrative resets remain available.
func (s *Service) SetRuntimeAvailable(available bool) { s.runtimeUnavailable.Store(!available) }
func (s *Service) available() bool                    { return s.enabled && !s.runtimeUnavailable.Load() }

type Selection struct {
	Pool     string   `json:"pool"`
	Platform string   `json:"platform"`
	Labels   []string `json:"labels"`
}

func (p Selection) valid() bool {
	switch p.Platform {
	case "linux/amd64", "linux/arm64", "windows/amd64", "darwin/amd64", "darwin/arm64":
	default:
		return false
	}
	if !nameRE.MatchString(p.Pool) || len(p.Labels) > 16 {
		return false
	}
	for _, s := range p.Labels {
		if !nameRE.MatchString(s) {
			return false
		}
	}
	return true
}
func (p Selection) runnable() bool { return strings.HasPrefix(p.Platform, "linux/") }
func (p Selection) matches(n node) bool {
	if n.Pool != p.Pool || n.Platform != p.Platform {
		return false
	}
	for _, label := range p.Labels {
		if !slices.Contains(n.Labels, label) {
			return false
		}
	}
	return true
}

type Policy struct {
	Selection
	Revision int64  `json:"revision"`
	Team     string `json:"-"`
	Project  string `json:"-"`
}

func (p Policy) Version() string {
	if p.Pool == "" {
		return ""
	}
	return strconv.FormatInt(p.Revision, 10)
}
func policyID(project string) string { return agentwire.Digest([]byte("agent-policy/" + project)) }

// ReadPolicy looks up the project independently of the current tenant first.
// Ownership changes must never make an existing policy appear absent.
func ReadPolicy(ctx context.Context, db *sql.DB, project string) (Policy, error) {
	p, err := storedPolicy(ctx, db, project)
	if err != nil || p.Pool == "" {
		return p, err
	}
	owner, err := projectOwner(ctx, db, project)
	if err != nil || p.Team != owner {
		return Policy{}, ErrChanged
	}
	return p, nil
}

func storedPolicy(ctx context.Context, db *sql.DB, project string) (Policy, error) {
	p := Policy{Project: project}
	q := configstate.Queryer(ctx, db)
	var data string
	err := q.QueryRowContext(ctx, `SELECT team_id,revision,payload FROM delivery_records WHERE area=? AND project_id=? AND record_id=?`, policyArea, project, policyID(project)).Scan(&p.Team, &p.Revision, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return Policy{}, err
	}
	var value struct {
		Selection
		Cleared bool `json:"cleared"`
	}
	if json.Unmarshal([]byte(data), &value) != nil || p.Revision < 1 || value.Cleared != (value.Pool == "") || !value.Cleared && !value.valid() {
		return Policy{}, ErrChanged
	}
	if value.Cleared {
		return p, nil
	}
	p.Selection = value.Selection
	return p, nil
}

func projectOwner(ctx context.Context, db *sql.DB, project string) (string, error) {
	on, err := tenancy.Enabled(ctx, db)
	if err != nil {
		return "", err
	}
	owner := "__single__"
	if on {
		if err = configstate.Queryer(ctx, db).QueryRowContext(ctx, `SELECT tenant_id FROM access_ownership WHERE resource_kind='project' AND resource_id=?`, project).Scan(&owner); err != nil {
			return "", ErrChanged
		}
	}
	return owner, nil
}

func Freeze(ctx context.Context, db *sql.DB, project string, refs map[string]string) error {
	policy, err := ReadPolicy(ctx, db, project)
	if err != nil {
		return err
	}
	if policy.Pool != "" {
		refs[Ref] = policy.Version()
		refs["serverId"] = ""
	}
	return nil
}

func (s *Service) Resolve(ctx context.Context, project string) (Policy, error) {
	p, err := ReadPolicy(ctx, s.db, project)
	if err != nil {
		return Policy{}, err
	}
	if ex, ok := runretry.ExecutionFrom(ctx); ok && ex.Snapshot().RunnerRefs[Ref] != p.Version() {
		return Policy{}, ErrChanged
	}
	if p.Pool != "" {
		if !s.enabled {
			return Policy{}, ErrDisabled
		}
		if !p.runnable() {
			return Policy{}, ErrUnsupported
		}
		if err = tenancy.Check(ctx, s.db, "agent.use", "project", project); err != nil {
			return Policy{}, err
		}
	}
	return p, nil
}

// Guard runs before any worker implementation, including legacy and stub.
func (s *Service) Guard(real bool) func(context.Context, string) error {
	return func(ctx context.Context, project string) error {
		p, err := s.Resolve(ctx, project)
		if err != nil {
			if errors.Is(err, ErrDisabled) || errors.Is(err, ErrUnsupported) {
				return err
			}
			return ErrChanged
		}
		if p.Pool != "" && !real {
			return ErrDisabled
		}
		return nil
	}
}

type status struct {
	Policy
	Pools    []string `json:"pools"`
	Enabled  bool     `json:"enabled"`
	Orphaned bool     `json:"orphaned"`
	CanReset bool     `json:"canReset"`
}

// binding is the management view. Execution must always use ReadPolicy,
// which fails closed if the team owning a live selection has changed.
func (s *Service) binding(ctx context.Context, team, project string) (Policy, bool, error) {
	owner, err := projectOwner(ctx, s.db, project)
	if err != nil {
		return Policy{}, false, err
	}
	if owner != team {
		return Policy{}, false, tenancy.ErrForbidden
	}
	p, err := storedPolicy(ctx, s.db, project)
	if err != nil || p.Pool == "" {
		return p, false, err
	}
	if p.Team != owner {
		return p, true, nil
	}
	// A deleted server or one moved outside this team must never be restored.
	// Its absence does not invalidate the currently approved Agent itself.
	var missing int
	query := `SELECT COUNT(*) FROM project_runners r WHERE r.project_id=? AND r.runner_server_id<>'' AND NOT EXISTS (SELECT 1 FROM servers s WHERE s.id=r.runner_server_id`
	args := []any{project}
	if owner != "__single__" {
		query += ` AND EXISTS (SELECT 1 FROM access_ownership o WHERE o.resource_kind='server' AND o.resource_id=s.id AND o.tenant_id=?)`
		args = append(args, owner)
	}
	err = configstate.Queryer(ctx, s.db).QueryRowContext(ctx, query+")", args...).Scan(&missing)
	return p, missing != 0, err
}

// HideLegacyServer prevents the older runner settings endpoint leaking a
// previous owner's server ID through an orphaned Agent configuration.
func HideLegacyServer(ctx context.Context, db *sql.DB, project string) (bool, error) {
	team, err := projectOwner(ctx, db, project)
	if err != nil {
		return true, err
	}
	_, orphaned, err := (&Service{db: db}).binding(ctx, team, project)
	return orphaned, err
}

// A tombstone follows the project across ownership changes. Keep its
// revision monotonic so an old confirmation cannot revive an earlier plan.
func (s *Service) savePolicy(ctx context.Context, q configstate.DBTX, team string, p Policy, next any) error {
	if p.Team == "" || p.Team == team {
		_, err := s.records.Put(ctx, team, policyArea, p.Project, policyID(p.Project), p.Revision, next)
		return err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	result, err := q.ExecContext(ctx, `UPDATE delivery_records SET team_id=?,payload=?,revision=revision+1 WHERE record_id=? AND project_id=? AND area=? AND team_id=? AND revision=?`, team, string(raw), policyID(p.Project), p.Project, policyArea, p.Team, p.Revision)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return deliverydb.ErrConflict
	}
	return nil
}

func (s *Service) projectAction(ctx context.Context, team, project, action string, in input) (any, error) {
	if project == "" {
		return nil, ErrInvalid
	}
	if action != "status" {
		err := configstate.WithWriteTxContext(ctx, s.db, func(ctx context.Context, _ configstate.DBTX) error {
			if err := tenancy.LockAuthorization(ctx, s.db); err != nil {
				return err
			}
			for _, permission := range []string{"pipeline.edit", "agent.use"} {
				if err := tenancy.Check(ctx, s.db, permission, "project", project); err != nil {
					return err
				}
			}
			return configstate.MutateProject(ctx, s.db, project, func(ctx context.Context, q configstate.DBTX) error {
				p, orphaned, err := s.binding(ctx, team, project)
				if err != nil {
					return err
				}
				if p.Revision != in.Revision || orphaned != in.ResetOrphan {
					return deliverydb.ErrConflict
				}
				var next struct {
					Selection
					Cleared bool `json:"cleared"`
				}
				if orphaned {
					if action != "clear" {
						return ErrChanged
					}
					if err = tenancy.RequireInstanceAdministrator(ctx, s.db); err != nil {
						return err
					}
					// Explicit local reset only. Never select a former team's SSH
					// server or remove that server's own registration.
					if _, err = q.ExecContext(ctx, `DELETE FROM project_runners WHERE project_id=?`, project); err != nil {
						return err
					}
					next.Cleared = true
				} else if action == "clear" {
					if p.Pool == "" {
						return ErrInvalid
					}
					var server string
					err = q.QueryRowContext(ctx, `SELECT runner_server_id FROM project_runners WHERE project_id=?`, project).Scan(&server)
					if err != nil && !errors.Is(err, sql.ErrNoRows) {
						return err
					}
					if server != "" {
						if err = tenancy.CheckSameTeam(ctx, s.db, authz.ResourceRef{Kind: "server", ID: server}); err != nil {
							return err
						}
						if err = tenancy.Check(ctx, s.db, "server.use", "server", server); err != nil {
							return err
						}
						var found int
						if err = q.QueryRowContext(ctx, `SELECT 1 FROM servers WHERE id=?`, server).Scan(&found); err != nil {
							return ErrChanged
						}
					}
					next.Cleared = true
				} else {
					if !s.available() {
						return ErrDisabled
					}
					if !in.Selection.valid() {
						return ErrInvalid
					}
					if !in.runnable() {
						return ErrUnsupported
					}
					nodes, err := s.nodes(ctx, team)
					if err != nil {
						return err
					}
					if !slices.ContainsFunc(nodes, func(n node) bool { return n.State == "approved" && in.matches(n) }) {
						return ErrChanged
					}
					next.Selection = in.Selection
				}
				return s.savePolicy(ctx, q, team, p, next)
			})
		})
		if err != nil {
			return nil, err
		}
	}
	p, orphaned, err := s.binding(ctx, team, project)
	if err != nil {
		return nil, err
	}
	if orphaned {
		canReset := tenancy.RequireInstanceAdministrator(ctx, s.db) == nil && tenancy.Check(ctx, s.db, "pipeline.edit", "project", project) == nil && tenancy.Check(ctx, s.db, "agent.use", "project", project) == nil
		return status{Policy: Policy{Revision: p.Revision, Selection: Selection{Labels: []string{}}}, Pools: []string{}, Enabled: s.available(), Orphaned: true, CanReset: canReset}, nil
	}
	p.Team = team
	out := status{Policy: p, Enabled: s.available(), Pools: []string{}}
	if out.Labels == nil {
		out.Labels = []string{}
	}
	if tenancy.Check(ctx, s.db, "agent.use", "project", project) == nil {
		nodes, err := s.nodes(ctx, team)
		if err != nil {
			return nil, err
		}
		for _, n := range nodes {
			if (n.State == "approved" || n.State == "paused") && n.runnable() && !slices.Contains(out.Pools, n.Pool) {
				out.Pools = append(out.Pools, n.Pool)
			}
		}
		slices.Sort(out.Pools)
	}
	return out, nil
}
