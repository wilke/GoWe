package server

import (
	"net/http"

	"github.com/me/gowe/internal/ui"
	"github.com/me/gowe/pkg/model"
)

// handleListServices lists the long-running services (gowe:Service tasks)
// the caller may see, through ListServices (group_admin.go), which the
// /services page uses too. Query: all=true (ended services too), label
// (repeatable, "key:value" or "value"), limit (1-500, default 200); a
// malformed one is 400 (ui.ParseServiceQuery). No user or the anonymous
// user: 401.
// GET /api/v1/services
func (s *Server) handleListServices(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	q, err := ui.ParseServiceQuery(r.URL.Query())
	if err != nil {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{Code: model.ErrValidation, Message: err.Error()})
		return
	}
	out, err := s.ListServices(r.Context(), requestActor(r), q)
	if err != nil {
		respondGroupError(w, reqID, err)
		return
	}
	respondOK(w, reqID, map[string]any{"services": out})
}
