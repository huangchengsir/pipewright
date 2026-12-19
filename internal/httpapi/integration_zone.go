package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/huangchengsir/pipewright/internal/audit"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/integrationzone"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

func integrationZoneHandler(svc *integrationzone.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, id := r.Context(), chi.URLParam(r, "id")
		var result integrationzone.Zone
		var err error
		if r.Method == http.MethodGet {
			result, err = svc.Get(ctx, id)
		} else {
			var input integrationzone.Input
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&input) != nil {
				writeError(w, http.StatusBadRequest, "invalid_integration_zone", "集成区配置格式无效")
				return
			}
			result, err = svc.Apply(ctx, id, input)
			if err == nil || result.Pending {
				recordAudit(ctx, aud, audit.Entry{Action: "integration_zone_update", TargetType: "project", TargetID: id})
			}
		}
		switch {
		case err == nil:
			writeJSON(w, http.StatusOK, result)
		case errors.Is(err, tenancy.ErrForbidden):
			writeError(w, http.StatusForbidden, "forbidden", "无权管理集成区")
		case errors.Is(err, project.ErrNotFound):
			writeError(w, http.StatusNotFound, "not_found", "项目不存在")
		case errors.Is(err, integrationzone.ErrInvalid):
			writeError(w, http.StatusBadRequest, "invalid_integration_zone", "请检查基线、集成分支和参与分支")
		case errors.Is(err, configstate.ErrConflict), errors.Is(err, tenancy.ErrConflict), errors.Is(err, integrationzone.ErrRemoteMoved):
			writeError(w, http.StatusConflict, "integration_zone_conflict", "配置或远端分支已变化，请核对后重试")
		case errors.Is(err, integrationzone.ErrGitUnavailable):
			writeError(w, http.StatusServiceUnavailable, "integration_git_unavailable", "集成区需要 Git 2.38 或更新版本")
		case errors.Is(err, integrationzone.ErrRepository):
			writeError(w, http.StatusBadGateway, "integration_repo_unavailable", "无法读取或写入集成分支，请核对仓库凭据和分支保护")
		default:
			writeError(w, http.StatusInternalServerError, "internal", "无法处理集成区")
		}
	}
}
