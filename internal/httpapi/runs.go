package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

// maxPage 是列表分页 page 的上界:防极大 page 致 (page-1)*size OFFSET 溢出。
const maxPage = 100000

// runSubscriber 抽象「订阅单个 run 的状态/步骤事件」的能力(由 worker pool 实现)。
// SSE handler 据此推送,无需轮询 DB(避免 SetMaxOpenConns(1) 下长连接占用唯一连接)。
type runSubscriber interface {
	Subscribe(runID string) (<-chan run.Event, func())
}

// ---- 冻结 run-detail DTO 契约 ------------------------------------------
//
// 形状由 Story 3.1 定死;Epic 4(targets)/Epic 7(diagnosis)只往 null 块填值、
// 不得改字段名/层级/可选性。本期 targets/diagnosis 恒为 null。

// runDetailDTO 是 GET /api/runs/{id} 响应体(冻结)。
type runDetailDTO struct {
	AccessEnvironmentID string           `json:"accessEnvironmentId,omitempty"`
	ExecutionKind       string           `json:"executionKind,omitempty"`
	LogicalRunID        string           `json:"logicalRunId,omitempty"`
	SourceRunID         string           `json:"sourceRunId,omitempty"`
	RetryInitiator      string           `json:"retryInitiator,omitempty"`
	AttemptNumber       int64            `json:"attemptNumber,omitempty"`
	ID                  string           `json:"id"`
	ProjectID           string           `json:"projectId"`
	ProjectName         string           `json:"projectName"`
	Status              string           `json:"status"`
	Trigger             triggerInfo      `json:"trigger"`
	Steps               []stepDTO        `json:"steps"`
	TimingSpans         []run.TimingSpan `json:"timingSpans,omitempty"`
	CreatedAt           string           `json:"createdAt"`
	StartedAt           *string          `json:"startedAt"`
	FinishedAt          *string          `json:"finishedAt"`
	DurationMs          *int64           `json:"durationMs"`
	// 配置来源(GitOps 配置来源可见性 · Slice 2):本次运行由仓库 `.pipewright.yml`("repo")还是
	// 库内网页配置("stored")驱动;""=未记录(老运行)。SpecSourceRef/File 在 repo 来源时有值;
	// SpecSourceFallback 在 stored 来源且「本想用仓库但回退」时记原因(no_file|invalid_yaml|…)。
	SpecSource         string `json:"specSource"`
	SpecSourceRef      string `json:"specSourceRef"`
	SpecSourceFile     string `json:"specSourceFile"`
	SpecSourceFallback string `json:"specSourceFallback"`
	HistoryVersionID   string `json:"historyVersionId,omitempty"`
	// artifacts:Story 3.4 填(构建产物契约 / FR-6);成功/有产物时为数组,否则 []。形状冻结。
	Artifacts []artifactDTO `json:"artifacts"`
	// targets:Epic 4(Story 4.2)填(SSH 部署执行 / FR-10)。部署过 → 数组;否则 null。
	// 子 DTO 形状冻结(serverId/serverName/status/message/startedAt/finishedAt);4-4/4-5 只置状态/新增,不改形状。
	Targets *any `json:"targets"`
	// diagnosis:Epic 7 填(AI 诊断);本期恒 null。形状冻结,不在本期建模。
	Diagnosis *any `json:"diagnosis"`
}

type triggerInfo struct {
	Type   string `json:"type"`
	Branch string `json:"branch"`
	Commit string `json:"commit"`
	Actor  string `json:"actor"`
}

type stepDTO struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Stage      string  `json:"stage,omitempty"` // 所属阶段名(节点级分组;空 = 未分组)
	Status     string  `json:"status"`
	StartedAt  *string `json:"startedAt"`
	FinishedAt *string `json:"finishedAt"`
	DurationMs *int64  `json:"durationMs"`
}

// runListItemDTO 是 GET /api/runs 列表行(精简;不含 steps/targets/diagnosis)。
type runListItemDTO struct {
	ExecutionKind  string      `json:"executionKind,omitempty"`
	LogicalRunID   string      `json:"logicalRunId,omitempty"`
	SourceRunID    string      `json:"sourceRunId,omitempty"`
	RetryInitiator string      `json:"retryInitiator,omitempty"`
	AttemptNumber  int64       `json:"attemptNumber,omitempty"`
	ID             string      `json:"id"`
	ProjectID      string      `json:"projectId"`
	ProjectName    string      `json:"projectName"`
	Status         string      `json:"status"`
	Trigger        triggerInfo `json:"trigger"`
	CreatedAt      string      `json:"createdAt"`
	DurationMs     *int64      `json:"durationMs"`
}

type runListDTO struct {
	Items []runListItemDTO `json:"items"`
	Page  int              `json:"page"`
	Total int              `json:"total"`
}

func rfc3339Ptr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

// durationMs 计算 [start,end] 毫秒时长;任一为 nil → nil。
func durationMs(start, end *time.Time) *int64 {
	if start == nil || end == nil {
		return nil
	}
	ms := end.Sub(*start).Milliseconds()
	return &ms
}

func toTriggerInfo(t run.Trigger) triggerInfo {
	return triggerInfo{Type: t.Type, Branch: t.Branch, Commit: t.Commit, Actor: t.Actor}
}

// toRunDetailDTO 映射运行到冻结 run-detail DTO。artifacts 填 Story 3.4 的产物 slot
// (成功/有产物时非空,否则 []);刚创建/进行中的运行传 nil(尚无产物 → [])。
// targets 填 Story 4.2 的部署 slot:部署过 → 数组;否则 null(传 nil/空切片 → null)。
func toRunDetailDTO(r *run.Run, artifacts []run.Artifact, targets []run.DeployTarget) runDetailDTO {
	steps := make([]stepDTO, 0, len(r.Steps))
	for i := range r.Steps {
		st := r.Steps[i]
		steps = append(steps, stepDTO{
			ID:         st.ID,
			Name:       st.Name,
			Stage:      st.Stage,
			Status:     st.Status,
			StartedAt:  rfc3339Ptr(st.StartedAt),
			FinishedAt: rfc3339Ptr(st.FinishedAt),
			DurationMs: durationMs(st.StartedAt, st.FinishedAt),
		})
	}
	// diagnosis:Story 7.2 填(失败且已诊断时非 null;否则 null)。冻结子 DTO 形状。
	var diagnosis *any
	if dto := toDiagnosisDTO(r.Diagnosis); dto != nil {
		var v any = dto
		diagnosis = &v
	}

	// targets:Story 4.2 填(部署过 → 数组;否则 null)。冻结子 DTO 形状。
	var targetsSlot *any
	if len(targets) > 0 {
		var v any = toTargetDTOs(targets)
		targetsSlot = &v
	}

	return runDetailDTO{
		AccessEnvironmentID: r.AccessEnvironmentID,
		ExecutionKind:       r.ExecutionKind, LogicalRunID: r.LogicalRunID, SourceRunID: r.SourceRunID, RetryInitiator: r.RetryInitiator, AttemptNumber: r.AttemptNumber,
		ID:          r.ID,
		ProjectID:   r.ProjectID,
		ProjectName: r.ProjectName,
		Status:      r.Status,
		Trigger:     toTriggerInfo(r.Trigger),
		Steps:       steps,
		TimingSpans: r.TimingSpans,
		CreatedAt:   r.CreatedAt.UTC().Format(time.RFC3339),
		StartedAt:   rfc3339Ptr(r.StartedAt),
		FinishedAt:  rfc3339Ptr(r.FinishedAt),
		DurationMs:  durationMs(r.StartedAt, r.FinishedAt),

		SpecSource:         r.SpecSource.Source, // Slice 2:配置来源可见性("repo"/"stored"/"")
		SpecSourceRef:      r.SpecSource.Ref,
		SpecSourceFile:     r.SpecSource.File,
		SpecSourceFallback: r.SpecSource.Fallback,
		HistoryVersionID:   r.SpecSource.HistoryVersionID,

		Artifacts: toArtifactDTOs(artifacts), // Story 3.4 填(FR-6);无产物 → []
		Targets:   targetsSlot,               // Story 4.2 填(部署过 → 数组;否则 null);形状冻结
		Diagnosis: diagnosis,                 // Story 7.2 填(无诊断 → nil);形状冻结
	}
}

func toRunListItemDTO(r *run.Run) runListItemDTO {
	return runListItemDTO{
		ExecutionKind: r.ExecutionKind, LogicalRunID: r.LogicalRunID, SourceRunID: r.SourceRunID, RetryInitiator: r.RetryInitiator, AttemptNumber: r.AttemptNumber,
		ID:          r.ID,
		ProjectID:   r.ProjectID,
		ProjectName: r.ProjectName,
		Status:      r.Status,
		Trigger:     toTriggerInfo(r.Trigger),
		CreatedAt:   r.CreatedAt.UTC().Format(time.RFC3339),
		DurationMs:  durationMs(r.StartedAt, r.FinishedAt),
	}
}

// writeRunError 把领域错误映射为契约错误码/状态码。
func writeRunError(w http.ResponseWriter, err error) {
	if errors.Is(err, tenancy.ErrForbidden) || errors.Is(err, tenancy.ErrConflict) {
		accessError(w, err)
		return
	}

	switch {
	case errors.Is(err, run.ErrNotFound):
		writeError(w, http.StatusNotFound, "run_not_found", "运行不存在")
	case errors.Is(err, run.ErrProjectNotFound):
		writeError(w, http.StatusNotFound, "project_not_found", "项目不存在")
	case errors.Is(err, run.ErrNotCancelable):
		writeError(w, http.StatusConflict, "run_not_cancelable", "运行已结束,无法取消")
	case errors.Is(err, run.ErrInvalidFilter):
		writeError(w, http.StatusBadRequest, "invalid_filter", "搜索条件不合法")
	case errors.Is(err, run.ErrInvalidStatus):
		writeError(w, http.StatusBadRequest, "invalid_status", "状态筛选值非法")
	default:
		writeError(w, http.StatusInternalServerError, "internal", "服务器内部错误")
	}
}

// makeListRunsHandler 返回 GET /api/runs handler(筛选 projectId/status + 分页 page）。
func makeListRunsHandler(svc run.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "运行服务未初始化")
			return
		}
		q := r.URL.Query()
		page := 1
		if v := q.Get("page"); v != "" {
			p, err := strconv.Atoi(v)
			if err != nil || p < 1 {
				writeError(w, http.StatusBadRequest, "invalid_page", "page 必须为不小于 1 的整数")
				return
			}
			if p > maxPage {
				writeError(w, http.StatusBadRequest, "invalid_page", "page 超出上界")
				return
			}
			page = p
		}
		pageSize := 0
		if v := q.Get("pageSize"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 100 {
				writeError(w, http.StatusBadRequest, "invalid_page_size", "pageSize 必须为 1–100")
				return
			}
			pageSize = n
		}
		var after time.Time
		if v := q.Get("after"); v != "" {
			parsed, err := time.Parse(time.RFC3339, v)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_after", "after 必须为 RFC3339 时间")
				return
			}
			after = parsed
		}
		res, err := svc.List(r.Context(), run.ListFilter{
			ProjectID: q.Get("projectId"),
			Query:     q.Get("q"), After: after, PageSize: pageSize,
			Status: q.Get("status"),
			Page:   page,
		})
		if err != nil {
			writeRunError(w, err)
			return
		}
		items := make([]runListItemDTO, 0, len(res.Items))
		for i := range res.Items {
			items = append(items, toRunListItemDTO(&res.Items[i]))
		}
		writeJSON(w, http.StatusOK, runListDTO{Items: items, Page: res.Page, Total: res.Total})
	}
}

// makeGetRunHandler 返回 GET /api/runs/{id} handler(冻结 run-detail DTO;targets/diagnosis=null）。
func makeGetRunHandler(svc run.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "运行服务未初始化")
			return
		}
		id := chi.URLParam(r, "id")
		rn, err := run.GetWithTimings(r.Context(), svc, id)
		if err != nil {
			writeRunError(w, err)
			return
		}
		// 填 Story 3.4 产物 slot(成功/有产物时非空,否则 [])。读失败不阻断详情(降级为空产物)。
		artifacts, aerr := svc.ListArtifacts(r.Context(), id)
		if aerr != nil {
			artifacts = nil
		}
		// 填 Story 4.2 部署 slot(部署过 → 数组;否则 null)。读失败不阻断详情(降级为无部署)。
		targets, terr := svc.ListDeployTargets(r.Context(), id)
		if terr != nil {
			targets = nil
		}
		writeJSON(w, http.StatusOK, toRunDetailDTO(rn, artifacts, targets))
	}
}

// makeCancelRunHandler 返回 POST /api/runs/{id}/cancel handler(过 CSRF;返回更新后 run）。
func makeCancelRunHandler(svc run.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "运行服务未初始化")
			return
		}
		id := chi.URLParam(r, "id")
		rn, err := svc.Cancel(r.Context(), id)
		if err != nil {
			writeRunError(w, err)
			return
		}
		// 取消返回的是进行中→终态(failed)快照,通常无产物/无部署;nil → []/null(仿成功路径 slot 形状)。
		writeJSON(w, http.StatusOK, toRunDetailDTO(rn, nil, nil))
	}
}

// makeRunEventsHandler 返回 GET /api/runs/{id}/events SSE handler。
// 推 event: status(run 状态)与 event: step(步骤状态)JSON;仅状态,不含日志正文(=3-6)。
// 经事件总线订阅(不轮询 DB);心跳保活;客户端断连/服务停机即清理订阅。
func makeRunEventsHandler(svc run.Service, sub runSubscriber) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil || sub == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "运行服务未初始化")
			return
		}
		id := chi.URLParam(r, "id")

		flusher, ok := w.(http.Flusher)
		if !ok {
			writeError(w, http.StatusInternalServerError, "internal", "服务器不支持流式响应")
			return
		}

		// 先订阅、再取快照(顺序关键):订阅注册早于快照,确保快照与订阅之间产生的事件
		// (含终态 status)不会漏掉;否则"先 Get 后 Subscribe"窗口内的终态会丢失致永久挂起。
		events, cancel := sub.Subscribe(id)
		defer cancel()

		// 订阅就绪后取当前快照(降级:无 SSE 也可轮询此快照)。run 不存在则 404。
		rn, err := svc.Get(r.Context(), id)
		if err != nil {
			cancel() // 释放订阅;尚未写任何 SSE 帧,可正常返回错误状态码。
			writeRunError(w, err)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		// The actor and run stay pinned to this request. Reuse the normal service
		// query for every frame, so role/session revocation also applies after the
		// snapshot/history has already been loaded. Never send cached private data
		// after authorization fails, and stop immediately on a disconnected writer.
		send := func(event, data string) bool {
			if r.Context().Err() != nil {
				return false
			}
			if _, err := svc.Get(r.Context(), id); err != nil {
				return false
			}
			return writeSSE(w, flusher, event, data) == nil
		}
		sendStatus := func(status string) bool {
			snapshot, err := run.GetWithTimings(r.Context(), svc, id)
			if err != nil {
				return false
			}
			return writeSSE(w, flusher, string(run.EventStatus), statusPayload(id, status, snapshot.TimingSpans)) == nil
		}
		replaySeq := 0
		hist, herr := svc.GetLogs(r.Context(), id, 0)
		if herr != nil {
			return
		}
		for i := range hist {
			if !send(string(run.EventLog), logPayload(id, hist[i])) {
				return
			}
			replaySeq = hist[i].Seq
		}
		if !sendStatus(rn.Status) {
			return
		}
		if run.IsTerminal(rn.Status) {
			return
		}
		ctx := r.Context()
		heartbeat := time.NewTicker(15 * time.Second)
		defer heartbeat.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-heartbeat.C:
				cur, err := svc.Get(ctx, id)
				if err != nil {
					return
				}
				if run.IsTerminal(cur.Status) {
					if !sendStatus(cur.Status) {
						return
					}
					return
				}
				if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
					return
				}
				if err := http.NewResponseController(w).Flush(); err != nil {
					return
				}
			case ev, more := <-events:
				if !more {
					return
				}
				if ev.RunID != id {
					return
				}
				switch ev.Kind {
				case run.EventStatus:
					if !sendStatus(ev.Status) {
						return
					}
					if run.IsTerminal(ev.Status) {
						return
					}
				case run.EventStep:
					if !send(string(run.EventStep), stepPayload(id, ev.Step)) {
						return
					}
				case run.EventLog:
					if ev.Log.Seq <= replaySeq {
						continue
					}
					if !send(string(run.EventLog), logPayload(id, ev.Log)) {
						return
					}
					replaySeq = ev.Log.Seq
				}
			}
		}
	}
}

// writeSSE 写一帧 SSE 事件(event: <name>\n data: <json>\n\n)并 flush。
func writeSSE(w http.ResponseWriter, flusher http.Flusher, event, data string) error {
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
		return err
	}
	if f, ok := flusher.(interface{ FlushError() error }); ok {
		return f.FlushError()
	}
	flusher.Flush()
	return nil
}

// statusPayload 构造 status 事件 JSON(经 json.Marshal,安全转义)。
func statusPayload(runID, status string, timings []run.TimingSpan) string {
	b, _ := json.Marshal(struct {
		RunID       string           `json:"runId"`
		Status      string           `json:"status"`
		TimingSpans []run.TimingSpan `json:"timingSpans,omitempty"`
	}{runID, status, timings})
	return string(b)
}

// stepPayload 构造 step 事件 JSON(仅状态元数据,不含日志正文=3-6)。
func stepPayload(runID string, st run.Step) string {
	b, _ := json.Marshal(map[string]any{
		"runId":   runID,
		"id":      st.ID,
		"name":    st.Name,
		"status":  st.Status,
		"ordinal": st.Ordinal,
	})
	return string(b)
}

// ---- 冻结 log 契约(Story 3.6;camelCase;text 已脱敏) ----------------------

// logLineDTO 是单行日志(SSE log 事件负载 + logs 拉取 DTO 共用形状)。
type logLineDTO struct {
	Seq         int    `json:"seq"`
	Ts          string `json:"ts"`
	Stream      string `json:"stream"`
	StepOrdinal int    `json:"stepOrdinal"`
	Text        string `json:"text"`
}

// runLogsDTO 是 GET /api/runs/{id}/logs 响应体(冻结)。
type runLogsDTO struct {
	Lines    []logLineDTO `json:"lines"`
	NextSeq  int          `json:"nextSeq"`
	Complete bool         `json:"complete"`
}

func toLogLineDTO(l run.LogLine) logLineDTO {
	return logLineDTO{
		Seq:         l.Seq,
		Ts:          l.Ts.UTC().Format(time.RFC3339),
		Stream:      l.Stream,
		StepOrdinal: l.StepOrdinal,
		Text:        l.Text,
	}
}

// logPayload 构造 log SSE 事件 JSON(已脱敏文本;经 json.Marshal 安全转义)。
func logPayload(_ string, l run.LogLine) string {
	b, _ := json.Marshal(toLogLineDTO(l))
	return string(b)
}

// makeRunLogsHandler 返回 GET /api/runs/{id}/logs handler(认证;非 SSE 历史拉取 / 分页)。
// 查询 ?sinceSeq=<int>(默认 0)→ 返回该 seq 之后的行(升序);nextSeq=末行 seq+1;
// complete=run 是否已终态(前端据此停止轮询)。run 不存在 → 404 run_not_found。
func makeRunLogsHandler(svc run.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "运行服务未初始化")
			return
		}
		id := chi.URLParam(r, "id")

		// run 存在性 + 终态:不存在 → 404(GetLogs 对不存在 run 返回空,不报错)。
		rn, err := svc.Get(r.Context(), id)
		if err != nil {
			writeRunError(w, err)
			return
		}

		sinceSeq := 0
		if v := r.URL.Query().Get("sinceSeq"); v != "" {
			n, perr := strconv.Atoi(v)
			if perr != nil || n < 0 {
				writeError(w, http.StatusBadRequest, "invalid_since_seq", "sinceSeq 必须为不小于 0 的整数")
				return
			}
			sinceSeq = n
		}

		lines, err := svc.GetLogs(r.Context(), id, sinceSeq)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "服务器内部错误")
			return
		}

		dto := runLogsDTO{
			Lines:    make([]logLineDTO, 0, len(lines)),
			NextSeq:  sinceSeq,
			Complete: run.IsTerminal(rn.Status),
		}
		for i := range lines {
			dto.Lines = append(dto.Lines, toLogLineDTO(lines[i]))
		}
		if n := len(lines); n > 0 {
			dto.NextSeq = lines[n-1].Seq + 1
		}
		writeJSON(w, http.StatusOK, dto)
	}
}
