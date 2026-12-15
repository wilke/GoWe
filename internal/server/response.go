package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/me/gowe/pkg/model"
)

// requestID generates a unique request identifier.
func requestID() string {
	return "req_" + uuid.New().String()[:8]
}

// respondOK writes a success response with the standard envelope.
func respondOK(w http.ResponseWriter, reqID string, data any) {
	respondJSON(w, http.StatusOK, reqID, data, nil, nil)
}

// respondCreated writes a 201 response with the standard envelope.
func respondCreated(w http.ResponseWriter, reqID string, data any) {
	respondJSON(w, http.StatusCreated, reqID, data, nil, nil)
}

// respondList writes a success response with pagination.
// Sets X-Max-Limit header so clients know the maximum page size.
func respondList(w http.ResponseWriter, reqID string, data any, pg *model.Pagination) {
	w.Header().Set("X-Max-Limit", strconv.Itoa(model.MaxListLimit))
	respondJSON(w, http.StatusOK, reqID, data, pg, nil)
}

// respondError writes an error response with the standard envelope.
func respondError(w http.ResponseWriter, reqID string, status int, apiErr *model.APIError) {
	respondJSON(w, status, reqID, nil, nil, apiErr)
}

func respondJSON(w http.ResponseWriter, status int, reqID string, data any, pg *model.Pagination, apiErr *model.APIError) {
	resp := model.Response{
		RequestID:  reqID,
		Timestamp:  time.Now().UTC(),
		Data:       data,
		Pagination: pg,
		Error:      apiErr,
	}
	if apiErr != nil {
		resp.Status = "error"
	} else {
		resp.Status = "ok"
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Error("failed to encode response", "error", err)
	}
}

// respondInternal answers 500 with apiErr. Its message (often a store or
// driver error) goes only to a server admin; any other caller, workers
// included, gets internalErrorMessage with the request id, as the group
// operations do (internalErrorFor). The full message is always logged with
// the request id. Every REST handler answers a 500 through here.
func (s *Server) respondInternal(w http.ResponseWriter, r *http.Request, reqID string, apiErr *model.APIError) {
	s.logger.Error("request failed with an internal error", "request_id", reqID,
		"method", r.Method, "path", r.URL.Path, "error", apiErr.Message)
	if !requestActor(r).IsAdmin {
		apiErr = &model.APIError{Code: model.ErrInternal, Message: internalErrorMessage + " (request " + reqID + ")"}
	}
	respondError(w, reqID, http.StatusInternalServerError, apiErr)
}
