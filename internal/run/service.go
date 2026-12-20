package run

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

// defaultPageSize 是列表默认页大小;maxPageSize 防滥用。
const (
	defaultPageSize = 20
	maxPageSize     = 100
	// maxListPage 钳制 page 上界,防 (page-1)*size OFFSET 整数溢出。
	maxListPage = 100000
)

// Service 定义运行领域对外接口。
type Service interface {
	// Create 创建一次流水线运行(状态 queued)并入库,随后入队由 worker pool 调度。
	// 供 Story 3-2(触发)调用;本期亦内部 + 测试用。项目不存在 → ErrProjectNotFound。
	Create(ctx context.Context, projectID string, trigger Trigger) (*Run, error)
	// Get 返回单次运行(含步骤,按 ordinal 升序;join 项目名)。不存在 → ErrNotFound。
	Get(ctx context.Context, id string) (*Run, error)
	// List 按筛选/分页返回运行(列表行精简,不含步骤)。
	List(ctx context.Context, f ListFilter) (*ListResult, error)
	// Cancel 取消进行中(queued/running)运行:经 context 传播到 Runner;终态 → ErrNotCancelable。
	Cancel(ctx context.Context, id string) (*Run, error)

	// MarkWaitingApproval 把运行从 running 置为 waiting_approval(Story 8-4 审批门阻塞)。
	// 非 running → ErrInvalidTransition。
	MarkWaitingApproval(ctx context.Context, id string) error
	// ResumeFromApproval 把运行从 waiting_approval 置回 running(批准/拒绝后让 worker 收尾)。
	// 非 waiting_approval → ErrInvalidTransition。
	ResumeFromApproval(ctx context.Context, id string) error

	// FailOrphanedRuns 把启动时残留的非终态运行(queued/running/waiting_approval)清为 failed。
	// 进程重启会丢失内存队列与审批等待者,这些运行无法恢复,应一次性清理(返回清理条数)。
	FailOrphanedRuns(ctx context.Context) (int, error)

	// LastSuccessfulRun 查 baseline:同 project + 同 trigger.Branch、created_at 早于 before、
	// 最近一条 status=success 的运行(Story 7.3 / FR-25 成功/失败差异对比)。
	// 用于「本次失败运行 → 上一次成功运行」对比的基线选取。无匹配 → ErrNotFound。
	LastSuccessfulRun(ctx context.Context, projectID, branch string, before time.Time) (*Run, error)

	// SetFailureLog 持久化某次运行的失败日志原文(脱敏前)。供 runner 失败路径 / 重试用。
	// 不存在 → ErrNotFound。
	SetFailureLog(ctx context.Context, id, log string) error
	// GetFailureLog 取某次运行的失败日志原文(脱敏前;空串 = 无)。不存在 → ErrNotFound。
	GetFailureLog(ctx context.Context, id string) (string, error)
	// SaveDiagnosis 持久化某次运行的 AI 诊断(覆盖既有;d 为 nil 视为清空诊断)。
	// 诊断须由调用方在出网前脱敏(evidence 取自脱敏后日志);本层只搬运形状,绝无明文 secret 责任下放。
	// 不存在 → ErrNotFound。
	SaveDiagnosis(ctx context.Context, id string, d *Diagnosis) error
	// GetDiagnosis 取某次运行已持久化的诊断(未诊断 → nil, nil)。不存在 → ErrNotFound。
	GetDiagnosis(ctx context.Context, id string) (*Diagnosis, error)

	// AppendLog 追加一行运行日志(Story 3.6):分配该 run 内单调 seq → 落 run_logs → 返回 seq。
	// **text 须由调用方在落库前脱敏**(本层只搬运形状落库;dbStepSink.Log 负责脱敏)。
	// seq 分配并发安全(service 内对 run_logs 的 MAX(seq) 读 + 插入以 logMu 串行化)。
	AppendLog(ctx context.Context, runID, stream string, stepOrdinal int, text string) (seq int, err error)
	// GetLogs 取某次运行 sinceSeq 之后的日志行(升序;sinceSeq<=0 取全部)。
	// 不全量驻留:调用方按需分页(NFR-4)。run 不存在不报错(返回空切片);由 HTTP 层据 run 存在性决定 404。
	GetLogs(ctx context.Context, runID string, sinceSeq int) ([]LogLine, error)

	// AddArtifact 持久化一条运行产物到 run_artifacts(Story 3.4 / FR-6)。
	// type 须为冻结枚举(image|jar|dist|archive),否则 ErrInvalidArtifactType;
	// run 不存在 → ErrNotFound。runner 报告产物(经 StepSink.EmitArtifact)/ 真实构建(3-3)同此接口接入。
	AddArtifact(ctx context.Context, a Artifact) (*Artifact, error)
	// ListArtifacts 取某次运行的全部产物(按 created_at 升序;无产物 → 空切片)。
	// run 不存在不报错(返回空切片);由 HTTP 层据 run 存在性决定 404(仿 GetLogs 语义)。
	ListArtifacts(ctx context.Context, runID string) ([]Artifact, error)

	// SetCommit records a full checked-out SHA, retaining short trigger display.
	// The first SHA is retained; a different later checkout marks a lasting conflict.
	// Empty is a no-op; malformed/short values return ErrInvalidCommit.
	SetCommit(ctx context.Context, id, commit string) error

	// SaveTestReport 持久化一条测试报告汇总(Story 8-6 / FR-8-6)。
	// 计数 + 可选覆盖率 + 门禁裁决;同 run 多阶段产报告时各存一条(按 stage 区分)。
	// run 不存在 → ErrNotFound(外键失败)。
	SaveTestReport(ctx context.Context, tr TestReport) (*TestReport, error)
	// ListTestReports 取某次运行的全部测试报告汇总(按 created_at 升序;无 → 空切片)。
	// run 不存在不报错(返回空切片);由 HTTP 层据 run 存在性决定 404(仿 ListArtifacts 语义)。
	ListTestReports(ctx context.Context, runID string) ([]TestReport, error)

	// SaveDeployTargets 持久化一次部署的多机结果(Story 4.2 / FR-10;参数化 SQL,单事务)。
	// status 须为冻结枚举(pending|deploying|success|failed|rolled_back),否则 ErrInvalidTargetStatus;
	// run 不存在 → ErrNotFound。供 internal/deploy 写;httpapi run-detail 读填 targets slot。
	SaveDeployTargets(ctx context.Context, runID string, targets []DeployTarget) error
	// UpsertDeployTargets 逐目标 upsert 一次重试的部分机结果(Story 4.5「仅重试失败目标」)。
	// 与 SaveDeployTargets(整批删旧重写)不同:按 (run_id, server_id) 只更新/插入给定目标行,
	// **绝不删整批**,保留本次未重试的成功目标。非法 status → ErrInvalidTargetStatus;run 不存在 → ErrNotFound。
	UpsertDeployTargets(ctx context.Context, runID string, targets []DeployTarget) error
	// ListDeployTargets 取某次运行的全部部署目标结果(按 started_at 升序;无部署 → 空切片)。
	// run 不存在不报错(返回空切片);由 HTTP 层据 run 存在性决定 404。
	ListDeployTargets(ctx context.Context, runID string) ([]DeployTarget, error)
	// SetDeployTerminal 在部署后据每机结果置 run 终态:全成功 → success(保持);有失败 → partial_failed;
	// 全失败 → failed。部署在 run 已是成功终态后发生,故此处直接覆盖终态(不走常规转移图)。
	// 仅接受这三个终态;run 不存在 → ErrNotFound。
	SetDeployTerminal(ctx context.Context, runID, status string) error
}

// service 是 store 支撑的 Service 实现,并持有内存事件总线与正在执行运行的取消句柄。
type service struct {
	db  *sql.DB
	bus *bus

	mu      sync.Mutex
	cancels map[string]context.CancelFunc // runID → 取消执行(仅运行中存在)

	// logMu 串行化 run_logs 的 seq 分配(SELECT MAX(seq)+1 → INSERT 原子化),
	// 使同一/不同 run 的并发 AppendLog 不致 seq 撞号(SetMaxOpenConns(1) 下亦正确)。
	logMu sync.Mutex

	// enqueue 由 worker pool 在构造时注入:Create 入库后据此把 run 推入调度队列。
	// 为 nil(无 pool;如纯单测 Service)时,Create 仅入库不调度。
	// 返回非 nil 错误(队列满/已停机)时 Create 据此回滚并失败返回(不留挂死)。
	enqueueMu sync.RWMutex
	enqueue   func(runID string) error

	// envResolver 可选:手动/定时/串联触发未显式带环境时,据项目分支映射补解析环境
	// (与 webhook 路径对齐)。nil(纯单测 Service / 未注入)时 Create 不补解析,行为不变。
	envResolver         EnvResolver
	configInitializer   func(context.Context, string) error
	activityOwner       string
	retryRuntime        RetryRuntime
	releaseCancellation func(context.Context, string) (bool, error)
	executionAuthorizer ExecutionAuthorizer
}

// setEnqueue 由 WorkerPool 注入调度回调(Create 入库后调用)。
func (s *service) setEnqueue(fn func(runID string) error) {
	s.enqueueMu.Lock()
	s.enqueue = fn
	s.enqueueMu.Unlock()
}

// ExecutionAuthorizer resolves controller-owned plans. It must not trust HTTP
// action lists, target overrides, or role claims. Both methods are required in
// multi-tenant mode; an absent implementation prevents execution.
// PreparedExecution is opaque controller-owned preparation. It is never bound
// from HTTP/MCP JSON. Per-request values prevent parallel admissions exchanging
// snapshots through mutable fields on a shared authorizer.
type PreparedExecution struct{ Value any }
type ExecutionAuthorizer interface {
	Prepare(context.Context, string, Trigger) (*PreparedExecution, error)
	Approve(context.Context, string, string, Trigger, *PreparedExecution) (string, []tenancy.ExecutionPermission, error)
	Digest(context.Context, string) (string, error)
	Verify(context.Context, string) error
}

func WithExecutionAuthorizer(authorizer ExecutionAuthorizer) Option {
	return func(s *service) { s.executionAuthorizer = authorizer }
}

// EnvResolver 把(项目, 分支)解析为映射的环境名 + 目标服务器引用 id 列表。
// 手动 / 定时 / 串联触发未显式带环境时,Create 经此按项目分支映射补解析,与 webhook 接收
// 路径保持一致(否则 build_image 不知推哪个 registry、环境变量 / 目标机全落空)。
// 无映射命中 → ("", nil),行为不变。trigger 包提供实现(同一套 matchBranch glob)。
type EnvResolver interface {
	ResolveEnv(ctx context.Context, projectID, branch string) (environment string, targetServerIDs []string)
}

// Option 配置运行 Service 的可选依赖。
type Option func(*service)

// WithEnvResolver 注入分支→环境解析器(供手动/定时/串联触发补解析环境;见 EnvResolver)。
func WithEnvResolver(r EnvResolver) Option {
	return func(s *service) { s.envResolver = r }
}

// WithConfigInitializer stores missing pipeline defaults before the queued run
// and its activity hold become visible. It must use the transaction in ctx and
// must not perform network calls or reveal credentials.
func WithConfigInitializer(fn func(context.Context, string) error) Option {
	return func(s *service) { s.configInitializer = fn }
}

// WithReleaseCancellation atomically fences suspended release work in the caller's
// transaction. It performs no remote actions; false retains activity holds.
func WithReleaseCancellation(fn func(context.Context, string) (bool, error)) Option {
	return func(s *service) { s.releaseCancellation = fn }
}

// New 构造运行 Service。db 经参数化 SQL 触库;事件总线用于 SSE 推送(不轮询 DB)。
// 不做任何重活(无 init() 副作用,避免抬高空载内存)。
func New(db *sql.DB, opts ...Option) Service {
	return newService(db, opts...)
}

func newService(db *sql.DB, opts ...Option) *service {
	s := &service{
		db:            db,
		bus:           newBus(),
		cancels:       make(map[string]context.CancelFunc),
		activityOwner: uuid.NewString(),
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// AuthorizeManualStart checks the caller before looking up project parameters.
// Create still admits the exact generated run and rechecks in its transaction.
func AuthorizeManualStart(ctx context.Context, svc Service, projectID string) error {
	if s, ok := svc.(*service); ok {
		return tenancy.CheckRunAdmission(ctx, s.db, strings.TrimSpace(projectID), "new-resource")
	}
	if tenancy.HasAuthorizationContext(ctx) {
		return tenancy.ErrForbidden
	}
	return nil
}

// CreatePrepared is the controller-only admission for a previously sealed
// product plan. Guard executes under normal project and authorization locks.
// No HTTP request or workflow configuration can supply the prepared object.
func CreatePrepared(ctx context.Context, svc Service, projectID string, trigger Trigger, prepared *PreparedExecution, guard func(context.Context) error) (*Run, error) {
	s, ok := svc.(*service)
	frozenScope := strings.HasPrefix(trigger.IdempotencyScope, "product-release:") || strings.HasPrefix(trigger.IdempotencyScope, "custom-node-trial:")
	if !ok || prepared == nil || guard == nil || s.executionAuthorizer == nil || !frozenScope || !validIdempotency(trigger) || configstate.Queryer(ctx, s.db) != s.db {
		return nil, ErrIdempotencyUnavailable
	}
	return s.create(ctx, projectID, trigger, prepared, guard)
}
func (s *service) Create(ctx context.Context, projectID string, trigger Trigger) (*Run, error) {
	return s.create(ctx, projectID, trigger, nil, nil)
}
func (s *service) create(ctx context.Context, projectID string, trigger Trigger, prepared *PreparedExecution, guard func(context.Context) error) (*Run, error) {
	idempotent := trigger.IdempotencyScope != "" || trigger.IdempotencyKey != "" || trigger.IdempotencyFingerprint != ""
	if idempotent {
		if !validIdempotency(trigger) {
			return nil, ErrIdempotencyConflict
		}
		if original, found, err := s.idempotentRun(ctx, trigger); found || err != nil {
			return original, err
		}
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, ErrProjectNotFound
	}
	if err := s.ensureProjectExists(ctx, projectID); err != nil {
		return nil, err
	}

	tt := trigger.Type
	if tt != TriggerWebhook && tt != TriggerManual && tt != TriggerSchedule && tt != TriggerChain {
		tt = TriggerManual
	}

	// 串联溯源(FR-8-11):chain_source_run_id 记录触发本次运行的上游运行;chain_depth 为串联深度
	// (根=0,每向下游一层 +1)。非串联触发为空串 / 0。深度负值钳为 0(防御非法入参)。
	chainDepth := trigger.ChainDepth
	if chainDepth < 0 {
		chainDepth = 0
	}

	// 参数化运行参数(Story 8-11):空 → {}。
	params := trigger.Params
	if params == nil {
		params = map[string]string{}
	}
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("run: marshal params: %w", err)
	}

	var created *Run
	now := time.Now().UTC()
	id := uuid.NewString()
	enabled, err := tenancy.Enabled(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if enabled && prepared == nil {
		if err = tenancy.CheckRunAdmission(ctx, s.db, projectID, id); err != nil {
			return nil, err
		}
		if s.executionAuthorizer == nil {
			return nil, tenancy.ErrForbidden
		}
		trigger.Type = tt
		if strings.TrimSpace(trigger.Branch) == "" {
			if err = configstate.Queryer(ctx, s.db).QueryRowContext(ctx, `SELECT default_branch FROM projects WHERE id=?`, projectID).Scan(&trigger.Branch); err != nil {
				return nil, err
			}
		}
		if strings.TrimSpace(trigger.ResolvedEnvironment) == "" && s.envResolver != nil {
			if env, servers := s.envResolver.ResolveEnv(ctx, projectID, trigger.Branch); env != "" {
				trigger.ResolvedEnvironment = env
				if len(trigger.ResolvedTargetServerIDs) == 0 {
					trigger.ResolvedTargetServerIDs = servers
				}
			}
		}
		prepared, err = s.executionAuthorizer.Prepare(ctx, projectID, trigger)
		if err != nil {
			return nil, err
		}
		if prepared == nil {
			return nil, tenancy.ErrForbidden
		}
	}
	err = configstate.WithWriteTxContext(configstate.WithWriteAdmission(ctx, tenancy.LockAuthorization), s.db, func(txctx context.Context, q configstate.DBTX) error {
		if err := tenancy.CheckRunAdmission(txctx, s.db, projectID, id); err != nil {
			return err
		}
		enabled, err := tenancy.Enabled(txctx, s.db)
		if err != nil {
			return err
		}
		if enabled && (s.executionAuthorizer == nil || prepared == nil) {
			return tenancy.ErrForbidden
		}
		if err := configstate.LockEpochs(txctx, q, s.db, configstate.EpochPolicy, configstate.EpochSecrets, configstate.EpochExecutor); err != nil {
			return err
		}
		if _, err := configstate.LockProject(txctx, q, s.db, projectID); err != nil {
			return err
		}
		if s.configInitializer != nil {
			if err := s.configInitializer(txctx, projectID); err != nil {
				return err
			}
		}
		if strings.TrimSpace(trigger.Branch) == "" {
			if err := q.QueryRowContext(txctx, `SELECT default_branch FROM projects WHERE id = ?`, projectID).Scan(&trigger.Branch); err != nil {
				return err
			}
			trigger.Branch = strings.TrimSpace(trigger.Branch)
		}
		if strings.TrimSpace(trigger.ResolvedEnvironment) == "" && s.envResolver != nil {
			if env, servers := s.envResolver.ResolveEnv(txctx, projectID, trigger.Branch); env != "" {
				trigger.ResolvedEnvironment = env
				if len(trigger.ResolvedTargetServerIDs) == 0 {
					trigger.ResolvedTargetServerIDs = servers
				}
			}
		}
		if guard != nil {
			if err := guard(txctx); err != nil {
				return err
			}
		}
		targetIDs := trigger.ResolvedTargetServerIDs
		if targetIDs == nil {
			targetIDs = []string{}
		}
		targetIDsJSON, err := json.Marshal(targetIDs)
		if err != nil {
			return err
		}
		if idempotent {
			if _, err := q.ExecContext(txctx, `INSERT INTO mcp_run_requests (scope, request_id, fingerprint, run_id) VALUES (?, ?, ?, ?)`, trigger.IdempotencyScope, trigger.IdempotencyKey, trigger.IdempotencyFingerprint, id); err != nil {
				return err
			}
		}
		_, err = q.ExecContext(txctx,
			`INSERT INTO pipeline_runs
		   (id, project_id, status, trigger_type, trigger_branch, trigger_commit, trigger_actor,
		    resolved_environment, resolved_target_server_ids, params_json,
		    chain_source_run_id, chain_depth, created_at, started_at, finished_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL)`,
			id, projectID, StatusQueued, tt, trigger.Branch, trigger.Commit, trigger.Actor,
			trigger.ResolvedEnvironment, string(targetIDsJSON), string(paramsJSON),
			strings.TrimSpace(trigger.ChainSourceRunID), chainDepth,
			now.Format(time.RFC3339),
		)
		if err != nil {
			return err
		}
		if enabled {
			if err = tenancy.RecordOwnership(txctx, s.db, "run", id, projectID); err != nil {
				return err
			}
		}
		if prepared != nil {
			digest, permissions, planErr := s.executionAuthorizer.Approve(txctx, id, projectID, trigger, prepared)
			if planErr != nil {
				return planErr
			}
			if enabled {
				permissions = append(permissions, tenancy.ExecutionPermission{Action: "run.start", ResourceID: id})
				if err = tenancy.ApproveRun(txctx, s.db, id, projectID, digest, permissions); err != nil {
					return err
				}
			}
		}
		_, err = configstate.AcquireActivityTx(txctx, q, s.db, configstate.Activity{ID: id, ProjectID: projectID, RunID: id, OwnerEpoch: s.activityOwner, Kind: "run", Phase: "queued"})
		if err != nil {
			return err
		}
		// Materialize the response while the initiating principal is fenced. Once
		// committed, dispatch must finish independently of browser logout/revocation.
		created, err = s.Get(txctx, id)
		return err
	})
	if err != nil {
		if idempotent && store.IsUniqueErr(err) {
			original, found, loadErr := s.idempotentRun(ctx, trigger)
			if !found && loadErr == nil {
				loadErr = ErrIdempotencyUnavailable
			}
			return original, loadErr
		}
		if isForeignKeyErr(err) || errors.Is(err, configstate.ErrNotFound) {
			return nil, ErrProjectNotFound
		}
		return nil, fmt.Errorf("run: insert run: %w", err)
	}
	if err := configstate.StartActivityReaders(id, s.activityOwner); err != nil {
		return nil, err
	}
	// Finish the single dispatch attempt after commit, including caller disconnect.
	finishCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = finishCtx

	// 入队由 worker pool 调度(若已装配 pool)。无 pool 时仅入库(测试/无调度场景)。
	s.enqueueMu.RLock()
	fn := s.enqueue
	s.enqueueMu.RUnlock()
	if idempotent {
		created.DispatchState = "unknown"
		if fn == nil {
			if err := s.rejectDispatch(ctx, created); err != nil {
				return created, err
			}
			return created, ErrPoolStopped
		}
		if err := fn(id); err != nil {
			if errors.Is(err, ErrQueueFull) || errors.Is(err, ErrPoolStopped) {
				if persistErr := s.rejectDispatch(ctx, created); persistErr != nil {
					return created, persistErr
				}
			}
			return created, err
		}
		// Failure to record acknowledgement leaves a durable unknown, not a retry.
		if _, err := s.db.ExecContext(ctx, `UPDATE mcp_run_requests SET dispatch_state = 'accepted' WHERE run_id = ?`, id); err != nil {
			return created, err
		}
		created.DispatchState = "accepted"
		return created, nil
	}
	if fn != nil {
		if err := fn(id); err != nil {
			if errors.Is(err, ErrQueueFull) || errors.Is(err, ErrPoolStopped) {
				if rejectErr := s.discardRejectedRun(ctx, created); rejectErr != nil {
					return created, rejectErr
				}
			}
			return nil, err
		}
	}
	return created, nil
}

// Definitive rejection keeps the request tombstone, but cannot leave work queued forever.
func (s *service) rejectDispatch(ctx context.Context, created *Run) error {
	finished := time.Now().UTC()
	rejected := false
	err := configstate.WithWriteTxContext(ctx, s.db, func(txctx context.Context, q configstate.DBTX) error {
		if _, err := s.lockRunProject(txctx, q, created.ID); err != nil {
			return err
		}
		res, err := q.ExecContext(txctx, `UPDATE pipeline_runs SET status = ?, finished_at = ? WHERE id = ? AND status = ?`, StatusFailed, finished.Format(time.RFC3339), created.ID, StatusQueued)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		if _, err := q.ExecContext(txctx, `UPDATE mcp_run_requests SET dispatch_state = 'rejected' WHERE run_id = ?`, created.ID); err != nil {
			return err
		}
		if err := s.releaseQueuedActivityTx(txctx, q, created.ID); err != nil {
			return err
		}
		rejected = true
		return nil
	})
	if err != nil {
		return err
	}
	if !rejected {
		return nil
	}
	created.Status = StatusFailed
	created.FinishedAt = &finished
	created.DispatchState = "rejected"
	s.bus.publish(Event{Kind: EventStatus, RunID: created.ID, Status: StatusFailed})
	return nil
}

// LookupIdempotentRun checks durable identity without resolving mutable defaults or parameters.
func (s *service) LookupIdempotentRun(ctx context.Context, t Trigger) (*Run, bool, error) {
	if !validIdempotency(t) {
		return nil, false, ErrIdempotencyConflict
	}
	return s.idempotentRun(ctx, t)
}

func validIdempotency(t Trigger) bool {
	validKey := func(v string) bool {
		if len(v) < 1 || len(v) > 128 {
			return false
		}
		for _, c := range v {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == ':') {
				return false
			}
		}
		return true
	}
	if !validKey(t.IdempotencyScope) || !validKey(t.IdempotencyKey) || len(t.IdempotencyFingerprint) != 64 {
		return false
	}
	for _, c := range t.IdempotencyFingerprint {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (s *service) idempotentRun(ctx context.Context, t Trigger) (*Run, bool, error) {
	var fingerprint, id, state string
	err := s.db.QueryRowContext(ctx, `SELECT fingerprint, run_id, dispatch_state FROM mcp_run_requests WHERE scope = ? AND request_id = ?`, t.IdempotencyScope, t.IdempotencyKey).Scan(&fingerprint, &id, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if fingerprint != t.IdempotencyFingerprint {
		return nil, true, ErrIdempotencyConflict
	}
	r, err := s.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, true, ErrIdempotencyUnavailable
	}
	if r != nil {
		r.DispatchState = state
	}
	return r, true, err
}

func (s *service) Get(ctx context.Context, id string) (*Run, error) {
	return s.get(ctx, id, false)
}

func (s *service) get(ctx context.Context, id string, withTimings bool) (*Run, error) {
	var out *Run
	err := configstate.WithReadTxContext(ctx, s.db, func(txctx context.Context, _ configstate.DBTX) error {
		var err error
		out, err = s.getAuthorized(txctx, id, withTimings)
		return err
	})
	return out, err
}
func (s *service) getAuthorized(ctx context.Context, id string, withTimings bool) (*Run, error) {
	if predicate, active, err := tenancy.DeploymentMetadataPredicate(ctx, s.db, "pr.id"); active {
		if err != nil {
			return nil, err
		}
		r := &Run{}
		var created string
		err = configstate.Queryer(ctx, s.db).QueryRowContext(ctx, `SELECT pr.id,pr.project_id,pr.status,pr.trigger_type,pr.trigger_branch,pr.trigger_commit,pr.trigger_actor,pr.resolved_environment,pr.created_at FROM pipeline_runs pr WHERE pr.id=? AND `+predicate.SQL, append([]any{id}, predicate.Args...)...).Scan(&r.ID, &r.ProjectID, &r.Status, &r.Trigger.Type, &r.Trigger.Branch, &r.Trigger.Commit, &r.Trigger.Actor, &r.Trigger.ResolvedEnvironment, &created)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if r.CreatedAt, err = time.Parse(time.RFC3339, created); err != nil {
			return nil, err
		}
		return r, nil
	}

	predicate, err := tenancy.QueryPredicate(ctx, s.db, "run.read", "pr.id")
	if err != nil {
		return nil, err
	}

	var (
		r             Run
		createdStr    string
		startedStr    sql.NullString
		finishStr     sql.NullString
		failureLog    string
		diagnosisJSON string
		paramsJSON    string
		targetIDsJSON sql.NullString
	)
	r.ID = id
	err = configstate.Queryer(ctx, s.db).QueryRowContext(ctx,
		`SELECT pr.project_id, COALESCE(p.name, ''), pr.status,
		        pr.trigger_type, pr.trigger_branch, pr.trigger_commit, pr.trigger_actor,
		        pr.created_at, pr.started_at, pr.finished_at,
		        pr.failure_log, pr.diagnosis_json, pr.params_json,
		        pr.chain_source_run_id, pr.chain_depth,
		        pr.resolved_environment, pr.resolved_target_server_ids,
		        pr.spec_source, pr.spec_source_ref, pr.spec_source_file, pr.spec_source_fallback, COALESCE(pr.history_version_id, ''),
		        COALESCE(mr.dispatch_state, ''), pr.resolved_commit_sha, pr.resolved_commit_conflict, COALESCE(rr.execution_kind,'original'),COALESCE(rr.root_id,pr.id),COALESCE(rr.parent_id,''),COALESCE(rr.initiator,''),COALESCE(rr.revision,1)
		 FROM pipeline_runs pr
		 LEFT JOIN projects p ON p.id = pr.project_id
		 LEFT JOIN mcp_run_requests mr ON mr.run_id = pr.id
		 LEFT JOIN run_retry_attempts rr ON rr.run_id=pr.id
		 WHERE pr.id = ? AND `+predicate.SQL, append([]any{id}, predicate.Args...)...,
	).Scan(&r.ProjectID, &r.ProjectName, &r.Status,
		&r.Trigger.Type, &r.Trigger.Branch, &r.Trigger.Commit, &r.Trigger.Actor,
		&createdStr, &startedStr, &finishStr,
		&failureLog, &diagnosisJSON, &paramsJSON,
		&r.Trigger.ChainSourceRunID, &r.Trigger.ChainDepth,
		&r.Trigger.ResolvedEnvironment, &targetIDsJSON,
		&r.SpecSource.Source, &r.SpecSource.Ref, &r.SpecSource.File, &r.SpecSource.Fallback, &r.SpecSource.HistoryVersionID,
		&r.DispatchState, &r.ResolvedCommitSHA, &r.ResolvedCommitConflict, &r.ExecutionKind, &r.LogicalRunID, &r.SourceRunID, &r.RetryInitiator, &r.AttemptNumber)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("run: load run: %w", err)
	}

	if on, e := tenancy.Enabled(ctx, s.db); e != nil {
		return nil, e
	} else if on && r.Trigger.ResolvedEnvironment != "" {
		e = configstate.Queryer(ctx, s.db).QueryRowContext(ctx, `SELECT e.id FROM access_environments e JOIN access_ownership o ON o.tenant_id=e.tenant_id AND o.resource_kind='run' AND o.resource_id=? AND o.project_id=e.project_id WHERE e.project_id=? AND e.name=?`, r.ID, r.ProjectID, r.Trigger.ResolvedEnvironment).Scan(&r.AccessEnvironmentID)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return nil, e
		}
	}
	// 回填解析出的目标服务器引用(JSON 数组)。Get 此前漏读 resolved_environment /
	// resolved_target_server_ids → 构建执行器拿到的 run 恒无环境 → resolveRegistry 返回 nil →
	// 镜像永不推送、部署节点 pull 不到(image build→push→deploy 全链路在 Get 路径下形同虚设)。
	if s := strings.TrimSpace(targetIDsJSON.String); s != "" {
		var ids []string
		if json.Unmarshal([]byte(s), &ids) == nil {
			r.Trigger.ResolvedTargetServerIDs = ids
		}
	}

	r.FailureLog = failureLog
	if d, derr := decodeDiagnosis(diagnosisJSON); derr == nil {
		r.Diagnosis = d
	}
	if strings.TrimSpace(paramsJSON) != "" {
		var params map[string]string
		if json.Unmarshal([]byte(paramsJSON), &params) == nil {
			r.Trigger.Params = params
		}
	}

	if r.CreatedAt, err = time.Parse(time.RFC3339, createdStr); err != nil {
		return nil, fmt.Errorf("run: parse created_at: %w", err)
	}
	if r.StartedAt, err = parseNullTime(startedStr); err != nil {
		return nil, err
	}
	if r.FinishedAt, err = parseNullTime(finishStr); err != nil {
		return nil, err
	}

	steps, err := s.loadSteps(ctx, id)
	if err != nil {
		return nil, err
	}
	r.Steps = steps
	if withTimings {
		var timingJSON sql.NullString
		if err := configstate.Queryer(ctx, s.db).QueryRowContext(ctx,
			"SELECT timing_spans_json FROM pipeline_runs WHERE id = ?", id).Scan(&timingJSON); err != nil {
			return nil, fmt.Errorf("run: load timings: %w", err)
		}
		r.TimingSpans = decodeTimingSpans(timingJSON)
	}
	return &r, nil
}

func (s *service) loadSteps(ctx context.Context, runID string) ([]Step, error) {
	rows, err := configstate.Queryer(ctx, s.db).QueryContext(ctx,
		`SELECT id, name, COALESCE(stage, ''), status, ordinal, started_at, finished_at
		 FROM run_steps WHERE run_id = ? ORDER BY ordinal ASC`, runID)
	if err != nil {
		return nil, fmt.Errorf("run: load steps: %w", err)
	}
	defer func() { _ = rows.Close() }()

	steps := []Step{}
	for rows.Next() {
		var (
			st         Step
			startedStr sql.NullString
			finishStr  sql.NullString
		)
		if err := rows.Scan(&st.ID, &st.Name, &st.Stage, &st.Status, &st.Ordinal, &startedStr, &finishStr); err != nil {
			return nil, fmt.Errorf("run: scan step: %w", err)
		}
		if st.StartedAt, err = parseNullTime(startedStr); err != nil {
			return nil, err
		}
		if st.FinishedAt, err = parseNullTime(finishStr); err != nil {
			return nil, err
		}
		steps = append(steps, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("run: iterate steps: %w", err)
	}
	return steps, nil
}

func (s *service) List(ctx context.Context, f ListFilter) (*ListResult, error) {
	var out *ListResult
	err := configstate.WithReadTxContext(ctx, s.db, func(txctx context.Context, _ configstate.DBTX) error {
		var err error
		out, err = s.listAuthorized(txctx, f)
		return err
	})
	return out, err
}
func (s *service) listAuthorized(ctx context.Context, f ListFilter) (*ListResult, error) {
	predicate, authErr := tenancy.QueryPredicate(ctx, s.db, "run.read", "pr.id")
	if authErr != nil {
		return nil, authErr
	}

	if utf8.RuneCountInString(f.Query) > 200 || !utf8.ValidString(f.Query) {
		return nil, ErrInvalidFilter
	}
	if f.Status != "" && !isValidStatus(f.Status) {
		return nil, ErrInvalidStatus
	}
	page := f.Page
	if page < 1 {
		page = 1
	}
	if page > maxListPage {
		// 钳制上界:防 (page-1)*size 整数溢出为负 OFFSET(防御直接调用方;HTTP 层已先做 400)。
		page = maxListPage
	}
	size := f.PageSize
	if size < 1 {
		size = defaultPageSize
	}
	if size > maxPageSize {
		size = maxPageSize
	}

	where := []string{predicate.SQL}
	args := append([]any{}, predicate.Args...)
	if f.ProjectID != "" {
		where = append(where, "pr.project_id = ?")
		args = append(args, f.ProjectID)
	}
	if f.Status != "" {
		where = append(where, "pr.status = ?")
		args = append(args, f.Status)
	}
	if query := strings.TrimSpace(f.Query); query != "" {
		// Match ASCII case-insensitively and non-ASCII literally on both stores.
		// MySQL ID/commit columns are ASCII: convert operands before Unicode matching.
		if store.DialectOf(s.db) == store.MySQL {
			pattern := literalASCIIRegexp(query)
			predicates := make([]string, 0, 4)
			for _, column := range []string{"pr.id", "pr.trigger_branch", "pr.trigger_commit", "pr.resolved_commit_sha"} {
				predicates = append(predicates, "REGEXP_LIKE(CONVERT("+column+" USING utf8mb4) COLLATE utf8mb4_bin, CONVERT(? USING utf8mb4) COLLATE utf8mb4_bin, 'c')")
				args = append(args, pattern)
			}
			where = append(where, "("+strings.Join(predicates, " OR ")+")")
		} else if store.DialectOf(s.db) == store.PostgreSQL {
			pattern := literalASCIIRegexp(query)
			predicates := make([]string, 0, 4)
			for _, column := range []string{"pr.id", "pr.trigger_branch", "pr.trigger_commit", "pr.resolved_commit_sha"} {
				predicates = append(predicates, column+` COLLATE "C" ~ ?`)
				args = append(args, pattern)
			}
			where = append(where, "("+strings.Join(predicates, " OR ")+")")
		} else if store.DialectOf(s.db) == store.SQLServer {
			var folded strings.Builder
			for _, ch := range query {
				if ch >= 'A' && ch <= 'Z' {
					ch += 'a' - 'A'
				}
				folded.WriteRune(ch)
			}
			pattern := "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_", "[", "![").Replace(folded.String()) + "%"
			predicates := make([]string, 0, 4)
			for _, column := range []string{"pr.id", "pr.trigger_branch", "pr.trigger_commit", "pr.resolved_commit_sha"} {
				predicates = append(predicates, "TRANSLATE("+column+" COLLATE Latin1_General_100_BIN2, N'ABCDEFGHIJKLMNOPQRSTUVWXYZ', N'abcdefghijklmnopqrstuvwxyz') LIKE ? COLLATE Latin1_General_100_BIN2 ESCAPE '!' ")
				args = append(args, pattern)
			}
			where = append(where, "("+strings.Join(predicates, " OR ")+")")
		} else {
			pattern := "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(query) + "%"
			where = append(where, "(LOWER(pr.id) LIKE LOWER(?) ESCAPE '!' OR LOWER(pr.trigger_branch) LIKE LOWER(?) ESCAPE '!' OR LOWER(pr.trigger_commit) LIKE LOWER(?) ESCAPE '!' OR LOWER(pr.resolved_commit_sha) LIKE LOWER(?) ESCAPE '!')")
			args = append(args, pattern, pattern, pattern, pattern)
		}
	}
	if !f.After.IsZero() {
		where = append(where, "pr.created_at >= ?")
		boundary := f.After.UTC()
		if boundary.Nanosecond() != 0 {
			boundary = boundary.Truncate(time.Second).Add(time.Second)
		}
		args = append(args, boundary.Format(time.RFC3339))
	}
	clause := ""
	if len(where) > 0 {
		clause = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	if err := configstate.Queryer(ctx, s.db).QueryRowContext(ctx,
		"SELECT COUNT(1) FROM pipeline_runs pr"+clause, args...,
	).Scan(&total); err != nil {
		return nil, fmt.Errorf("run: count runs: %w", err)
	}

	offset := (page - 1) * size
	pageSQL, pageArgs := store.Page(store.DialectOf(s.db), size, offset)
	listArgs := append(append([]any{}, args...), pageArgs...)
	rows, err := configstate.Queryer(ctx, s.db).QueryContext(ctx,
		`SELECT pr.id, pr.project_id, COALESCE(p.name, ''), pr.status,
		        pr.trigger_type, pr.trigger_branch, pr.trigger_commit, pr.trigger_actor,
		        pr.created_at, pr.started_at, pr.finished_at,
		        pr.resolved_commit_sha, pr.resolved_commit_conflict, COALESCE(rr.execution_kind,'original'),COALESCE(rr.root_id,pr.id),COALESCE(rr.parent_id,''),COALESCE(rr.initiator,''),COALESCE(rr.revision,1)
		 FROM pipeline_runs pr
		 LEFT JOIN projects p ON p.id = pr.project_id
		 LEFT JOIN run_retry_attempts rr ON rr.run_id=pr.id`+clause+`
		 ORDER BY pr.created_at DESC, pr.id DESC
		 `+pageSQL, listArgs...)
	if err != nil {
		return nil, fmt.Errorf("run: list runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := []Run{}
	for rows.Next() {
		var (
			r          Run
			createdStr string
			startedStr sql.NullString
			finishStr  sql.NullString
		)
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.ProjectName, &r.Status,
			&r.Trigger.Type, &r.Trigger.Branch, &r.Trigger.Commit, &r.Trigger.Actor,
			&createdStr, &startedStr, &finishStr,
			&r.ResolvedCommitSHA, &r.ResolvedCommitConflict, &r.ExecutionKind, &r.LogicalRunID, &r.SourceRunID, &r.RetryInitiator, &r.AttemptNumber); err != nil {
			return nil, fmt.Errorf("run: scan run: %w", err)
		}
		if r.CreatedAt, err = time.Parse(time.RFC3339, createdStr); err != nil {
			return nil, fmt.Errorf("run: parse created_at: %w", err)
		}
		if r.StartedAt, err = parseNullTime(startedStr); err != nil {
			return nil, err
		}
		if r.FinishedAt, err = parseNullTime(finishStr); err != nil {
			return nil, err
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("run: iterate runs: %w", err)
	}
	return &ListResult{Items: items, Page: page, Total: total}, nil
}

func (s *service) Cancel(ctx context.Context, id string) (*Run, error) {
	ctx = configstate.WithWriteAdmission(ctx, tenancy.LockCompletionAuthorization)
	if err := tenancy.Check(ctx, s.db, "run.cancel", "run", id); err != nil {
		return nil, err
	}
	r, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if IsTerminal(r.Status) {
		return nil, ErrNotCancelable
	}

	// 若该 run 正在 worker 中执行:经 context 取消传播到 Runner,由 worker 落终态。
	s.mu.Lock()
	cancel, running := s.cancels[id]
	s.mu.Unlock()
	if running && r.Status != StatusWaitingAction {
		// Serialize the permission decision and cancellation request with revocation.
		if err := configstate.WithWriteTxContext(ctx, s.db, func(txctx context.Context, q configstate.DBTX) error {
			if err := tenancy.LockCompletionAuthorization(txctx, s.db); err != nil {
				return err
			}
			if err := tenancy.Check(txctx, s.db, "run.cancel", "run", id); err != nil {
				return err
			}
			configstate.AfterCommit(txctx, cancel)
			return nil
		}); err != nil {
			return nil, err
		}
		// worker 会异步落 failed;此处返回当前快照(可能仍 running),客户端经 SSE/轮询见终态。
		return s.Get(ctx, id)
	}

	// Waiting frontiers and queued continuations settle durably under the same
	// project lock used by worker claim. Cancel never restores cluster resources.
	if err := configstate.WithWriteTxContext(ctx, s.db, func(txctx context.Context, q configstate.DBTX) error {
		if err := tenancy.Check(txctx, s.db, "run.cancel", "run", id); err != nil {
			return err
		}

		if err := configstate.LockEpochs(txctx, q, s.db, configstate.EpochPolicy, configstate.EpochSecrets, configstate.EpochExecutor); err != nil {
			return err
		}
		if _, err := s.lockRunProject(txctx, q, id); err != nil {
			return err
		}
		var status string
		if err := q.QueryRowContext(txctx, "SELECT status FROM pipeline_runs WHERE id=?", id).Scan(&status); err != nil {
			return err
		}
		if status != StatusWaitingAction && status != StatusQueued {
			return ErrNotCancelable
		}
		if err := s.transition(txctx, id, status, StatusFailed, true); err != nil {
			return err
		}
		safe := true
		if s.releaseCancellation != nil {
			var err error
			safe, err = s.releaseCancellation(txctx, id)
			if err != nil {
				return err
			}
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		if _, err := q.ExecContext(txctx, "UPDATE run_steps SET status=CASE WHEN status='pending' THEN 'skipped' ELSE 'failed' END,finished_at=? WHERE run_id=? AND status NOT IN ('success','failed','skipped')", now, id); err != nil {
			return err
		}
		if !safe {
			return nil
		}
		var phase, owner string
		err := q.QueryRowContext(txctx, "SELECT phase,owner_epoch FROM project_activity WHERE activity_id=? AND released_at IS NULL", id).Scan(&phase, &owner)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if phase != "queued" {
			return nil
		}
		if err = configstate.ReleaseActivityTx(txctx, q, id, owner); err != nil {
			return err
		}
		configstate.AfterCommit(txctx, func() { configstate.ForgetActivityReaders(id, owner) })
		return nil
	}); err != nil {
		if errors.Is(err, ErrNotCancelable) || errors.Is(err, ErrInvalidTransition) {
			s.mu.Lock()
			cancel, active := s.cancels[id]
			s.mu.Unlock()
			if active {
				cancel()
				return s.Get(ctx, id)
			}
			return nil, ErrNotCancelable
		}
		return nil, err
	}

	if running {
		cancel()
	}

	s.completeRetryAttempt(id)
	s.settleRetryAttempt(id)
	return s.Get(ctx, id)
}

// LastSuccessfulRun 查 baseline:同 project + 同 trigger.Branch、created_at 严格早于 before、
// 最近一条 status=success 的运行。参数化 SQL;无匹配 → ErrNotFound。
//
// 选取语义(冻结):同项目 + 同分支 + 更早 + 最近成功。created_at 以 RFC3339 文本存储,
// 字典序与时间序一致(同一 UTC 格式),故可直接以文本比较取「早于 before」。
func (s *service) LastSuccessfulRun(ctx context.Context, projectID, branch string, before time.Time) (*Run, error) {
	predicate, authErr := tenancy.QueryPredicate(ctx, s.db, "run.read", "pr.id")
	if authErr != nil {
		return nil, authErr
	}

	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, ErrNotFound
	}
	beforeStr := before.UTC().Format(time.RFC3339)

	var id string
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM pipeline_runs pr
		 WHERE project_id = ? AND trigger_branch = ? AND status = ? AND created_at < ? AND `+predicate.SQL+`
		 ORDER BY created_at DESC, id DESC`+store.Limit(store.DialectOf(s.db), "1"),
		append([]any{projectID, branch, StatusSuccess, beforeStr}, predicate.Args...)...,
	).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("run: query last successful run: %w", err)
	}
	return s.Get(ctx, id)
}

// SetCommit atomically records checkout evidence. The assignment order also
// preserves the original SHA under MySQL's left-to-right UPDATE semantics.
func (s *service) SetCommit(ctx context.Context, id, commit string) error {
	commit = strings.ToLower(strings.TrimSpace(commit))
	if commit == "" {
		return nil // 无解析结果 → 不动(保持触发时的值/空)
	}
	if len(commit) != 40 {
		return ErrInvalidCommit
	}
	if _, err := hex.DecodeString(commit); err != nil {
		return ErrInvalidCommit
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE pipeline_runs SET
		 resolved_commit_conflict = CASE
		   WHEN resolved_commit_sha <> '' AND resolved_commit_sha <> ? THEN 1
		   ELSE resolved_commit_conflict END,
		 trigger_commit = CASE
		   WHEN resolved_commit_sha = '' OR resolved_commit_sha = ? THEN ?
		   ELSE trigger_commit END,
		 resolved_commit_sha = CASE
		   WHEN resolved_commit_sha = '' THEN ? ELSE resolved_commit_sha END
		 WHERE id = ?`, commit, commit, commit[:7], commit, id)
	if err != nil {
		return fmt.Errorf("run: set commit: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound // store enables MySQL ClientFoundRows for idempotent updates.
	}
	return nil
}

func (s *service) SetFailureLog(ctx context.Context, id, logText string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE pipeline_runs SET failure_log = ? WHERE id = ?`, logText, id)
	if err != nil {
		return fmt.Errorf("run: set failure log: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetFailureLog 取某次运行的失败日志原文(脱敏前;空串 = 无)。不存在 → ErrNotFound。
func (s *service) GetFailureLog(ctx context.Context, id string) (string, error) {
	predicate, authErr := tenancy.QueryPredicate(ctx, s.db, "run.read", "pr.id")
	if authErr != nil {
		return "", authErr
	}

	var logText string
	err := s.db.QueryRowContext(ctx,
		`SELECT failure_log FROM pipeline_runs pr WHERE id = ? AND `+predicate.SQL, append([]any{id}, predicate.Args...)...).Scan(&logText)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("run: get failure log: %w", err)
	}
	return logText, nil
}

// SaveDiagnosis 持久化某次运行的 AI 诊断(覆盖既有;d 为 nil 视为清空)。
// **诊断须由调用方在出网前脱敏**(evidence 取自脱敏后日志);本层只搬运形状落库。
// 参数化 SQL;不存在 → ErrNotFound。
func (s *service) SaveDiagnosis(ctx context.Context, id string, d *Diagnosis) error {
	encoded, err := encodeDiagnosis(d)
	if err != nil {
		return fmt.Errorf("run: encode diagnosis: %w", err)
	}
	ctx = configstate.WithWriteAdmission(ctx, tenancy.LockAuthorization)
	return configstate.WithWriteTxContext(ctx, s.db, func(txctx context.Context, q configstate.DBTX) error {
		if err := s.AuthorizeDiagnosis(txctx, id); err != nil {
			return err
		}
		result, err := q.ExecContext(txctx, `UPDATE pipeline_runs SET diagnosis_json=? WHERE id=?`, encoded, id)
		if err != nil {
			return fmt.Errorf("run: save diagnosis: %w", err)
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// GetDiagnosis 取某次运行已持久化的诊断(未诊断 → nil, nil)。不存在 → ErrNotFound。
func (s *service) GetDiagnosis(ctx context.Context, id string) (*Diagnosis, error) {
	predicate, authErr := tenancy.QueryPredicate(ctx, s.db, "run.read", "pr.id")
	if authErr != nil {
		return nil, authErr
	}

	var diagnosisJSON string
	err := s.db.QueryRowContext(ctx,
		`SELECT diagnosis_json FROM pipeline_runs pr WHERE id = ? AND `+predicate.SQL, append([]any{id}, predicate.Args...)...).Scan(&diagnosisJSON)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("run: get diagnosis: %w", err)
	}
	return decodeDiagnosis(diagnosisJSON)
}

// AppendLog 分配该 run 内单调 seq 并落 run_logs(text 须已脱敏)。参数化 SQL。
// seq = COALESCE(MAX(seq),0)+1,经 logMu 串行化以保证并发下 seq 单调不撞号。
func (s *service) AppendLog(ctx context.Context, runID, stream string, stepOrdinal int, text string) (int, error) {
	switch stream {
	case streamStdout, streamStderr:
	default:
		stream = streamStdout
	}
	now := time.Now().UTC().Format(time.RFC3339)

	s.logMu.Lock()
	defer s.logMu.Unlock()

	var maxSeq int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM run_logs WHERE run_id = ?`, runID).Scan(&maxSeq); err != nil {
		return 0, fmt.Errorf("run: max log seq: %w", err)
	}
	seq := maxSeq + 1

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO run_logs (id, run_id, seq, ts, stream, step_ordinal, text)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		uuid.NewString(), runID, seq, now, stream, stepOrdinal, text,
	); err != nil {
		return 0, fmt.Errorf("run: insert log: %w", err)
	}
	return seq, nil
}

// GetLogs 取 sinceSeq 之后的日志行(升序)。sinceSeq<=0 取全部。参数化 SQL;不全量驻留。
func (s *service) GetLogs(ctx context.Context, runID string, sinceSeq int) ([]LogLine, error) {
	predicate, authErr := tenancy.QueryPredicate(ctx, s.db, "run.read", "rl.run_id")
	if authErr != nil {
		return nil, authErr
	}

	if sinceSeq < 0 {
		sinceSeq = 0
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT seq, ts, stream, step_ordinal, text
		 FROM run_logs rl WHERE run_id = ? AND seq > ? AND `+predicate.SQL+` ORDER BY seq ASC`, append([]any{runID, sinceSeq}, predicate.Args...)...)
	if err != nil {
		return nil, fmt.Errorf("run: load logs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := []LogLine{}
	for rows.Next() {
		var (
			l     LogLine
			tsStr string
		)
		if err := rows.Scan(&l.Seq, &tsStr, &l.Stream, &l.StepOrdinal, &l.Text); err != nil {
			return nil, fmt.Errorf("run: scan log: %w", err)
		}
		if t, perr := time.Parse(time.RFC3339, tsStr); perr == nil {
			l.Ts = t.UTC()
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("run: iterate logs: %w", err)
	}
	return out, nil
}

// transition 校验并持久化运行状态转移:CAS 式更新(WHERE status=from),
// 顺带按 to 维护 started_at/finished_at;成功后经事件总线发布 status 事件。
// requireFrom=true 时,当前状态非 from(竞态/非法)→ ErrInvalidTransition。
// MarkWaitingApproval 实现 Service:running → waiting_approval(审批门进入)。
func (s *service) MarkWaitingApproval(ctx context.Context, id string) error {
	return s.transition(ctx, id, StatusRunning, StatusWaitingApproval, true)
}

// ResumeFromApproval 实现 Service:waiting_approval → running(决定后让 worker 收尾)。
func (s *service) ResumeFromApproval(ctx context.Context, id string) error {
	return s.transition(ctx, id, StatusWaitingApproval, StatusRunning, true)
}

// FailOrphanedRuns 实现 Service:启动时把残留非终态运行清为 failed(孤儿,不可恢复)。
func (s *service) FailOrphanedRuns(ctx context.Context) (int, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx,
		`UPDATE pipeline_runs SET status = ?, finished_at = ?
		 WHERE status IN (?, ?, ?) AND NOT (EXISTS(SELECT 1 FROM k8s_release_continuations c WHERE c.run_id=pipeline_runs.id AND c.state IN ('pending','delivering','running')))`,
		StatusFailed, now, StatusQueued, StatusRunning, StatusWaitingApproval,
	)
	if err != nil {
		return 0, fmt.Errorf("run: fail orphaned runs: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *service) transition(ctx context.Context, id, from, to string, requireFrom bool) error {
	if !canTransition(from, to) {
		return ErrInvalidTransition
	}
	now := time.Now().UTC().Format(time.RFC3339)

	set := "status = ?"
	args := []any{to}
	if to == StatusRunning {
		set += ", started_at = COALESCE(started_at, ?)"
		args = append(args, now)
	}
	if IsTerminal(to) {
		set += ", finished_at = ?"
		args = append(args, now)
	}
	q := "UPDATE pipeline_runs SET " + set + " WHERE id = ?"
	args = append(args, id)
	if requireFrom {
		q += " AND status = ?"
		args = append(args, from)
	}

	res, err := configstate.Queryer(ctx, s.db).ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("run: transition: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrInvalidTransition
	}
	publish := func() { s.bus.publish(Event{Kind: EventStatus, RunID: id, Status: to}) }
	if !configstate.AfterCommit(ctx, publish) {
		publish()
	}
	return nil
}

// failToTerminal 幂等地把运行置为 failed:先读当前状态,已是终态则不动,
// 否则按当前状态合法转移到 failed(queued→failed 或 running→failed)。
// 用于 worker panic/加载失败兜底:不假定来源是 running(避免破坏 started_at 语义)。
func (s *service) failToTerminal(runID string) {
	var status string
	err := s.db.QueryRowContext(context.Background(),
		`SELECT status FROM pipeline_runs WHERE id = ?`, runID).Scan(&status)
	if err != nil {
		// 不存在/读失败:无可兜底(记录已删或库异常)。
		return
	}
	if IsTerminal(status) {
		return // 已终态:幂等返回。
	}
	if err := s.transition(context.Background(), runID, status, StatusFailed, true); err != nil {
		// 竞态(状态在读后被改):非致命,SSE/轮询仍可见最终态。
		_ = err
	}
}

// ensureProjectExists 校验项目存在(运行依附项目)。
func (s *service) ensureProjectExists(ctx context.Context, projectID string) error {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, projectID).Scan(&one)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrProjectNotFound
		}
		return fmt.Errorf("run: check project: %w", err)
	}
	return nil
}

// parseNullTime 把可空 RFC3339 文本解析为 *time.Time(NULL → nil)。
func parseNullTime(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, ns.String)
	if err != nil {
		return nil, fmt.Errorf("run: parse time: %w", err)
	}
	tt := t.UTC()
	return &tt, nil
}

// isForeignKeyErr 判断错误是否为外键约束失败(modernc sqlite 文本含 FOREIGN KEY)。
func isForeignKeyErr(err error) bool { return store.IsForeignKeyErr(err) }

// literalASCIIRegexp never accepts a user-supplied regex. Only ASCII letters get
// fixed case pairs; all other runes are quoted literals. Query length is bounded
// before this helper, and there are no repetitions or user-controlled operators.
func literalASCIIRegexp(query string) string {
	var pattern strings.Builder
	for _, char := range query {
		switch {
		case char >= 'a' && char <= 'z':
			pattern.WriteRune('[')
			pattern.WriteRune(char)
			pattern.WriteRune(char - 'a' + 'A')
			pattern.WriteRune(']')
		case char >= 'A' && char <= 'Z':
			pattern.WriteRune('[')
			pattern.WriteRune(char + 'a' - 'A')
			pattern.WriteRune(char)
			pattern.WriteRune(']')
		default:
			pattern.WriteString(regexp.QuoteMeta(string(char)))
		}
	}
	return pattern.String()
}
