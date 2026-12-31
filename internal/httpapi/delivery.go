package httpapi

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/huangchengsir/pipewright/internal/configstate"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/huangchengsir/pipewright/internal/agentpool"
	"github.com/huangchengsir/pipewright/internal/audit"
	"github.com/huangchengsir/pipewright/internal/delivery"
	"github.com/huangchengsir/pipewright/internal/deliverydb"
	"github.com/huangchengsir/pipewright/internal/offline"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

func WithDelivery(s *delivery.Service, agent http.Handler) Option {
	return func(o *options) { o.delivery = s; o.agentEndpoint = agent }
}

func mountAgentTransport(r chi.Router, o *options) {
	h := o.agentEndpoint
	if h == nil {
		return
	}
	// The device handler fences new claims and enrollments. Existing heartbeats
	// and completion receipts must still be accepted while maintenance drains.
	// Only this path uses the device protocol. Cookie credentials confer no authority.
	r.Post("/api/agent/v1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Header.Get("Origin") != "" || r.Header.Get("Cookie") != "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func deliveryHandler(s *delivery.Service, rec audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		area, action := chi.URLParam(r, "area"), chi.URLParam(r, "action")
		var req struct {
			Project string          `json:"projectId"`
			Payload json.RawMessage `json:"payload"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
		dec.DisallowUnknownFields()
		if dec.Decode(&req) != nil || dec.Decode(&struct{}{}) != io.EOF || !bytes.HasPrefix(bytes.TrimSpace(req.Payload), []byte("{")) {
			deliveryError(w, delivery.ErrInvalid)
			return
		}
		ctx := r.Context()
		auditWrite := func() {
			target, id := "project", req.Project
			if id == "" {
				target = "agent_pool"
				id, _ = tenancy.ResourceNamespace(ctx, s.DB)
			}
			recordAudit(ctx, rec, audit.Entry{Actor: auditActor, Action: "delivery." + area + "." + action, TargetType: target, TargetID: id, IP: clientIP(r)})
		}
		if area == "offline" && action == "download" {
			body, name, err := s.Download(ctx, req.Project, req.Payload)
			if err != nil {
				deliveryError(w, err)
				return
			}
			defer body.Close()
			if known, ok := body.(interface{ Size() int64 }); ok {
				w.Header().Set("Content-Length", strconv.FormatInt(known.Size(), 10))
			}
			auditWrite()
			w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(name)}))
			w.Header().Set("Content-Type", "application/octet-stream")
			if _, err = io.Copy(w, body); err != nil {
				panic(http.ErrAbortHandler)
			}
			return
		}
		result, err := s.Execute(ctx, req.Project, area, action, req.Payload)
		if err != nil {
			deliveryError(w, err)
			return
		}
		if delivery.IsWrite(area, action) {
			auditWrite()
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func deliveryError(w http.ResponseWriter, err error) {
	code, status := "delivery_failed", 500
	switch {
	case errors.Is(err, tenancy.ErrForbidden):
		code, status = "forbidden", 403
	case errors.Is(err, sql.ErrNoRows):
		code, status = "not_found", 404
	case errors.Is(err, configstate.ErrBusy), errors.Is(err, configstate.ErrConflict), errors.Is(err, deliverydb.ErrConflict) || errors.Is(err, offline.ErrConflict) || errors.Is(err, agentpool.ErrChanged):
		code, status = "delivery_changed", 409
	case errors.Is(err, delivery.ErrInvalid) || errors.Is(err, agentpool.ErrInvalid) || errors.Is(err, offline.ErrInvalid):
		code, status = "delivery_invalid", 400
	case errors.Is(err, agentpool.ErrDisabled) || errors.Is(err, agentpool.ErrUnsupported) || errors.Is(err, offline.ErrUnavailable):
		code, status = "delivery_unavailable", 422
	default:
		switch err.Error() {
		case "sandbox_ref_missing", "sandbox_identity_changed", "sandbox_shared", "sandbox_unknown_outcome", "sandbox_unhealthy", "sandbox_unapproved_commit", "sandbox_quota", "sandbox_unavailable", "sandbox_invalid", "sandbox_invalid_ref", "sandbox_not_ready", "sandbox_conflict", "sandbox_configuration":
			code, status = err.Error(), 422
		}
	}
	writeError(w, status, code, "Delivery request could not be completed")
}
