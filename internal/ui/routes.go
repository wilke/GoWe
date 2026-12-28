package ui

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

// RegisterRoutes registers all UI routes on the given router.
func (ui *UI) RegisterRoutes(r chi.Router) {
	// Every UI response carries the Content-Security-Policy.
	r = r.With(ContentSecurityPolicyMiddleware)

	// Public routes (no auth required). The login form, like every
	// state-changing request, is refused when sent from another site.
	r.Get("/login", ui.HandleLogin)
	r.With(ui.SameOriginMiddleware).Post("/login", ui.HandleLoginPost)

	// Every authenticated route refuses a state-changing request sent from
	// another site (SameOriginMiddleware) before anything else.

	// Worker management routes (admin required for destructive actions).
	r.Group(func(r chi.Router) {
		r.Use(ui.SameOriginMiddleware, ui.AuthMiddleware, ui.AdminMiddleware)
		r.Delete("/workers/{id}", ui.HandleWorkerDelete)
		r.Post("/workers/purge-offline", ui.HandleWorkerPurgeOffline)
	})

	// Protected routes (auth required). LiveRoleMiddleware gives every
	// handler the user's current role (an admin only while the user is
	// one), never the role recorded at login.
	r.Group(func(r chi.Router) {
		r.Use(ui.SameOriginMiddleware, ui.AuthMiddleware, ui.LiveRoleMiddleware)

		// Dashboard
		r.Get("/", ui.HandleDashboard)

		// Workers (view only, auth required)
		r.Get("/workers", ui.HandleWorkerList)
		r.Get("/logout", ui.HandleLogout)

		// Services the user may see (GroupAdmin.ListServices decides which).
		r.Get("/services", ui.HandleServices)

		// Active tasks the user may see (GroupAdmin.ListActiveTasks decides
		// which, by the services list's rule).
		r.Get("/tasks", ui.HandleTasks)
		// The former admin-only page: a redirect for every signed-in user.
		r.Get("/admin/tasks", ui.HandleAdminActiveTasks)

		// Workflows
		r.Route("/workflows", func(r chi.Router) {
			r.Get("/", ui.HandleWorkflowList)
			r.Get("/new", ui.HandleWorkflowCreate)
			r.Route("/{id}", func(r chi.Router) {
				r.Get("/", ui.HandleWorkflowDetail)
				r.Get("/edit", ui.HandleWorkflowEdit)
				// The service workflow rule needs the user's current role
				// (GroupAdmin.MayChangeWorkflow).
				r.Delete("/", ui.HandleWorkflowDelete)
			})
		})

		// Submissions
		r.Route("/submissions", func(r chi.Router) {
			r.Get("/", ui.HandleSubmissionList)
			r.Get("/new", ui.HandleSubmissionCreate)
			r.Post("/", ui.HandleSubmissionCreatePost)
			r.Get("/export", ui.HandleSubmissionExport)
			r.Route("/{id}", func(r chi.Router) {
				// The priority control is shown to a server admin now
				// (actorFromContext, the group's LiveRoleMiddleware), like
				// the change itself.
				r.Get("/", ui.HandleSubmissionDetail)
				r.Post("/priority", ui.HandleSubmissionPriority)
				r.Post("/cancel", ui.HandleSubmissionCancel)
				r.Delete("/", ui.HandleSubmissionDelete)
				r.Post("/resume", ui.HandleSubmissionResume)
				r.Post("/recompute-failed", ui.HandleRecomputeFailed)
				r.Get("/timing-panel", ui.HandleSubmissionTimingPanel)
				r.Route("/tasks/{tid}", func(r chi.Router) {
					r.Get("/logs", ui.HandleTaskLogs)
					r.Post("/recompute", ui.HandleTaskRecompute)
					r.Get("/children", ui.HandleSubmissionTaskChildren)
				})
			})
		})

		// Worker groups the user manages (server admins: all). Who may see
		// or change a group is decided by the group operations (GroupAdmin),
		// not here.
		r.Route("/worker-groups", func(r chi.Router) {
			r.Get("/", ui.HandleWorkerGroups)
			r.Route("/{group}", func(r chi.Router) {
				r.Get("/", ui.HandleWorkerGroup)
				r.Post("/users", ui.HandleWorkerGroupUserAdd)
				r.Post("/users/remove", ui.HandleWorkerGroupUserRemove)
				r.Post("/keys", ui.HandleWorkerGroupKeyCreate)
				r.Post("/keys/revoke", ui.HandleWorkerGroupKeyRevoke)
				r.Post("/workers/remove", ui.HandleWorkerGroupWorkerRemove)
			})
		})

		// Workspace
		r.Get("/workspace", ui.HandleWorkspace)
		r.Route("/api/workspace", func(r chi.Router) {
			r.Get("/ls", ui.HandleWorkspaceAPI)
			r.Post("/upload", ui.HandleWorkspaceUpload)
		})

		// Admin routes (admin now, by the REST API's rule: AdminMiddleware).
		r.Route("/admin", func(r chi.Router) {
			r.Use(ui.AdminMiddleware)
			r.Get("/", ui.HandleAdminStats)
			r.Get("/stats", ui.HandleAdminStats)
			r.Get("/health", ui.HandleAdminHealth)
			r.Get("/labels", ui.HandleAdminLabels)
			r.Post("/labels", ui.HandleAdminLabelCreate)
			r.Delete("/labels/{id}", ui.HandleAdminLabelDelete)

			// Worker fleet (full listing, unpaginated, admin-only).
			r.Get("/fleet", ui.HandleAdminFleet)
			// Queue pause controls of the fleet page.
			r.Post("/queue", ui.HandleAdminQueuePost)

			// Worker keys.
			r.Get("/worker-keys", ui.HandleAdminWorkerKeys)
			r.Post("/worker-keys", ui.HandleAdminWorkerKeyCreate)
			r.Delete("/worker-keys/{id}", ui.HandleAdminWorkerKeyRevoke)

			// Worker group access policy (rules, default_deny).
			r.Get("/worker-groups", ui.HandleAdminWorkerGroups)
			r.Post("/worker-groups", ui.HandleAdminWorkerGroupPut)
			r.Post("/worker-groups/delete", ui.HandleAdminWorkerGroupDelete)
			r.Post("/worker-groups/default-deny", ui.HandleAdminWorkerGroupsDefaultDeny)

			// Tool blessings (recorded, not yet enforced).
			r.Get("/tool-blessings", ui.HandleAdminToolBlessings)
			r.Post("/tool-blessings", ui.HandleAdminToolBlessingCreate)
			r.Post("/tool-blessings/inspect", ui.HandleAdminToolBlessingInspect)
			r.Post("/tool-blessings/{id}/images", ui.HandleAdminToolBlessingAddImage)
			r.Post("/tool-blessings/{id}/revoke", ui.HandleAdminToolBlessingRevoke)

			// Output verification / redelivery.
			r.Get("/outputs", ui.HandleAdminOutputs)
			r.Post("/outputs/verify", ui.HandleAdminOutputsVerify)
			r.Post("/outputs/redeliver", ui.HandleAdminOutputsRedeliver)
		})
	})
}

// StaticHandler returns an http.Handler that serves static files from the given directory.
// Responses carry Cache-Control: no-cache so browsers revalidate (Last-Modified)
// and pick up the assets that match the running server's templates.
func StaticHandler(dir string) http.Handler {
	fs := http.StripPrefix("/static/", http.FileServer(http.Dir(dir)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		fs.ServeHTTP(w, r)
	})
}
