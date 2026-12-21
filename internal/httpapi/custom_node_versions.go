package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/huangchengsir/pipewright/internal/audit"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/library"
	"github.com/huangchengsir/pipewright/internal/run"
)

type ReusableTrialEnvironment struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type ReusableTrialInput struct {
	ProjectID     string `json:"projectId"`
	Revision      int64  `json:"revision"`
	EnvironmentID string `json:"environmentId"`
	Branch        string `json:"branch"`
	RequestID     string `json:"requestId"`
}

type CustomNodeTrial interface {
	Environments(context.Context, string) ([]ReusableTrialEnvironment, error)
	Start(context.Context, string, int64, ReusableTrialInput) (*run.Run, error)
	Verify(context.Context, string, int64, string) error
}

func mountCustomNodeVersions(ar chi.Router, nodes library.CustomNodeService, rollout *library.CustomNodeRollout, trial CustomNodeTrial, aud audit.Recorder) {
	versions, ok := nodes.(library.CustomNodeVersions)
	if !ok {
		return
	}
	ar.Get("/custom-nodes/{id}/versions", func(w http.ResponseWriter, r *http.Request) {
		data, err := versions.ListVersions(r.Context(), chi.URLParam(r, "id"))
		if err != nil {
			writeCustomNodeFeatureError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"versions": data})
	})
	ar.Get("/custom-nodes/{id}/versions/{version}", func(w http.ResponseWriter, r *http.Request) {
		version, err := strconv.ParseInt(chi.URLParam(r, "version"), 10, 64)
		if err != nil || version <= 0 {
			writeCustomNodeFeatureError(w, configstate.ErrInvalid)
			return
		}
		data, err := versions.GetVersion(r.Context(), chi.URLParam(r, "id"), version)
		if err != nil {
			writeCustomNodeFeatureError(w, err)
			return
		}
		writeJSON(w, 200, data)
	})
	ar.Post("/custom-nodes/{id}/versions", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ExpectedVersion int64  `json:"expectedVersion"`
			DraftRevision   string `json:"draftRevision"`
		}
		if !decodeNodeOperation(w, r, &in) {
			return
		}
		id := chi.URLParam(r, "id")
		version, err := versions.PublishVersion(r.Context(), id, in.ExpectedVersion, in.DraftRevision)
		if err != nil {
			writeCustomNodeFeatureError(w, err)
			return
		}
		auditNodeOperation(r, aud, "custom_node_version_publish", id, map[string]any{"version": version.Version})
		writeJSON(w, 201, version)
	})
	if rollout == nil || trial == nil {
		return
	}
	ar.Get("/custom-nodes/{id}/versions/{version}/rollout", func(w http.ResponseWriter, r *http.Request) {
		version, err := strconv.ParseInt(chi.URLParam(r, "version"), 10, 64)
		if err != nil || version <= 0 || len(r.URL.Query().Get("after")) > 128 {
			writeCustomNodeFeatureError(w, configstate.ErrInvalid)
			return
		}
		projects, next, err := rollout.List(r.Context(), chi.URLParam(r, "id"), version, r.URL.Query().Get("after"))
		if err != nil {
			writeCustomNodeFeatureError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"projects": projects, "next": next})
	})
	ar.Get("/custom-nodes/{id}/versions/{version}/trial-environments", func(w http.ResponseWriter, r *http.Request) {
		version, err := strconv.ParseInt(chi.URLParam(r, "version"), 10, 64)
		if err != nil || version <= 0 {
			writeCustomNodeFeatureError(w, configstate.ErrInvalid)
			return
		}
		if _, err = versions.GetVersion(r.Context(), chi.URLParam(r, "id"), version); err != nil {
			writeCustomNodeFeatureError(w, err)
			return
		}
		options, err := trial.Environments(r.Context(), r.URL.Query().Get("projectId"))
		if err != nil {
			writeCustomNodeFeatureError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"environments": options})
	})
	ar.Post("/custom-nodes/{id}/versions/{version}/trial", func(w http.ResponseWriter, r *http.Request) {
		version, err := strconv.ParseInt(chi.URLParam(r, "version"), 10, 64)
		if err != nil || version <= 0 {
			writeCustomNodeFeatureError(w, configstate.ErrInvalid)
			return
		}
		var in ReusableTrialInput
		if !decodeNodeOperation(w, r, &in) {
			return
		}
		id := chi.URLParam(r, "id")
		rn, err := trial.Start(r.Context(), id, version, in)
		if err != nil {
			writeCustomNodeFeatureError(w, err)
			return
		}
		auditNodeOperation(r, aud, "custom_node_version_trial", id, map[string]any{"version": version, "projectId": rn.ProjectID, "runId": rn.ID})
		writeJSON(w, 201, map[string]any{"runId": rn.ID, "status": rn.Status})
	})
	ar.Get("/custom-nodes/{id}/versions/{version}/trial-proof", func(w http.ResponseWriter, r *http.Request) {
		version, err := strconv.ParseInt(chi.URLParam(r, "version"), 10, 64)
		if err != nil || version <= 0 {
			writeCustomNodeFeatureError(w, configstate.ErrInvalid)
			return
		}
		id := chi.URLParam(r, "id")
		if _, err = versions.GetVersion(r.Context(), id, version); err != nil {
			writeCustomNodeFeatureError(w, err)
			return
		}
		err = trial.Verify(r.Context(), id, version, r.URL.Query().Get("runId"))
		if err != nil && !errors.Is(err, library.ErrRolloutConflict) {
			writeCustomNodeFeatureError(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"verified": err == nil})
	})
	ar.Post("/custom-nodes/{id}/versions/{version}/rollout", func(w http.ResponseWriter, r *http.Request) {
		version, err := strconv.ParseInt(chi.URLParam(r, "version"), 10, 64)
		if err != nil || version <= 0 {
			writeCustomNodeFeatureError(w, configstate.ErrInvalid)
			return
		}
		var in struct {
			TrialRunID string `json:"trialRunId"`
			Projects   []struct {
				ProjectID string `json:"projectId"`
				Revision  int64  `json:"revision"`
			} `json:"projects"`
		}
		if !decodeNodeOperation(w, r, &in) {
			return
		}
		if len(in.Projects) == 0 || len(in.Projects) > 32 {
			writeCustomNodeFeatureError(w, configstate.ErrInvalid)
			return
		}
		id := chi.URLParam(r, "id")
		if _, err = versions.GetVersion(r.Context(), id, version); err != nil {
			writeCustomNodeFeatureError(w, err)
			return
		}
		if err := trial.Verify(r.Context(), id, version, in.TrialRunID); err != nil {
			writeCustomNodeFeatureError(w, err)
			return
		}
		out := make([]map[string]string, 0, len(in.Projects))
		seen := map[string]bool{}
		for _, p := range in.Projects {
			if seen[p.ProjectID] {
				continue
			}
			seen[p.ProjectID] = true
			code := "applied"
			err := rollout.Apply(r.Context(), p.ProjectID, id, version, p.Revision)
			if err != nil {
				// Do not return unauthorized project metadata or configuration.
				code = "review_required"
			} else {
				auditNodeOperation(r, aud, "custom_node_version_apply", id, map[string]any{"version": version, "projectId": p.ProjectID})
			}
			out = append(out, map[string]string{"projectId": p.ProjectID, "outcome": code})
		}
		writeJSON(w, 200, map[string]any{"results": out})
	})
}

func decodeNodeOperation(w http.ResponseWriter, r *http.Request, dst any) bool {
	input := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	input.DisallowUnknownFields()
	if err := input.Decode(dst); err != nil || input.Decode(new(json.RawMessage)) != io.EOF {
		writeError(w, 400, "bad_request", "请求体格式错误")
		return false
	}
	return true
}

func auditNodeOperation(r *http.Request, rec audit.Recorder, action, id string, detail map[string]any) {
	recordAudit(r.Context(), rec, audit.Entry{Actor: auditActor, Action: action, TargetType: audit.TargetCustomNode, TargetID: id, Detail: detail, IP: clientIP(r)})
}

func writeCustomNodeFeatureError(w http.ResponseWriter, err error) {
	if writeAuthorizationError(w, err) {
		return
	}
	switch {
	case errors.Is(err, library.ErrUnsafeTrialGraph):
		writeError(w, 422, "custom_node_trial_local_build_only", "请选用只含本地构建和测试的试跑流水线")
	case errors.Is(err, library.ErrTrialBranchCoverage):
		writeError(w, 422, "custom_node_trial_branch_excludes_jobs", "请选择能运行全部待升级节点的分支")
	case errors.Is(err, library.ErrTrialMissingDefaults), errors.Is(err, run.ErrInvalidParamValue):
		writeError(w, 422, "custom_node_trial_parameters_need_defaults", "请先在流水线设置为必填运行参数设置有效默认值")
	case errors.Is(err, configstate.ErrConflict), errors.Is(err, configstate.ErrBusy), errors.Is(err, library.ErrRolloutConflict):
		writeError(w, 409, "custom_node_rollout_review_required", "配置、权限或试跑结果需要重新核对")
	case errors.Is(err, configstate.ErrInvalid):
		writeError(w, 422, "invalid_custom_node_operation", "请选择有效的项目、版本和测试环境")
	default:
		writeCustomNodeError(w, err)
	}
}
