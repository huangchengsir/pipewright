package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/huangchengsir/pipewright/internal/trigger"
)

func triggerDiagnostics(svc trigger.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		d, ok := svc.(trigger.Diagnostics)
		if !ok {
			writeError(w, 503, "unavailable", "触发诊断暂不可用")
			return
		}
		id := chi.URLParam(r, "id")
		var body any
		var err error
		if r.Method == http.MethodGet {
			page := 1
			if raw := r.URL.Query().Get("page"); raw != "" {
				page, err = strconv.Atoi(raw)
				if err != nil {
					writeError(w, 400, "invalid_page", "页码无效")
					return
				}
			}
			body, err = d.Deliveries(r.Context(), id, page)
		} else {
			var in trigger.PushInput
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&in) != nil || decoder.Decode(new(any)) != io.EOF {
				writeError(w, 400, "invalid_preview", "请输入分支和变更文件")
				return
			}
			body, err = d.SimulatePush(r.Context(), id, in)
		}
		if errors.Is(err, trigger.ErrInvalidPreview) {
			writeError(w, 422, "invalid_preview", "请检查输入范围")
			return
		}
		if err != nil {
			writeTriggerError(w, err)
			return
		}
		writeJSON(w, 200, body)
	}
}
