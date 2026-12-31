package previewenv

import (
	"context"
	"database/sql"
	"errors"
	"github.com/huangchengsir/pipewright/internal/authz"
	"github.com/huangchengsir/pipewright/internal/configstate"
	log "github.com/huangchengsir/pipewright/internal/logging"
	"github.com/huangchengsir/pipewright/internal/tenancy"
	"strings"
	"time"
)

// validBaseDomain 抽象「校验根域 FQDN」的能力(由上层用 dnsprovider.ValidBaseDomain 注入,避免本包
// import dnsprovider 形成环;不注入则退回内置宽松校验)。
type validBaseDomainFunc func(s string) bool

// Allocator 抽象「在某根域下为预览分配子域名(建 A 记录 + DNS-01 反代路由)」的能力。
// 由上层用 dnsprovider.Service 适配注入(避免本包 import dnsprovider/proxy 形成环)。
type Allocator interface {
	// Allocate 为 providerID 下分配一个 fqdn → upstream 的 DNS-01 反代路由,返回新建路由 id。
	// hostIP 由上层据 server 解析得出(非用户自由文本)。失败返回错误(由调用方记日志,不阻断部署)。
	Allocate(ctx context.Context, in AllocateInput) (routeID string, err error)
}

// AllocateInput 是预览子域名分配入参(冻结契约;allocator 适配 dnsprovider 消费)。
type AllocateInput struct {
	ProviderID        string
	ServerID          string
	UpstreamContainer string
	UpstreamPort      int
	HostIP            string
	// Subdomain 是要分配的完整 FQDN(pr-<n>-<proj>.base);allocator 直接用它建路由(不再随机挑后缀)。
	Subdomain string
}

// RouteDeleter 抽象「删一条反代路由」的能力(回收预览环境时删路由)。由上层用 proxy.Service 适配注入。
type RouteDeleter interface {
	DeleteRoute(ctx context.Context, routeID string) error
}

// RecordDeleter 抽象「删某 DNS 提供商根域下一个 FQDN 的 A 记录」的能力(回收预览环境时清 DNS 解析)。
// 由上层用 dnsprovider.Service 适配注入;未绑则回收不清 DNS(优雅降级,仅删路由 + 标记)。
type RecordDeleter interface {
	DeleteRecord(ctx context.Context, providerID, fqdn string) error
}

// service 是 store(+ 可选 allocator / routeDeleter / recordDeleter / baseDomain 校验)支撑的 Service 实现。
type service struct {
	store         *Store
	allocator     Allocator
	routeDeleter  RouteDeleter
	recordDeleter RecordDeleter
	validBase     validBaseDomainFunc
}

// New 构造 Service。allocator/routeDeleter 可在装配后晚绑(SetAllocator/SetRouteDeleter),
// 以保持 New 签名稳定且避免 import 环;未绑时 provision/reclaim 优雅降级(no-op / 仅标记)。
func New(db *sql.DB) *service {
	return &service{store: NewStore(db), validBase: defaultValidBase}
}

// SetAllocator 注入预览子域名分配器(R4 E4.1:复用 R3 dnsprovider.AllocateSubdomain)。
func (s *service) SetAllocator(a Allocator) { s.allocator = a }

// SetRouteDeleter 注入反代路由删除器(回收预览环境时删路由)。
func (s *service) SetRouteDeleter(d RouteDeleter) { s.routeDeleter = d }

// SetRecordDeleter 注入 DNS 记录删除器(回收预览环境时清 A 记录;未绑则不清 DNS)。
func (s *service) SetRecordDeleter(d RecordDeleter) { s.recordDeleter = d }

// SetBaseDomainValidator 注入根域校验器(默认用内置宽松校验;上层可换成 dnsprovider.ValidBaseDomain)。
func (s *service) SetBaseDomainValidator(f validBaseDomainFunc) {
	if f != nil {
		s.validBase = f
	}
}

func (s *service) List(ctx context.Context, projectID string) ([]PreviewEnv, error) {
	return s.store.list(ctx, strings.TrimSpace(projectID))
}

func (s *service) Get(ctx context.Context, id string) (*PreviewEnv, error) {
	id = strings.TrimSpace(id)
	if err := tenancy.Check(ctx, s.store.db, "preview.read", "preview", id); err != nil {
		if errors.Is(err, tenancy.ErrForbidden) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.store.get(ctx, id)
}

func (s *service) GetConfig(ctx context.Context, projectID string) (*Config, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, ErrInvalidProject
	}
	if err := tenancy.Check(ctx, s.store.db, "pipeline.read", "project", projectID); err != nil {
		return nil, err
	}
	c, err := s.store.getConfig(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if c == nil {
		// 无配置 → 返回零值(未启用)。
		return &Config{ProjectID: projectID, Enabled: false}, nil
	}
	if on, e := tenancy.Enabled(ctx, s.store.db); e != nil {
		return nil, e
	} else if on && c.Enabled {
		c.AuthorizationState = "required"
		if tenancy.AutomationReady(ctx, s.store.db, "preview", projectID, previewDigest(c), s.currentDigest(projectID)) {
			c.AuthorizationState = "ready"
		}
	}
	return c, nil
}

func (s *service) SetConfig(ctx context.Context, in Config) (*Config, error) {
	in.ProjectID = strings.TrimSpace(in.ProjectID)
	in.DNSProviderID = strings.TrimSpace(in.DNSProviderID)
	in.BaseDomain = strings.ToLower(strings.TrimSpace(in.BaseDomain))
	if in.ProjectID == "" {
		return nil, ErrInvalidProject
	}
	// 开启时必须给齐 DNS 提供商 + 合法根域(否则 provision 无从分配)。
	if in.Enabled {
		if in.DNSProviderID == "" {
			return nil, ErrConfigMissingProvider
		}
		if !s.validBase(in.BaseDomain) {
			return nil, ErrConfigInvalidBaseDomain
		}
	}
	ctx = configstate.WithWriteAdmission(ctx, tenancy.LockAuthorization)
	if err := configstate.MutateProject(ctx, s.store.db, in.ProjectID, func(txctx context.Context, _ configstate.DBTX) error {
		if err := tenancy.LockAuthorization(txctx, s.store.db); err != nil {
			return err
		}
		if err := tenancy.Check(txctx, s.store.db, "pipeline.edit", "project", in.ProjectID); err != nil {
			return err
		}
		if in.Enabled {
			if err := tenancy.Check(txctx, s.store.db, "preview.provision", "project", in.ProjectID); err != nil {
				return err
			}
			if err := tenancy.CheckSameTeam(txctx, s.store.db, authz.ResourceRef{Kind: "dns_provider", ID: in.DNSProviderID}); err != nil {
				return err
			}
			if err := s.authorizeProvider(txctx, in.ProjectID, in.DNSProviderID); err != nil {
				return err
			}
		}
		if err := s.store.upsertConfig(txctx, in); err != nil {
			return err
		}
		return s.approveConfig(txctx, in)
	}); err != nil {
		return nil, err
	}
	return s.GetConfig(ctx, in.ProjectID)
}

// Reclaim 回收某项目某 PR 的预览环境:删反代路由(best-effort)+ 标记 reclaimed。
// 无 active 环境 → ErrNotFound(调用方据情况静默,如 sweep 跳过)。
func (s *service) Reclaim(ctx context.Context, projectID string, prNumber int) error {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return ErrInvalidProject
	}
	if prNumber < 1 {
		return ErrInvalidPR
	}
	env, err := s.store.getActiveByPR(ctx, projectID, prNumber)
	if err != nil {
		return err
	}
	if err := tenancy.Check(ctx, s.store.db, "preview.reclaim", "preview", env.ID); err != nil {
		return err
	}
	if on, e := tenancy.Enabled(ctx, s.store.db); e != nil {
		return e
	} else if on {
		return s.reclaimBound(ctx, env)
	}
	// 删反代路由(best-effort:删失败不阻断标记 reclaimed —— 库里标记后,下次部署会重建;
	// 残留路由由用户/总览可见并手动清,绝不因删路由失败把环境永久卡在 active)。
	if s.routeDeleter != nil && strings.TrimSpace(env.RouteID) != "" {
		if err := tenancy.RequireInstanceAdministrator(ctx, s.store.db); err != nil {
			return err
		}
		if err := tenancy.Check(ctx, s.store.db, "preview.reclaim", "preview", env.ID); err != nil {
			return err
		}
		if err := s.routeDeleter.DeleteRoute(ctx, env.RouteID); errors.Is(err, tenancy.ErrForbidden) {
			return err
		}
	}
	// 清 DNS A 记录(best-effort:provision 时建了 pr-<n>-<proj>.base 的 A 记录,回收须一并删除,
	// 否则解析记录悬挂累积。取项目预览配置里的 DNS 提供商 + 本环境子域名;任何失败仅记日志不阻断标记)。
	if s.recordDeleter != nil && strings.TrimSpace(env.Subdomain) != "" {
		if cfg, cerr := s.store.getConfig(ctx, projectID); cerr == nil && cfg != nil && strings.TrimSpace(cfg.DNSProviderID) != "" {
			if err := tenancy.RequireInstanceAdministrator(ctx, s.store.db); err != nil {
				return err
			}
			if err := tenancy.Check(ctx, s.store.db, "preview.reclaim", "preview", env.ID); err != nil {
				return err
			}
			if derr := s.recordDeleter.DeleteRecord(ctx, cfg.DNSProviderID, env.Subdomain); derr != nil {
				if errors.Is(derr, tenancy.ErrForbidden) {
					return derr
				}
				log.Printf("[previewenv] Reclaiming PR #%d: failed to delete DNS record %s (non-blocking; remove manually): %v", prNumber, env.Subdomain, derr)
			}
		}
	}
	return configstate.WithWriteTxContext(ctx, s.store.db, func(txctx context.Context, _ configstate.DBTX) error {
		if err := tenancy.LockAuthorization(txctx, s.store.db); err != nil {
			return err
		}
		if err := tenancy.RequireInstanceAdministrator(txctx, s.store.db); err != nil {
			return err
		}
		if err := tenancy.Check(txctx, s.store.db, "preview.reclaim", "preview", env.ID); err != nil {
			return err
		}
		return s.store.markReclaimed(txctx, env.ID, time.Now().UTC())
	})
}

// SweepReclaim 执行一轮自动回收:遍历全部 active 预览环境,对每个用 checker 查其 PR 状态;
// **仅当确证 closed / merged** 时回收(删路由 + 标记 reclaimed);open / unknown / 查询出错 一律跳过。
// 返回本轮回收条数。安全铁律:绝不回收未能确证已关闭/合并的环境(checker 自身对一切不确定回 unknown)。
//
// 配置门控:仅回收**所属项目仍开启预览**的环境;项目未开启预览(配置缺失 / Enabled=false)→ 跳过
// (该环境的路由实际已不再由预览逻辑续建,留给手动回收 / 重新开启后处理,绝不在此误删)。
// 幂等:已是 reclaimed 的环境不在 active 列表内,天然不重复回收;回收过程中环境消失(并发)→ 静默跳过。
func (s *service) SweepReclaim(ctx context.Context, checker PRStateChecker) (int, error) {
	if checker == nil {
		return 0, nil
	}
	on, err := tenancy.Enabled(ctx, s.store.db)
	if err != nil {
		return 0, err
	}
	if on && !tenancy.HasAuthorizationContext(ctx) {
		projects, e := s.automaticProjects(ctx)
		if e != nil {
			return 0, e
		}
		total := 0
		for _, id := range projects {
			principal, e := s.automaticProjectContext(ctx, id)
			if e != nil {
				continue
			}
			n, e := s.SweepReclaim(principal, checker)
			if e == nil {
				total += n
			}
		}
		return total, nil
	}
	envs, err := s.store.listActive(ctx)
	if err != nil {
		return 0, err
	}
	reclaimed := 0
	for i := range envs {
		env := envs[i]
		if err := tenancy.Check(ctx, s.store.db, "preview.reclaim", "preview", env.ID); err != nil {
			continue
		}
		// 配置门控:项目未开启预览 → 跳过(不在此误删历史环境)。
		cfg, cerr := s.store.getConfig(ctx, env.ProjectID)
		if cerr != nil || cfg == nil || !cfg.Enabled {
			continue
		}
		if e := tenancy.VerifyExecution(ctx); e != nil {
			continue
		}
		state, serr := checker.State(ctx, env.ProjectID, env.PRNumber)
		if e := tenancy.VerifyExecution(ctx); e != nil {
			continue
		}
		if serr != nil || !state.IsClosedOrMerged() {
			// 查询出错 / open / unknown:绝不回收。
			continue
		}
		if rerr := s.Reclaim(ctx, env.ProjectID, env.PRNumber); rerr != nil {
			// 回收失败(含并发已被回收 → ErrNotFound):跳过本条,不计数。
			continue
		}
		reclaimed++
		log.Printf("[previewenv] Automatically reclaimed preview environment: project=%s pr=%d subdomain=%s state=%s",
			env.ProjectID, env.PRNumber, env.Subdomain, state)
	}
	return reclaimed, nil
}

// defaultValidBase 是内置宽松根域校验(无 dnsprovider 依赖时兜底):至少一个点 + 非空。
func defaultValidBase(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	return s != "" && len(s) <= 253 && strings.Contains(s, ".") &&
		!strings.HasPrefix(s, ".") && !strings.HasSuffix(s, ".") && !strings.Contains(s, " ")
}

// ProjectChoice includes visible PR previews and projects where both project
// and sandbox read are granted, even before the first PR is opened.
type ProjectChoice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (s *service) Projects(ctx context.Context) ([]ProjectChoice, error) {
	predicate, err := tenancy.QueryPredicate(ctx, s.store.db, "preview.read", "pe.id")
	if err != nil {
		return nil, err
	}
	query := `SELECT p.id,p.name FROM projects p WHERE EXISTS (SELECT 1 FROM preview_envs pe WHERE pe.project_id=p.id AND (` + predicate.SQL + `))`
	args := append([]any{}, predicate.Args...)
	on, err := tenancy.Enabled(ctx, s.store.db)
	if err != nil {
		return nil, err
	}
	if on {
		projects, e := tenancy.QueryPredicate(ctx, s.store.db, "project.read", "p.id")
		if e != nil {
			return nil, e
		}
		environments, e := tenancy.QueryPredicate(ctx, s.store.db, "sandbox.read", "p.id")
		if e != nil {
			return nil, e
		}
		query += " OR ((" + projects.SQL + ") AND (" + environments.SQL + "))"
		args = append(args, projects.Args...)
		args = append(args, environments.Args...)
	}
	rows, err := configstate.Queryer(ctx, s.store.db).QueryContext(ctx, query+" ORDER BY p.name,p.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProjectChoice{}
	for rows.Next() {
		var v ProjectChoice
		if err = rows.Scan(&v.ID, &v.Name); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
