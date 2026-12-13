package server

import (
	"errors"

	"github.com/me/gowe/internal/scheduler"
	"github.com/me/gowe/pkg/model"
)

// hostExecutorPolicy returns the decision whether username may use executor
// type t, shared by the submission handlers (REST, UI), the UI requeue and
// the scheduler (wired in New). A type that does not run on the server host
// (model.IsServerHostExecutor) is always allowed. A host executor is allowed
// to a server admin (admins.IsAdmin, the rule the admin routes apply; a
// service identity never is one) and to the anonymous user while anonymous
// access is enabled and --anonymous-executors allows the type. Everyone else
// is refused; with no admin configuration there are no admins.
func hostExecutorPolicy(admins *AdminConfig, anon *AnonymousConfig) func(username string, t model.ExecutorType) bool {
	return func(username string, t model.ExecutorType) bool {
		if !model.IsServerHostExecutor(t) {
			return true
		}
		if username == model.AnonymousUser.Username {
			return anon != nil && anon.Enabled && anon.IsExecutorAllowed(t)
		}
		return admins != nil && admins.IsAdmin(username)
	}
}

// hostExecutorSetter is the scheduler side of the wiring
// (scheduler.Loop.SetHostExecutorPolicy).
type hostExecutorSetter interface {
	SetHostExecutorPolicy(func(username string, t model.ExecutorType) bool)
}

var _ hostExecutorSetter = (*scheduler.Loop)(nil)

// HostExecutorAllowed reports whether username may use executor type t
// (hostExecutorPolicy). Used by the web UI's requeue check (ui.Config).
func (s *Server) HostExecutorAllowed(username string, t model.ExecutorType) bool {
	return s.hostExecutorAllowed(username, t)
}

// CheckHostExecutors refuses (model.HostExecutorDenied) a workflow of which a
// top-level CommandLineTool step resolves, as far as known at submission time
// (submissionExecutorTypes), to a server host executor username may not
// use. Steps that are not an inline CommandLineTool (ExpressionTools, run by
// the scheduler, and sub-workflows) are left to the dispatch check, which is
// authoritative.
func (s *Server) CheckHostExecutors(username string, wf *model.Workflow) error {
	types := s.submissionExecutorTypes(wf)
	for i, step := range wf.Steps {
		if step.ToolInline == nil || step.ToolInline.Class == "ExpressionTool" {
			continue
		}
		if !s.hostExecutorAllowed(username, types[i]) {
			return errors.New(model.HostExecutorDenied)
		}
	}
	return nil
}
