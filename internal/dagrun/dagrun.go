// Package dagrun 把 DAG 调度内核(internal/dag)接进 run 引擎(Epic 8 · Story 8-1↔8-3 桥接)。
//
// Runner 实现 run.Runner 契约,可直接作为 WorkerPool 的执行器:它加载项目的流水线 spec
// (阶段 + 依赖 needs),用 dag 把阶段构成 DAG 调度执行——无依赖阶段并行、按拓扑序推进、
// 任一阶段失败按策略阻断下游(下游阶段记 skipped),并把每个阶段的运行/终态/日志经既有
// StepSink 持久化(复用 run_steps + SSE + 脱敏管道)。
//
// 关注点分离:**单个阶段「怎么执行」**(跑 stage 内并行 job → job 内有序 step、在隔离容器里
// 真实构建/部署)由注入的 StageExecutor 决定——那是 Story 8-2 的活;本包只负责「**按 DAG
// 把阶段编排起来并如实上报**」。未注入真实执行器时用 StubStageExecutor(仅打日志即成功),
// 便于纯单测覆盖编排逻辑、且不冒充真实执行。
//
// 向后兼容:当整个 spec 无任何阶段声明 needs 时,BuildGraph 退化为「按声明序线性」(存量
// 直线流水线行为不变);一旦有阶段声明 needs,严格按声明的 DAG 调度。
package dagrun

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/huangchengsir/pipewright/internal/dag"
	"github.com/huangchengsir/pipewright/internal/kubernetes"
	"github.com/huangchengsir/pipewright/internal/pipeline"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/runretry"
)

// SpecLoader 加载某项目「在某运行分支上」的流水线配置。
//
// branch 是本次运行的目标分支(run.Trigger.Branch),供「流水线即代码」按运行分支取
// `.pipewright.yml`(FR-8-12);库内 loader(pipeline.Service,分支无关)可经 SpecLoaderFunc
// 包成此契约并忽略 branch。branch 为空(如无分支的手动运行)时,实现应退化为既有默认分支行为。
//
// 返回值除 spec 外还报告其来源(SpecSource):本次运行由仓库 `.pipewright.yml` 还是库内
// (网页)配置驱动,供运行详情如实展示「配置来源」(Slice 2)。
type SpecLoader interface {
	Get(ctx context.Context, projectID, branch string) (*pipeline.Config, SpecSource, error)
}

// SpecSource 描述「本次运行的流水线 spec 来自哪里」(配置来源可见性):
//   - FromRepo=true:由仓库根 `.pipewright.yml` 驱动(GitOps),Ref=取用分支/ref、File=文件名。
//   - FromRepo=false:由库内(网页编辑)配置驱动;若是「本想用仓库但回退了」,FallbackReason
//     记回退原因(disabled|no_file|invalid_yaml|degraded|empty|lookup_failed),否则为空。
type SpecSource struct {
	HistoryVersionID string
	Kind             string
	FromRepo         bool
	Ref              string
	File             string
	FallbackReason   string
}

// SpecLoaderFunc 把任意「按 projectID 取配置」的库内 loader(如 pipeline.Service.Get,分支无关)
// 适配成 branch 感知的 SpecLoader:它忽略 branch,直接委托底层 2 参方法。用于把存量库内 loader
// 接进 branch 感知的 dagrun 内核,而不改动其公有 2 参签名(其它调用方不受影响)。
type SpecLoaderFunc func(ctx context.Context, projectID string) (*pipeline.Config, error)

// Get 实现 SpecLoader:忽略 branch,委托底层分支无关的 loader。来源恒为库内配置(FromRepo=false)。
func (f SpecLoaderFunc) Get(ctx context.Context, projectID, _ string) (*pipeline.Config, SpecSource, error) {
	cfg, err := f(ctx, projectID)
	return cfg, SpecSource{FromRepo: false}, err
}

// StageReporter 给 StageExecutor 上报「本阶段」的日志/产物(自动关联到该阶段的 run_steps 序号)。
type StageReporter interface {
	// Log 报告一行日志(stream ∈ stdout|stderr)。落库前由 StepSink 脱敏。
	// 阶段级 reporter:路由到本阶段首个节点 step;节点级 reporter(JobReporter 得到):路由到该节点 step。
	Log(ctx context.Context, stream, line string) error
	// EmitArtifact 报告一条构建产物。
	EmitArtifact(ctx context.Context, a run.Artifact) error

	// ── 节点(job)级 step:运行详情下沉到节点粒度 ──
	// JobRunning 将该 job 对应的 step 置 running。
	JobRunning(ctx context.Context, jobID string) error
	// JobDone 将该 job 对应的 step 置终态(success|failed|skipped)。
	JobDone(ctx context.Context, jobID, status string) error
	// JobReporter 返回一个绑定到该 job step 序号的 reporter:其 Log/EmitArtifact 都归到该节点,
	// 供执行器把每个 job 的日志/产物归到各自 step(无需改动各 job 执行函数体)。
	JobReporter(jobID string) StageReporter
}

// StageExecutor 执行单个阶段(跑其 job/step);返回非 nil 表示该阶段失败。须响应 ctx 取消。
// 真实实现(Story 8-2)在隔离容器内跑 stage 内并行 job 的有序 step;本包默认用 StubStageExecutor。
type StageExecutor func(ctx context.Context, r *run.Run, stage pipeline.Stage, rep StageReporter) error

// StubStageExecutor 是默认占位执行器:为每个 job 打一行日志后即判该阶段成功。
// 不做任何真实构建/部署(诚实占位,真实执行 = Story 8-2)。
func StubStageExecutor(ctx context.Context, _ *run.Run, stage pipeline.Stage, rep StageReporter) error {
	for _, post := range stage.Post {
		if pipeline.PostConditionMatches(post.Condition, false) {
			run.RecordExecution(rep, run.ExecutionStub)
		}
	}
	if len(stage.Services) > 0 {
		run.RecordExecution(rep, run.ExecutionStub)
	}
	if len(stage.Jobs) == 0 {
		_ = rep.Log(ctx, "stdout", fmt.Sprintf("阶段「%s」无 job,跳过执行体", stage.Name))
		return nil
	}
	for _, jb := range stage.Jobs {
		if jb.Type == pipeline.KubernetesJobType {
			return runretry.ErrUnavailable
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		_ = rep.Log(ctx, "stdout", fmt.Sprintf("· %s(%s)", jb.Name, jb.Type))
		if strings.TrimSpace(jb.Type) != "git_source" && strings.TrimSpace(jb.Type) != "push_image" {
			run.RecordExecution(rep, run.ExecutionStub)
		}
	}
	return nil
}

// GateFunc 在进入「审批门」阶段(Gate=true)前阻塞等待人工决定(Story 8-4)。
// 返回 (true,nil)=批准继续;(false,nil)=拒绝(该阶段失败);(_,err)=取消/超时等(阶段失败)。
// 实现(在 main/httpapi 装配)负责:登记待批 + 置 run 状态 waiting_approval + 阻塞协调器 +
// 决定后置回 running。dagrun 经此 hook 解耦,不直接 import run.Service / approval。
type GateFunc func(ctx context.Context, r *run.Run, stage pipeline.Stage) (approved bool, err error)

// StagePreparation freezes external write intent after upstream completion and
// before requesting approval. Close finalizes an unexecuted prepared intent.
type StagePreparation struct {
	Context     context.Context
	RequireGate bool
	Approve     func(context.Context) error
	Close       func(context.Context) error
}
type StagePrepareFunc func(context.Context, *run.Run, pipeline.Stage) (StagePreparation, error)
type SuspensionFunc func(context.Context, *run.Run, map[string]string) error

func WithSuspension(f SuspensionFunc) Option { return func(r *Runner) { r.suspend = f } }

func WithStagePreparation(f StagePrepareFunc) Option { return func(r *Runner) { r.prepare = f } }

// ErrGateRejected 表示审批门被人工拒绝(该阶段失败 → 运行终止)。
var ErrGateRejected = errors.New("dagrun: approval gate rejected")

// Runner 是 DAG 感知的 run.Runner 实现。
type Runner struct {
	loader           SpecLoader
	exec             StageExecutor
	gate             GateFunc
	prepare          StagePrepareFunc
	suspend          SuspensionFunc
	concurrency      int
	gitSourceContext bool
}

// Option 配置 Runner。
type Option func(*Runner)

// WithGate 注入审批门 hook(Story 8-4)。nil 忽略(无门:Gate 阶段直接执行)。
func WithGate(g GateFunc) Option {
	return func(r *Runner) {
		if g != nil {
			r.gate = g
		}
	}
}

// WithConcurrency 设阶段并行上限(<=0 用阶段总数,即「能并行的全并行」)。
func WithConcurrency(n int) Option {
	return func(r *Runner) { r.concurrency = n }
}

// WithStageExecutor 注入真实阶段执行器(Story 8-2)。nil 忽略(保留 Stub)。
func WithStageExecutor(e StageExecutor) Option {
	return func(r *Runner) {
		if e != nil {
			r.exec = e
		}
	}
}

// New 构造 DAG Runner。loader 加载 spec;未注入执行器时用 StubStageExecutor。
func New(loader SpecLoader, opts ...Option) *Runner {
	r := &Runner{loader: loader, exec: StubStageExecutor}
	for _, o := range opts {
		o(r)
	}
	return r
}

// Run 实现 run.Runner:加载 spec → 构 DAG → 按拓扑/并行调度阶段 → 经 StepSink 上报。
//
// StepSink 非并发安全约定:本 Runner 用单一 mutex 串行化所有 sink 调用,即便阶段并行执行,
// 对 sink 的 Plan/StepRunning/StepDone/Log/EmitArtifact 也互斥,安全复用既有持久化管道。
func (r *Runner) Run(ctx context.Context, rn *run.Run, sink run.StepSink) error {
	var cfg *pipeline.Config
	var src SpecSource
	var err error
	ex, recovering := runretry.ExecutionFrom(ctx)
	if recovering {
		snapshot := ex.Snapshot()
		cfg = &pipeline.Config{Spec: snapshot.Spec, HistoryVersionID: snapshot.Source.HistoryVersionID}
		src = SpecSource{Kind: snapshot.Source.Kind, FromRepo: snapshot.Source.Kind == "repo", Ref: snapshot.Source.Ref, File: snapshot.Source.File, FallbackReason: snapshot.Source.Fallback}
		copyRun := *rn
		copyRun.Trigger.Type, copyRun.Trigger.Branch = snapshot.Trigger.Type, snapshot.Trigger.Branch
		copyRun.Trigger.Commit, copyRun.Trigger.Params = snapshot.Trigger.Commit, snapshot.Trigger.Params
		copyRun.Trigger.ResolvedEnvironment = snapshot.Trigger.Environment
		copyRun.Trigger.ResolvedTargetServerIDs = snapshot.Trigger.TargetServerIDs
		rn = &copyRun
	} else {
		cfg, src, err = r.loader.Get(ctx, rn.ProjectID, rn.Trigger.Branch)
	}
	if err != nil {
		return fmt.Errorf("dagrun: load pipeline spec: %w", err)
	}
	// 配置来源可见性(Slice 2):本次运行由仓库 `.pipewright.yml` 还是库内(网页)配置驱动,
	// 经 sink 持久化到运行记录,供运行详情如实展示。best-effort:落库失败仅忽略,不阻断运行。
	if !src.FromRepo && (src.Kind == "" || src.Kind == "stored") {
		src.HistoryVersionID = cfg.HistoryVersionID
	}
	_ = sink.SetSpecSource(ctx, toSinkSpecSource(src))
	// 矩阵展开(P1):把声明了 Matrix 的阶段在纯调度层展开成笛卡尔积的并行 cell 子阶段,
	// 并重映射 needs(下游等所有 cell)。无 matrix 阶段时原样返回。展开后阶段集作为后续
	// 建图 / stageByID / 上报 / 执行的权威集——不改 dag 的并发与失败语义。
	var stages []pipeline.Stage
	if recovering {
		stages, err = ex.Snapshot().ExecutionStages()
		if err != nil {
			return err
		}
	} else {
		stages = ExpandMatrix(cfg.Spec.Stages)
	}
	if len(stages) == 0 {
		// 无阶段:声明零步,直接成功(与既有空流水线语义一致)。
		_ = sink.Plan(ctx, nil)
		return nil
	}

	graph, err := BuildGraph(stages)
	if recovering {
		var nodes []dag.Node
		deps := ex.Snapshot().Compiled.Dependencies
		for _, st := range stages {
			needs, ok := deps[st.ID]
			if !ok {
				return runretry.ErrUnavailable
			}
			nodes = append(nodes, dag.Node{ID: st.ID, Needs: append([]string(nil), needs...), AllowFailure: st.AllowFailure})
		}
		graph, err = dag.New(nodes)
	}
	if err != nil {
		return fmt.Errorf("dagrun: build graph: %w", err)
	}

	// 节点级:拓扑序决定阶段展示序;每个阶段内的 job 按声明序各占一个 step(ordinal 全局连续)。
	// jobOrdinals[stageID] = 该阶段各 job 的全局 ordinal(jobID→ordinal);stageFirstOrd 供阶段级日志归位。
	var sourceCompatibility string
	if r.gitSourceContext {
		deps := pipeline.StageDependencies(stages)
		if recovering {
			deps = ex.Snapshot().Compiled.Dependencies
		}
		ctx, sourceCompatibility = prepareGitSource(ctx, rn, stages, deps, recovering)
	}

	if run.IsProductReleaseExecution(ctx) && (!recovering || !r.gitSourceContext || sourceCompatibility != "") {
		return run.ErrSourceUnavailable
	}

	order := graph.TopoOrder()
	stageByID := make(map[string]pipeline.Stage, len(stages))
	for _, st := range stages {
		stageByID[st.ID] = st
	}
	decls := make([]run.StepDecl, 0, len(order))
	jobOrdinals := make(map[string]map[string]int, len(order))
	stageFirstOrd := make(map[string]int, len(order))
	ord := 0
	seeded := make(map[int]bool)
	initial := dag.Result{}
	for _, id := range order {
		st := stageByID[id]
		stageFirstOrd[id] = ord
		m := make(map[string]int, len(st.Jobs))
		if len(st.Jobs) == 0 {
			// 无 job 的阶段:留一个以阶段名命名的占位 step(键用 stageID,供 finishRemaining 收尾)。
			decls = append(decls, run.StepDecl{Name: st.Name, Stage: st.Name})
			m[id] = ord
			ord++
		}
		for _, jb := range st.Jobs {
			m[jb.ID] = ord
			decl := run.StepDecl{Name: jb.Name, Stage: st.Name}
			if recovering {
				n, ok := ex.Node(id, jb.ID)
				if !ok {
					return runretry.ErrInvalid
				}
				decl.LogicalNodeKey = n.Key
				d := ex.Decision(n)
				if d.Action != "execute" {
					decl.SeedStatus = d.Status
					if decl.SeedStatus != run.StepSuccess && decl.SeedStatus != run.StepFailed {
						decl.SeedStatus = run.StepSkipped
					}
					seeded[ord] = true
				}
			}
			decls = append(decls, decl)
			ord++
		}
		jobOrdinals[id] = m
		if recovering {
			active, failed, skipped := false, false, false
			for _, jb := range st.Jobs {
				n, _ := ex.Node(id, jb.ID)
				d := ex.Decision(n)
				active = active || d.Action == "execute"
				failed = failed || d.Status == run.StepFailed || d.Action == "blocked"
				skipped = skipped || d.Action == "skip"
			}
			for _, control := range []string{"init", "gate", "services", "jobs_done", "cleanup", "barrier"} {
				if n, ok := ex.ControlNode(id, control); ok {
					d := ex.Decision(n)
					active = active || d.Action == "control"
					failed = failed || d.Status == run.StepFailed || d.Status == "outcome_unknown"
					skipped = skipped || d.Status == run.StepSkipped
				}
			}
			if !active {
				status := dag.StatusSuccess
				if failed {
					status = dag.StatusFailed
				} else if skipped {
					status = dag.StatusSkipped
				}
				initial[id] = dag.NodeResult{Status: status}
			}
		}
	}

	var mu sync.Mutex // 串行化对 sink 的全部调用(阶段/节点可能并行)
	lockedSink := func(fn func() error) error {
		mu.Lock()
		defer mu.Unlock()
		return fn()
	}

	// 失败日志捕获:DAG 执行器只把 job 输出经 Log 落 run_logs,从不调 SetFailureLog,导致
	// 失败 run 的 failure_log 为空、AI 诊断「无失败日志」。这里旁路所有经 sink 的日志行(限量
	// 尾部缓冲),阶段失败时把尾部作为 failure_log 落库,喂给 7-2 诊断。脱敏在诊断出网前统一做。
	tap := &tapSink{StepSink: sink}

	if err := lockedSink(func() error { return sink.Plan(ctx, decls) }); err != nil {
		return fmt.Errorf("dagrun: plan: %w", err)
	}

	if sourceCompatibility != "" {
		_ = lockedSink(func() error {
			return sink.Log(ctx, "stdout", stageFirstOrd[order[0]], gitSourceCompatibilityPrefix+sourceCompatibility+"; retaining existing DAG execution without automatic Git context")
		})
	}

	maxc := r.concurrency
	if maxc <= 0 {
		maxc = len(order)
	}

	result := graph.Schedule(ctx, func(ctx context.Context, stageID string) (stageErr error) {
		stage := stageByID[stageID]
		rep := &stageReporter{sink: tap, mu: &mu, jobOrd: jobOrdinals[stageID], firstOrd: stageFirstOrd[stageID], seeded: seeded}
		// 条件执行(Story 8-5):when 不满足 → 整阶段所有节点 skipped(非失败),其下游照「未成功」跳过。
		if !stage.When.Matches(rn.Trigger.Branch, rn.Trigger.Type) {
			_ = rep.Log(ctx, "stdout", fmt.Sprintf(
				"阶段「%s」条件不满足(分支=%q 触发=%q),跳过", stage.Name, rn.Trigger.Branch, rn.Trigger.Type))
			if recovering {
				if err := recordUnstartedStageSkip(context.WithoutCancel(ctx), ex, stage.ID, "condition_skipped"); err != nil {
					return err
				}
			}
			rep.finishRemaining(ctx, run.StepSkipped)
			return dag.ErrSkip
		}
		executorStarted := false
		if recovering {
			defer func() {
				if stageErr != nil && !executorStarted {
					stageErr = errors.Join(stageErr, recordKubernetesPreparationFailure(context.WithoutCancel(ctx), ex, stage))
				}
			}()
		}
		var prepared StagePreparation
		if r.prepare != nil {
			var prepareErr error
			prepared, prepareErr = r.prepare(ctx, rn, stage)
			if prepareErr != nil {
				phase, reason, typed := kubernetes.ReleasePreparationDetails(prepareErr)
				line := "stage preparation: phase=prepare reason=preparation_failed"
				if typed {
					line = "kubernetes preparation: phase=" + phase + " reason=" + reason
				}
				_ = rep.Log(context.WithoutCancel(ctx), "stderr", line)
				rep.finishRemaining(ctx, run.StepFailed)
				return prepareErr
			}
			if prepared.Context != nil {
				ctx = prepared.Context
			}
			if prepared.Close != nil {
				defer func() {
					clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
					defer cancel()
					stageErr = errors.Join(stageErr, prepared.Close(clean))
				}()
			}
			if prepared.RequireGate && (!stage.Gate || r.gate == nil) {
				rep.finishRemaining(ctx, run.StepFailed)
				return ErrGateRejected
			}
		}
		// 人工审批门(Story 8-4):进入该阶段前阻塞等待批准。run 状态由 gate 置 waiting_approval。
		gateNeeded := stage.Gate && r.gate != nil
		if recovering {
			if n, ok := ex.ControlNode(stageID, "gate"); ok && ex.Decision(n).Action == "reuse" && ex.Decision(n).Status == run.StepSuccess {
				gateNeeded = false
			}
		}
		if gateNeeded {
			var gateNode runretry.NodeRef
			if recovering {
				var ok bool
				gateNode, ok = ex.ControlNode(stageID, "gate")
				if !ok {
					return runretry.ErrInvalid
				}
				if err := ex.Begin(ctx, gateNode); err != nil {
					return err
				}
			}
			_ = rep.Log(ctx, "stdout", fmt.Sprintf("⏸ 阶段「%s」等待人工审批…", stage.Name))
			approved, gerr := r.gate(ctx, rn, stage)
			if recovering {
				status := run.StepSuccess
				if !approved || gerr != nil {
					status = run.StepFailed
				}
				if err := ex.Control(context.WithoutCancel(ctx), gateNode, runretry.Outcome{Status: status, ExecutionMode: "real", ExternalOutcome: "verified", Complete: true, Reusable: true}); err != nil && !errors.Is(err, runretry.ErrCheckpoint) {
					return err
				}
			}
			if gerr != nil {
				_ = rep.Log(ctx, "stderr", fmt.Sprintf("审批门中断:%v", gerr))
				rep.finishRemaining(ctx, run.StepFailed)
				return gerr
			}
			if !approved {
				_ = rep.Log(ctx, "stderr", "⛔ 审批被拒绝,终止该阶段")
				rep.finishRemaining(ctx, run.StepFailed)
				return ErrGateRejected
			}
			_ = rep.Log(ctx, "stdout", "✅ 审批通过,继续执行")
		}
		if prepared.Approve != nil {
			if err := prepared.Approve(ctx); err != nil {
				rep.finishRemaining(ctx, run.StepFailed)
				return err
			}
		}
		// 阶段执行体按节点(job)各自上报 running/done(见 build.NewStageExecutor)。执行器未显式
		// 标记的节点由 finishRemaining 兜底:阶段成功→success(如 stub/占位节点);阶段失败→failed
		// (执行器应已把真失败节点标 failed、上游跳过节点标 skipped;剩余未报的归并到失败结果)。
		executorStarted = true
		execErr := r.exec(ctx, rn, stage, rep)
		if errors.Is(execErr, run.ErrSuspended) {
			return execErr
		}
		sweep := run.StepSuccess
		if execErr != nil {
			sweep = run.StepFailed
		}
		rep.finishRemaining(ctx, sweep)
		return execErr
	}, dag.Options{MaxConcurrency: maxc, Initial: initial})

	// 被跳过/取消(从未进入执行)的阶段:其全部节点 step 记为 skipped,避免悬挂 pending。
	for id, nr := range result {
		if nr.Status == dag.StatusSkipped || nr.Status == dag.StatusCanceled {
			if recovering {
				reason := "dependency_skipped"
				if nr.Status == dag.StatusCanceled {
					reason = "canceled_before_start"
				}
				if err := recordUnstartedStageSkip(context.WithoutCancel(ctx), ex, id, reason); err != nil {
					return err
				}
			}
			rep := &stageReporter{sink: tap, mu: &mu, jobOrd: jobOrdinals[id], firstOrd: stageFirstOrd[id], seeded: seeded}
			rep.finishRemaining(ctx, run.StepSkipped)
		}
	}

	if result.Counts()[dag.StatusWaitingAction] > 0 {
		if r.suspend == nil {
			return errors.New("dagrun: suspension coordinator unavailable")
		}
		frontier := map[string]string{}
		for id, nr := range result {
			frontier[id] = string(nr.Status)
		}
		if err := r.suspend(context.WithoutCancel(ctx), rn, frontier); err != nil {
			return err
		}
		return run.ErrSuspended
	}
	// 整体失败判定:仅当有阶段**真失败**(StatusFailed)。条件跳过 / 上游被跳过不令整体失败
	// (上游若真失败,该失败阶段本身即计入 StatusFailed)。
	if result.Counts()[dag.StatusFailed] > 0 {
		// 把捕获的日志尾部落为 failure_log,喂 7-2 AI 诊断(best-effort,不阻断终态)。
		if fl := tap.tail(); fl != "" {
			_ = lockedSink(func() error { return sink.SetFailureLog(ctx, fl) })
		}
		return fmt.Errorf("dagrun: pipeline failed (%v)", summarize(result))
	}
	return nil
}

// recordUnstartedStageSkip writes only known not-started nodes owned by this
// attempt. Inherited/failed/unknown records remain untouched; selecting a later
// repair can execute affected dependency-skipped nodes through a fresh plan.
func recordUnstartedStageSkip(ctx context.Context, ex runretry.Execution, stage, reason string) error {
	for _, n := range ex.Snapshot().Compiled.Nodes {
		if n.ExecutionStageID != stage {
			continue
		}
		d := ex.Decision(n)
		if d.Status != "pending" || (d.Action != "execute" && d.Action != "control") {
			continue
		}
		err := runretry.RecordUnstartedSkip(ctx, n, reason)
		if err != nil && !errors.Is(err, runretry.ErrCheckpoint) {
			return err
		}
	}
	return nil
}

// tapSink 包装真实 StepSink:在转发 Log 的同时把日志行旁路进限量尾部缓冲,供阶段失败时
// 合成 failure_log(DAG 执行器各 job 输出本只落 run_logs、不进 failure_log)。并发安全。
type tapSink struct {
	run.StepSink
	mu  sync.Mutex
	buf []string
}

const tapMaxLines = 400 // 仅留尾部若干行(失败原因通常在末);诊断侧另按字符再截断 + 脱敏

func (t *tapSink) Log(ctx context.Context, stream string, stepOrdinal int, line string) error {
	t.mu.Lock()
	t.buf = append(t.buf, line)
	if len(t.buf) > tapMaxLines {
		t.buf = t.buf[len(t.buf)-tapMaxLines:]
	}
	t.mu.Unlock()
	return t.StepSink.Log(ctx, stream, stepOrdinal, line)
}

func (t *tapSink) tail() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.buf, "\n")
}

func (t *tapSink) RecordExecution(mode string) { run.RecordExecution(t.StepSink, mode) }

func (t *tapSink) RecordTiming(ctx context.Context, ordinal int, span run.TimingSpan) {
	run.RecordTiming(ctx, t.StepSink, ordinal, span)
}

// stageReporter 把一个阶段的节点(job)级 step 上报绑定到各 job 的全局 ordinal,并经 mutex
// 串行化对 sink 的调用。阶段级日志(无 job 上下文)归到本阶段首个节点 step(firstOrd)。
type stageReporter struct {
	sink     run.StepSink
	mu       *sync.Mutex
	jobOrd   map[string]int // jobID → 全局 step ordinal
	firstOrd int            // 阶段级日志/产物归位的 step ordinal
	done     map[string]bool
	seeded   map[int]bool // inherited results have no current-attempt timing
}

func (s *stageReporter) RecordExecution(mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run.RecordExecution(s.sink, mode)
}

func (s *stageReporter) RecordTiming(ctx context.Context, _ int, span run.TimingSpan) {
	run.RecordTiming(ctx, s.sink, -1, span)
}

// Log 阶段级日志 → 归到首个节点 step(节点级 reporter 见 jobReporter 覆盖到各自 ordinal)。
func (s *stageReporter) Log(ctx context.Context, stream, line string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sink.Log(ctx, stream, s.firstOrd, line)
}

func (s *stageReporter) EmitArtifact(ctx context.Context, a run.Artifact) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sink.EmitArtifact(ctx, a)
}

func (s *stageReporter) JobRunning(ctx context.Context, jobID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ord, ok := s.jobOrd[jobID]
	if !ok || s.seeded[ord] {
		return nil
	}
	return s.sink.StepRunning(ctx, ord)
}

func (s *stageReporter) JobDone(ctx context.Context, jobID, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ord, ok := s.jobOrd[jobID]
	if !ok || s.seeded[ord] {
		return nil
	}
	if s.done == nil {
		s.done = make(map[string]bool, len(s.jobOrd))
	}
	s.done[jobID] = true
	return s.sink.StepDone(ctx, ord, status)
}

// JobReporter 返回绑定到该 job ordinal 的节点级 reporter(Log/EmitArtifact 都归该节点)。
// 找不到 jobID(防御)→ 回退到首节点 ordinal。
func (s *stageReporter) JobReporter(jobID string) StageReporter {
	ord, ok := s.jobOrd[jobID]
	if !ok {
		ord = s.firstOrd
	}
	return &jobReporter{sink: s.sink, mu: s.mu, ordinal: ord}
}

// finishRemaining 把本阶段尚未被执行器标记终态的节点 step 统一收尾为 status(skipped/failed),
// 兜底「上游失败被跳过 / 顺序路径提前返回 / 占位放行」等执行器未显式上报的节点,避免悬挂 pending。
func (s *stageReporter) finishRemaining(ctx context.Context, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for jobID, ord := range s.jobOrd {
		if s.done[jobID] || s.seeded[ord] {
			continue
		}
		if s.done == nil {
			s.done = make(map[string]bool, len(s.jobOrd))
		}
		s.done[jobID] = true
		_ = s.sink.StepDone(ctx, ord, status)
	}
}

// jobReporter 是绑定到单个 job step ordinal 的节点级 reporter;其 Log/EmitArtifact 都归该节点。
// JobRunning/JobDone/JobReporter 作用于自身 ordinal(执行器拿到它后直接用 Log/EmitArtifact 即可)。
type jobReporter struct {
	sink    run.StepSink
	mu      *sync.Mutex
	ordinal int
}

func (j *jobReporter) RecordExecution(mode string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	run.RecordExecution(j.sink, mode)
}

func (j *jobReporter) RecordTiming(ctx context.Context, _ int, span run.TimingSpan) {
	run.RecordTiming(ctx, j.sink, j.ordinal, span)
}

func (j *jobReporter) Log(ctx context.Context, stream, line string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.sink.Log(ctx, stream, j.ordinal, line)
}

func (j *jobReporter) EmitArtifact(ctx context.Context, a run.Artifact) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.sink.EmitArtifact(ctx, a)
}

func (j *jobReporter) JobRunning(ctx context.Context, _ string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.sink.StepRunning(ctx, j.ordinal)
}

func (j *jobReporter) JobDone(ctx context.Context, _, status string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.sink.StepDone(ctx, j.ordinal, status)
}

func (j *jobReporter) JobReporter(string) StageReporter { return j }

// toSinkSpecSource 把 dagrun.SpecSource 映射为 run.SpecSource(领域层搬运形状,经 sink 落库)。
// FromRepo → "repo";否则 "stored"(并带回退原因)。
func toSinkSpecSource(s SpecSource) run.SpecSource {
	if s.Kind == "release_rollback" {
		return run.SpecSource{Source: "release_rollback", Ref: s.Ref}
	}
	if s.FromRepo {
		return run.SpecSource{Source: run.SpecSourceRepo, Ref: s.Ref, File: s.File}
	}
	return run.SpecSource{Source: run.SpecSourceStored, Fallback: s.FallbackReason, HistoryVersionID: s.HistoryVersionID}
}

// summarize 汇总各终态计数(用于失败错误信息,不含敏感内容)。
func summarize(res dag.Result) map[dag.Status]int { return res.Counts() }

// BuildGraph 把流水线阶段构成 dag.Graph。
//
//   - 若**任一**阶段声明了 needs:严格按声明的依赖建图。
//   - 若**所有**阶段都无 needs:退化为「按声明序线性」(stage[i] 依赖 stage[i-1]),
//     保持存量直线流水线的执行顺序不变(向后兼容)。
//
// 返回的图已通过 dag.New 的构造校验(存在性 / 自指 / 环);spec 保存时也已校验过,此处兜底。
func BuildGraph(stages []pipeline.Stage) (*dag.Graph, error) {
	dependencies := pipeline.StageDependencies(stages)
	nodes := make([]dag.Node, 0, len(stages))
	for _, st := range stages {
		needs := dependencies[st.ID]
		nodes = append(nodes, dag.Node{ID: st.ID, Needs: needs, AllowFailure: st.AllowFailure})
	}
	return dag.New(nodes)
}

func recordKubernetesPreparationFailure(ctx context.Context, ex runretry.Execution, stage pipeline.Stage) error {
	if len(stage.Jobs) != 1 || stage.Jobs[0].Type != pipeline.KubernetesJobType {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var result error
	n, ok := ex.Node(stage.ID, stage.Jobs[0].ID)
	if !ok {
		return runretry.ErrUnavailable
	}
	if ex.Decision(n).Action == "execute" && ex.Decision(n).Status != "failed" {
		if e := ex.Begin(ctx, n); e == nil {
			result = errors.Join(result, ex.Finish(ctx, n, runretry.Outcome{Status: run.StepFailed, ExecutionMode: run.ExecutionReal, ExternalOutcome: "none", ReasonCode: "kubernetes_preparation_failed"}))
		} else {
			result = errors.Join(result, e)
		}
	}
	for _, key := range []string{"init", "gate", "jobs_done", "cleanup", "barrier"} {
		n, ok := ex.ControlNode(stage.ID, key)
		if !ok {
			continue
		}
		d := ex.Decision(n)
		if d.Status != "pending" && d.Status != "" {
			continue
		}
		if e := ex.Begin(ctx, n); e != nil {
			result = errors.Join(result, e)
			continue
		}
		status, external := run.StepFailed, "none"
		if key == "cleanup" {
			status, external = run.StepSuccess, "verified"
		}
		result = errors.Join(result, ex.Control(ctx, n, runretry.Outcome{Status: status, ExecutionMode: run.ExecutionReal, ExternalOutcome: external, Complete: status == run.StepSuccess, Reusable: status == run.StepSuccess}))
	}
	return result
}
