package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/me/gowe/pkg/model"
)

// handleListUsers returns registered users with optional filtering and pagination.
// GET /api/v1/admin/users
func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())

	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			model.NewInternalError(err.Error()))
		return
	}

	opts := parseListOptions(r)

	// In-memory filtering.
	searchLower := strings.ToLower(opts.Search)
	filtered := users[:0:0]
	for _, u := range users {
		if searchLower != "" {
			if !strings.Contains(strings.ToLower(u.Username), searchLower) {
				continue
			}
		}
		filtered = append(filtered, u)
	}

	total := len(filtered)
	start, end := paginateBounds(total, opts.Offset, opts.Limit)
	page := filtered[start:end]

	respondList(w, reqID, page, &model.Pagination{
		Total:   total,
		Limit:   opts.Limit,
		Offset:  opts.Offset,
		HasMore: end < total,
	})
}

// handleSetUserRole updates a user's role.
// PUT /api/v1/admin/users/{username}/role
func (s *Server) handleSetUserRole(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	username := chi.URLParam(r, "username")

	var req struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: "invalid JSON body: " + err.Error(),
		})
		return
	}

	// Validate role.
	role := model.UserRole(req.Role)
	if role != model.RoleUser && role != model.RoleAdmin {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: "role must be 'user' or 'admin'",
		})
		return
	}

	// A service identity is never an admin (model.User.IsAdmin).
	if role == model.RoleAdmin && model.IsServiceUsername(username) {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: "a service identity cannot be an admin",
		})
		return
	}

	// Get user.
	user, err := s.store.GetUser(r.Context(), username)
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			model.NewInternalError(err.Error()))
		return
	}
	if user == nil {
		respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("user", username))
		return
	}

	// Don't allow changing anonymous user role.
	if user.IsAnonymous() {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: "cannot change role of anonymous user",
		})
		return
	}

	// Update role.
	user.Role = role
	if err := s.store.UpdateUser(r.Context(), user); err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			model.NewInternalError(err.Error()))
		return
	}

	s.logger.Info("user role updated", "username", username, "role", role)
	respondOK(w, reqID, map[string]any{
		"username": username,
		"role":     role,
	})
}

// handleSetTaskPriority updates a task's queue priority.
// PUT /api/v1/admin/tasks/{tid}/priority
func (s *Server) handleSetTaskPriority(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	tid := chi.URLParam(r, "tid")

	task, err := s.store.GetTask(r.Context(), tid)
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			model.NewInternalError(err.Error()))
		return
	}
	if task == nil {
		respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("task", tid))
		return
	}

	var req struct {
		Priority int `json:"priority"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: "invalid JSON body: " + err.Error(),
		})
		return
	}

	// Priority-only UPDATE: a full-row read-modify-write here could clobber
	// concurrent checkout/report writes (external_id, started_at, state — the
	// same class as the F-J poll bug).
	if err := s.store.UpdateTaskPriority(r.Context(), tid, req.Priority); err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			model.NewInternalError(err.Error()))
		return
	}

	s.logger.Info("task priority updated", "task_id", tid, "priority", req.Priority)
	respondOK(w, reqID, map[string]any{
		"task_id":  tid,
		"priority": req.Priority,
	})
}

// handleSetSubmissionPriority sets the queue priority of a top-level
// submission (SetSubmissionPriority decides).
// PUT /api/v1/admin/submissions/{id}/priority {"priority": n}
func (s *Server) handleSetSubmissionPriority(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	var req struct {
		Priority *int `json:"priority"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Priority == nil {
		msg := `body must be {"priority": <integer>}`
		if err != nil {
			msg = "invalid JSON body: " + err.Error()
		}
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{Code: model.ErrValidation, Message: msg})
		return
	}
	out, err := s.SetSubmissionPriority(r.Context(), requestActor(r), chi.URLParam(r, "id"), *req.Priority)
	if err != nil {
		respondGroupError(w, reqID, err)
		return
	}
	respondOK(w, reqID, out)
}

// handleListActiveTasks returns all QUEUED and RUNNING tasks across all submissions.
// GET /api/v1/admin/tasks/active
func (s *Server) handleListActiveTasks(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())

	active, err := s.store.GetActiveTasks(r.Context())
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			model.NewInternalError(err.Error()))
		return
	}

	active = sanitizeTaskCredentialsSlice(active)

	respondOK(w, reqID, map[string]any{
		"total": len(active),
		"tasks": active,
	})
}
