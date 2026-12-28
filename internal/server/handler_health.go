package server

import (
	"context"
	"net/http"
	"runtime"
	"sort"
	"time"

	"github.com/me/gowe/internal/queuepause"
	"github.com/me/gowe/internal/scheduler"
	"github.com/me/gowe/pkg/model"
)

type workerSummary struct {
	Online   int      `json:"online"`
	Offline  int      `json:"offline"`
	Runtimes []string `json:"runtimes"`
	Groups   []string `json:"groups"`
}

type healthResponse struct {
	Status  string `json:"status"`
	Version string `json:"version"`
	// The fields below are answered to authenticated callers only.
	GoVersion string            `json:"go_version,omitempty"`
	Uptime    string            `json:"uptime,omitempty"`
	Scheduler string            `json:"scheduler,omitempty"`
	Store     string            `json:"store,omitempty"`
	Executors map[string]string `json:"executors,omitempty"`
	Workers   *workerSummary    `json:"workers,omitempty"`
	// TokenBlessing is the provider-token policy mode: "enforce" or the loud
	// "dev" (unblessed tools that request the token are granted it).
	TokenBlessing string `json:"token_blessing,omitempty"`
	// Queue is what is paused: the server, worker groups, new submissions.
	Queue *queuepause.State `json:"queue,omitempty"`
}

func (s *Server) executorStatus() map[string]string {
	status := make(map[string]string)
	for _, t := range []model.ExecutorType{
		model.ExecutorTypeLocal,
		model.ExecutorTypeContainer,
		model.ExecutorTypeBVBRC,
		model.ExecutorTypeWorker,
	} {
		if s.registry != nil && s.registry.Has(t) {
			status[string(t)] = "available"
		} else {
			status[string(t)] = "unavailable"
		}
	}
	// Apptainer registers as its own type but is functionally "container".
	if s.registry != nil && s.registry.Has(model.ExecutorTypeApptainer) {
		status["container"] = "available"
	}
	return status
}

func (s *Server) workerSummary(ctx context.Context) *workerSummary {
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		return nil
	}
	ws := &workerSummary{
		Runtimes: []string{},
		Groups:   []string{},
	}
	runtimes := make(map[string]bool)
	groups := make(map[string]bool)
	for _, w := range workers {
		switch w.State {
		case model.WorkerStateOnline:
			ws.Online++
		default:
			ws.Offline++
		}
		for _, rt := range model.ParseRuntimes(w.Runtime) {
			if rt != model.RuntimeNone {
				runtimes[string(rt)] = true
			}
		}
		g := w.Group
		if g == "" {
			g = "default"
		}
		groups[g] = true
	}
	for rt := range runtimes {
		ws.Runtimes = append(ws.Runtimes, rt)
	}
	for g := range groups {
		ws.Groups = append(ws.Groups, g)
	}
	sort.Strings(ws.Runtimes)
	sort.Strings(ws.Groups)
	return ws
}

// schedulerStatus reports the scheduler's lifecycle state. A nil scheduler
// (server started without one, e.g. some tests) reports "not_started" the
// same as one that hasn't had Start called yet.
func (s *Server) schedulerStatus() string {
	if s.scheduler == nil {
		return scheduler.StateNotStarted
	}
	return s.scheduler.State()
}

// handleHealth answers status and version to every caller (probes, start
// scripts). The rest (Go version, uptime, scheduler, executors, worker
// summary with group names, token-blessing mode, queue pause) goes only to an
// authenticated caller: a request carrying credentials is authenticated as
// on every other API route (bad credentials: 401), and the anonymous user
// of --allow-anonymous counts as unauthenticated.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if len(r.Header.Values("Authorization")) == 0 && len(r.Header.Values("X-MG-RAST-Token")) == 0 {
		s.writeHealth(w, r)
		return
	}
	apiAuthMiddleware(s.store, s.adminConfig, s.anonConfig, s.logger, s.tokenVerifier, s.allowUnverifiedMGRAST, s.authDenylist)(
		http.HandlerFunc(s.writeHealth)).ServeHTTP(w, r)
}

func (s *Server) writeHealth(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	version := s.config.Version
	if version == "" {
		version = "dev"
	}
	resp := healthResponse{Status: "healthy", Version: version}
	if uc := UserFromContext(r.Context()); uc != nil && uc.User != nil && !uc.User.IsAnonymous() {
		resp.GoVersion = runtime.Version()
		resp.Uptime = time.Since(s.startTime).Round(time.Second).String()
		resp.Scheduler = s.schedulerStatus()
		resp.Store = "skeleton"
		resp.Executors = s.executorStatus()
		resp.Workers = s.workerSummary(r.Context())
		resp.TokenBlessing = s.tokenBlessingMode()
		if st, err := queuepause.Load(r.Context(), s.store); err != nil {
			s.logger.Warn("health: queue pause not read", "error", err)
		} else {
			resp.Queue = &st
		}
	}
	respondOK(w, reqID, resp)
}
