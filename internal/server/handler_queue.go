package server

import (
	"net/http"

	"github.com/me/gowe/internal/queuepause"
	"github.com/me/gowe/pkg/model"
)

// handleGetQueue returns the queue pause status (QueueStatus).
// GET /api/v1/admin/queue
func (s *Server) handleGetQueue(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	st, err := s.QueueStatus(r.Context(), requestActor(r))
	if err != nil {
		respondGroupError(w, reqID, err)
		return
	}
	respondOK(w, reqID, st)
}

// handleSetQueue sets one queue switch (SetQueuePause) and returns the
// status after the change.
// PUT /api/v1/admin/queue
func (s *Server) handleSetQueue(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	// model.QueuePauseRequest, telling an absent paused from false.
	var req struct {
		Scope  string `json:"scope"`
		Name   string `json:"name"`
		Paused *bool  `json:"paused"`
		Force  bool   `json:"force"`
	}
	if err := decodeStrict(w, r, &req); err != nil {
		validationErr(w, reqID, "invalid JSON body: "+err.Error())
		return
	}
	if req.Paused == nil {
		validationErr(w, reqID, "paused is required (true or false)")
		return
	}
	st, err := s.SetQueuePause(r.Context(), requestActor(r), model.QueuePauseRequest{Scope: req.Scope, Name: req.Name, Paused: *req.Paused, Force: req.Force})
	if err != nil {
		respondGroupError(w, reqID, err)
		return
	}
	respondOK(w, reqID, st)
}

// submissionsStopped answers a request that would create or restart a
// submission while submissions are stopped (503, or 500 when the switch
// cannot be read) and reports whether it did.
func (s *Server) submissionsStopped(w http.ResponseWriter, r *http.Request, reqID string) bool {
	apiErr := queuepause.CheckSubmissions(r.Context(), s.store)
	switch {
	case apiErr == nil:
		return false
	case apiErr.Code == model.ErrUnavailable:
		respondError(w, reqID, http.StatusServiceUnavailable, apiErr)
	default:
		s.respondInternal(w, r, reqID, apiErr)
	}
	return true
}
