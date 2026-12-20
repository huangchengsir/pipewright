package httpapi

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/huangchengsir/pipewright/internal/pipeline"
	"github.com/huangchengsir/pipewright/internal/tenancy"
)

func makeResourceUsageHandler(db *sql.DB) http.HandlerFunc {
	const pageSize = 30
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		page := 1
		if raw := query.Get("page"); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < 1 || parsed > maxPage {
				writeError(w, http.StatusBadRequest, "invalid_input", "invalid resource usage page")
				return
			}
			page = parsed
		}
		search := query.Get("q")
		if utf8.RuneCountInString(search) > 100 {
			writeError(w, http.StatusBadRequest, "invalid_input", "resource usage search is too long")
			return
		}
		result, err := pipeline.ListResourceUsage(r.Context(), db, chi.URLParam(r, "kind"), chi.URLParam(r, "id"), search, (page-1)*pageSize, pageSize)
		switch {
		case errors.Is(err, pipeline.ErrUsageResourceNotFound), errors.Is(err, tenancy.ErrForbidden):
			writeError(w, http.StatusNotFound, "not_found", "resource not found")
		case err != nil:
			writeError(w, http.StatusInternalServerError, "internal_error", "could not read resource usage")
		default:
			writeJSON(w, http.StatusOK, result)
		}
	}
}
