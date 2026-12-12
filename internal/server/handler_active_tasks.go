package server

import (
	"net/http"

	"github.com/me/gowe/internal/ui"
	"github.com/me/gowe/pkg/model"
)

// handleListVisibleActiveTasks lists the active tasks the caller may see,
// through ListActiveTasks (group_admin.go), which the /tasks page uses too.
// Query: state=running|queued|all (default all); another value is 400. No
// user or the anonymous user: 401.
// GET /api/v1/tasks/active
func (s *Server) handleListVisibleActiveTasks(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	q, err := ui.ParseActiveTaskQuery(r.URL.Query())
	if err != nil {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{Code: model.ErrValidation, Message: err.Error()})
		return
	}
	out, err := s.ListActiveTasks(r.Context(), requestActor(r), q)
	if err != nil {
		respondGroupError(w, reqID, err)
		return
	}
	respondOK(w, reqID, out)
}
