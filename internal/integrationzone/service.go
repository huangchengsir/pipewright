package integrationzone

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/gitauth"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/tenancy"
	"github.com/huangchengsir/pipewright/internal/vault"
)

var ErrInvalid = errors.New("integration zone: invalid branch configuration")

type Input struct {
	Revision    int64    `json:"revision"`
	Enabled     bool     `json:"enabled"`
	Base        string   `json:"base"`
	Target      string   `json:"target"`
	Branches    []string `json:"branches"`
	AutoRebuild bool     `json:"autoRebuild"`
}

type Zone struct {
	Input
	BaseCommit      string            `json:"baseCommit,omitempty"`
	PublishedCommit string            `json:"publishedCommit,omitempty"`
	SourceCommits   map[string]string `json:"sourceCommits,omitempty"`
	Conflicts       []string          `json:"conflicts,omitempty"`
	Pending         bool              `json:"pending,omitempty"`
}

type zoneState struct {
	Zone
	Binding       string `json:"binding"`
	Candidate     string `json:"candidate,omitempty"`
	ReleaseCommit string `json:"releaseCommit,omitempty"`
}

type Service struct {
	db       *sql.DB
	projects project.Service
	vault    vault.Vault
	open     func(context.Context, string, transport.AuthMethod, []string) (*checkout, error)
}

func New(db *sql.DB, projects project.Service, credentials vault.Vault) *Service {
	return &Service{db: db, projects: projects, vault: credentials, open: fetch}
}

func validHash(value string) bool {
	if len(value) != 40 || value == plumbing.ZeroHash.String() || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validBranch(name string) bool {
	return len(name) > 0 && len(name) <= 160 && !strings.HasPrefix(name, "-") &&
		plumbing.NewBranchReferenceName(name).Validate() == nil
}

func validate(in Input, defaultBranch string) bool {
	if !in.Enabled {
		return !in.AutoRebuild
	}
	if !validBranch(in.Base) || !validBranch(in.Target) || in.Target == defaultBranch ||
		in.Base == in.Target || len(in.Branches) > 12 || in.AutoRebuild && in.Base != defaultBranch {
		return false
	}
	seen := map[string]bool{in.Base: true, in.Target: true}
	for _, branch := range in.Branches {
		if !validBranch(branch) || seen[branch] {
			return false
		}
		seen[branch] = true
	}
	return true
}

func readState(ctx context.Context, q configstate.DBTX, id string) (zoneState, error) {
	var raw string
	err := q.QueryRowContext(ctx, "SELECT zone_json FROM project_integration_zones WHERE project_id=?", id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return zoneState{}, nil
	}
	var state zoneState
	if err == nil {
		err = json.Unmarshal([]byte(raw), &state)
	}
	return state, err
}

func (s *Service) Get(ctx context.Context, id string) (Zone, error) {
	if err := tenancy.RequireInstanceAdministrator(ctx, s.db); err != nil {
		return Zone{}, err
	}
	p, err := s.projects.Get(ctx, id)
	if err != nil {
		return Zone{}, err
	}
	state, err := readState(ctx, configstate.Queryer(ctx, s.db), id)
	if err == nil && state.Revision == 0 {
		state.Base, state.Target, state.Branches = p.DefaultBranch, "test_common", []string{}
	}
	return state.Zone, err
}

func binding(p *project.Project) string {
	sum := sha256.Sum256([]byte(p.ID + "\x00" + p.DefaultBranch + "\x00" + p.RepoURL + "\x00" + p.CredentialID))
	return hex.EncodeToString(sum[:])
}

func approvalDigest(state zoneState) string {
	data, _ := json.Marshal([]string{state.Binding, state.Base, state.Target})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *Service) write(ctx context.Context, q configstate.DBTX, id string, state zoneState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, store.InsertSQL(store.DialectOf(s.db), "project_integration_zones",
		[]string{"project_id", "zone_json"}, []string{"?", "?"}, []string{"project_id"}, []string{"zone_json"}), id, string(raw))
	return err
}

func (s *Service) locked(ctx context.Context, id string, fn func(context.Context, configstate.DBTX, *project.Project, zoneState) error) error {
	return configstate.WithWriteTxContext(ctx, s.db, func(txctx context.Context, q configstate.DBTX) error {
		if err := configstate.CheckMaintenanceAdmission(txctx, q); err != nil {
			return err
		}
		if err := tenancy.LockAuthorization(txctx, s.db); err != nil {
			return err
		}
		if err := tenancy.RequireInstanceAdministrator(txctx, s.db); err != nil {
			return err
		}
		if err := configstate.LockEpochs(txctx, q, s.db, configstate.EpochSecrets); err != nil {
			return err
		}
		if _, err := configstate.LockProject(txctx, q, s.db, id); err != nil {
			return err
		}
		p, err := s.projects.Get(txctx, id)
		if err != nil {
			return err
		}
		state, err := readState(txctx, q, id)
		if err != nil {
			return err
		}
		return fn(txctx, q, p, state)
	})
}

func (s *Service) repo(ctx context.Context, p *project.Project, branches []string) (*checkout, error) {
	if err := tenancy.Check(ctx, s.db, "credential.use", "credential", p.CredentialID); err != nil {
		return nil, err
	}
	url, err := gitauth.ResolveRepoURL(p.RepoURL)
	if err != nil || gitauth.IsLocalGitAddress(p.RepoURL) {
		return nil, ErrRepository
	}
	secrets, release, err := vault.AcquireGitAuth(ctx, s.vault, p.CredentialID)
	if err != nil {
		return nil, ErrRepository
	}
	auth, err := gitauth.AuthMethod(p.RepoURL, secrets.Username, secrets.Token)
	if err != nil {
		release()
		return nil, ErrRepository
	}
	c, err := s.open(ctx, url, auth, branches)
	if err != nil {
		release()
		return nil, err
	}
	c.releaseAuth = release
	return c, nil
}

func (s *Service) Apply(ctx context.Context, id string, in Input) (Zone, error) {
	return s.apply(ctx, id, in, "", false)
}

func (s *Service) apply(ctx context.Context, id string, in Input, exactBase string, automatic bool) (Zone, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err := tenancy.RequireInstanceAdministrator(ctx, s.db); err != nil {
		return Zone{}, err
	}
	p, err := s.projects.Get(ctx, id)
	if err != nil {
		return Zone{}, err
	}
	state, err := readState(ctx, configstate.Queryer(ctx, s.db), id)
	if err != nil {
		return Zone{}, err
	}
	if in.Revision != state.Revision {
		return Zone{}, configstate.ErrConflict
	}
	if !validate(in, p.DefaultBranch) || automatic && !validHash(exactBase) {
		return Zone{}, ErrInvalid
	}
	if state.PublishedCommit != "" && in.Enabled && (in.Target != state.Target || state.Binding != binding(p)) ||
		state.Pending && (!in.Enabled || in.Target != state.Target || state.Binding != binding(p)) {
		return Zone{}, ErrRemoteMoved
	}
	var c *checkout
	next := state
	next.Input, next.Binding = in, binding(p)
	next.Revision++
	next.Candidate, next.Pending, next.Conflicts = "", false, nil
	if !in.Enabled {
		next.Base, next.Target = state.Base, state.Target
		next.Branches = state.Branches
		next.Binding = state.Binding
		if next.Base == "" {
			next.Base, next.Target = p.DefaultBranch, "test_common"
		}
	} else {
		names := append([]string{in.Base, in.Target}, in.Branches...)
		c, err = s.repo(ctx, p, names)
		if err != nil {
			return Zone{}, err
		}
		defer c.close()
		remoteHead := c.branch(in.Target)
		if state.Pending && remoteHead == state.Candidate {
			next.PublishedCommit = remoteHead
		}
		if state.Revision == 0 && remoteHead == c.branch(in.Base) {
			next.PublishedCommit = remoteHead
		}
		if remoteHead != next.PublishedCommit {
			return Zone{}, ErrRemoteMoved
		}
		next.BaseCommit = c.branch(in.Base)
		if next.BaseCommit == "" {
			return Zone{}, ErrRemoteMoved
		}
		if state.Base != in.Base {
			next.ReleaseCommit = ""
		}
		if exactBase != "" {
			// Use the deployed revision even if additional commits now exist on
			// the default branch. A delayed hook cannot rewind a newer release.
			if _, err := c.git(ctx, "merge-base", "--is-ancestor", exactBase, next.BaseCommit); err != nil {
				return Zone{}, ErrRemoteMoved
			}
			if next.ReleaseCommit != "" {
				if _, err := c.git(ctx, "merge-base", "--is-ancestor", next.ReleaseCommit, exactBase); err != nil {
					return Zone{}, ErrRemoteMoved
				}
			}
			next.BaseCommit, next.ReleaseCommit = exactBase, exactBase
		}
		sources := make([]string, 0, len(in.Branches))
		next.SourceCommits = make(map[string]string, len(in.Branches))
		for _, branch := range in.Branches {
			commit := c.branch(branch)
			if commit == "" {
				return Zone{}, ErrInvalid
			}
			sources = append(sources, commit)
			next.SourceCommits[branch] = commit
		}
		next.Candidate, next.Conflicts, err = c.candidate(ctx, next.BaseCommit, next.PublishedCommit, sources)
		if err != nil {
			return Zone{}, err
		}
		next.Pending = next.Candidate != "" && next.Candidate != next.PublishedCommit
	}
	err = s.locked(ctx, id, func(txctx context.Context, q configstate.DBTX, current *project.Project, saved zoneState) error {
		if saved.Revision != state.Revision || binding(current) != binding(p) {
			return configstate.ErrConflict
		}
		if err := s.write(txctx, q, id, next); err != nil || automatic {
			return err
		}
		if !next.AutoRebuild {
			return tenancy.RevokeAutomation(txctx, s.db, "integration", id)
		}
		return tenancy.ApproveAutomation(txctx, s.db, "integration", id, id, approvalDigest(next), []tenancy.AutomationPermission{
			{Action: "system.manage", ResourceID: "instance"},
			{Action: "project.read", ResourceID: id},
			{Action: "credential.use", ResourceID: current.CredentialID},
		})
	})
	if err != nil || !next.Pending {
		return next.Zone, err
	}
	// The candidate is durable before the first remote mutation. A lost response
	// is resolved on the next attempt against the actual remote head.
	err = s.locked(ctx, id, func(txctx context.Context, q configstate.DBTX, current *project.Project, saved zoneState) error {
		if saved.Revision != next.Revision || binding(current) != next.Binding {
			return configstate.ErrConflict
		}
		if err := tenancy.Check(txctx, s.db, "credential.use", "credential", current.CredentialID); err != nil {
			return err
		}
		pushCtx, end := context.WithTimeout(txctx, 8*time.Second)
		defer end()
		if err := c.publish(pushCtx, next.Target, next.PublishedCommit, next.Candidate); err != nil {
			return err
		}
		saved.PublishedCommit, saved.Candidate, saved.Pending = saved.Candidate, "", false
		if err := s.write(txctx, q, id, saved); err != nil {
			return err
		}
		next = saved
		return nil
	})
	return next.Zone, err
}

// AfterRelease only reacts to a completed deployment from the current default
// branch. The durable approval is evaluated again immediately before pushing.
func (s *Service) AfterRelease(ctx context.Context, id string) error {
	var projectID, branch, commit string
	err := s.db.QueryRowContext(ctx, `SELECT project_id,trigger_branch,resolved_commit_sha FROM pipeline_runs
		WHERE id=? AND status='success' AND resolved_commit_conflict=0
		AND (EXISTS (SELECT 1 FROM deploy_targets WHERE run_id=? AND status='success')
		  OR EXISTS (SELECT 1 FROM k8s_operations WHERE run_id=? AND business_state IN ('ready','unchanged') AND cleanup_state='verified'))`, id, id, id).
		Scan(&projectID, &branch, &commit)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	state, err := readState(ctx, s.db, projectID)
	if err != nil || !state.Enabled || !state.AutoRebuild || state.Base != branch || !validHash(commit) {
		return err
	}
	authorized, err := tenancy.AutomationContext(ctx, s.db, "integration", projectID, approvalDigest(state),
		func(ctx context.Context, q configstate.DBTX) (string, error) {
			live, err := readState(ctx, q, projectID)
			if err != nil || !live.Enabled || !live.AutoRebuild {
				return "", tenancy.ErrForbidden
			}
			return approvalDigest(live), nil
		})
	if err != nil {
		return err
	}
	_, err = s.apply(authorized, projectID, state.Input, commit, true)
	return err
}
