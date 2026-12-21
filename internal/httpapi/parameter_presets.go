package httpapi

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/huangchengsir/pipewright/internal/audit"
	"github.com/huangchengsir/pipewright/internal/run"
)

func makeListParameterPresetsHandler(svc run.ParameterPresetService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "Parameter presets are unavailable")
			return
		}
		list, err := svc.ListPresets(r.Context(), chi.URLParam(r, "id"))
		if err != nil {
			writeConfigError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, list)
	}
}

func makeSaveParameterPresetHandler(svc run.ParameterPresetService, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "Parameter presets are unavailable")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
		var input run.ParameterPreset
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "Invalid parameter preset request")
			return
		}
		projectID := chi.URLParam(r, "id")
		id, err := svc.SavePreset(r.Context(), projectID, input)
		if err != nil {
			writeConfigError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: "parameter_preset.save", TargetType: audit.TargetProject, TargetID: projectID,
			Detail: map[string]any{"presetId": id}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]string{"id": id})
	}
}

func makeDeleteParameterPresetHandler(svc run.ParameterPresetService, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "Parameter presets are unavailable")
			return
		}
		projectID, id := chi.URLParam(r, "id"), chi.URLParam(r, "presetId")
		if err := svc.DeletePreset(r.Context(), projectID, id); err != nil {
			writeConfigError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: "parameter_preset.delete", TargetType: audit.TargetProject, TargetID: projectID,
			Detail: map[string]any{"presetId": id}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]string{"id": id})
	}
}
