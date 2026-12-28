package server

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/me/gowe/internal/bvbrc"
	"github.com/me/gowe/internal/config"
	"github.com/me/gowe/internal/executor"
	"github.com/me/gowe/internal/groupacl"
	"github.com/me/gowe/internal/metrics"
	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/internal/scheduler"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/internal/ui"
	"github.com/me/gowe/internal/validate"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// Server is the GoWe REST API server.
type Server struct {
	router                chi.Router
	logger                *slog.Logger
	config                config.ServerConfig
	startTime             time.Time
	parser                *parser.Parser
	validator             *parser.Validator
	store                 store.Store
	scheduler             scheduler.Scheduler
	registry              *executor.Registry           // optional; used by dry-run to check executor availability
	bvbrcCaller           bvbrc.RPCCaller              // optional; AppService caller, nil when no BV-BRC token
	workspaceURL          string                       // optional; BV-BRC Workspace endpoint for the UI (empty = production)
	uiUploadMaxSize       int64                        // optional; cap on UI workspace upload bodies (0 = ui default)
	testApps              []map[string]any             // optional; static app list for testing without BV-BRC
	ui                    *ui.UI                       // UI handler for web interface
	adminConfig           *AdminConfig                 // optional; admin role configuration
	anonConfig            *AnonymousConfig             // optional; anonymous access configuration
	workerKeyConfig       *WorkerKeyConfig             // optional; static worker keys (file/env)
	workerAuth            *WorkerKeyAuthenticator      // validates static + DB-backed worker keys
	tokenVerifier         *bvbrc.Verifier              // optional; verifies BV-BRC provider token signatures (nil = verification disabled)
	allowUnverifiedMGRAST bool                         // allow the unverified X-MG-RAST-Token path even when tokenVerifier is set
	authDenylist          *AuthDenylist                // optional; local username/token-id denylist checked after identity is established
	fileUploadConfig      *FileUploadConfig            // optional; file upload proxy configuration
	wsStager              *staging.WorkspaceStager     // optional; BV-BRC Workspace stager for admin output verification/re-delivery
	serverSideStaging     bool                         // true when the scheduler runs server-side ws:// pre/post-staging (--workspace-staging=server); see WithServerSideStaging
	metrics               *metrics.Registry            // optional; nil disables Prometheus instrumentation (every Registry method no-ops on nil)
	workflowNames         *workflowNameCache           // LRU backing workflowNameFor, the worker-report path's metric label lookup
	basePath              string                       // optional; mounts the UI/API under this path prefix behind a reverse proxy (see WithBasePath)
	secretsRetention      model.SecretsRetentionPolicy // default secrets_retention applied to a submission that doesn't specify one (see WithSecretsRetention); zero value is SecretsRetentionKeep
	inputValidation       validate.Mode                // --input-validation mode (#273); empty means warn (see validate.Mode.Effective)
	tokenBlessing         string                       // --token-blessing mode: "enforce" (default) or "dev" (see WithTokenBlessingMode)
	groupPolicy           *groupacl.Policy             // optional; live worker-group access policy (#261), reloaded by the admin API; nil allows every group

	// hostExecutorAllowed decides who may use a server host executor
	// (hostExecutorPolicy); built in New from adminConfig and anonConfig.
	hostExecutorAllowed func(string, model.ExecutorType) bool

	// groupPolicyMu serialises "store write + reload" of the worker-group
	// admin and manager handlers, and their reload + read on GET.
	groupPolicyMu sync.Mutex

	// redeliverSourceDirs is the allowlist of local directories the admin
	// re-delivery endpoint may read originals from; empty refuses file://
	// recovery entirely.
	redeliverSourceDirs []string
	// referenceDirs are the read-only reference directories
	// (--reference-dirs, WithReferenceDirs), handed to the scheduler.
	referenceDirs []string
	// redeliverLocks holds one entry per submission with a re-delivery in
	// flight (in-memory: a crash never leaves a stuck marker behind).
	redeliverLocks sync.Map
}

// Option configures optional Server dependencies.
type Option func(*Server)

// WithBVBRCCaller sets the BV-BRC RPC caller used by /apps endpoints.
func WithBVBRCCaller(caller bvbrc.RPCCaller) Option {
	return func(s *Server) {
		s.bvbrcCaller = caller
	}
}

// WithExecutorRegistry sets the executor registry for dry-run validation.
func WithExecutorRegistry(reg *executor.Registry) Option {
	return func(s *Server) {
		s.registry = reg
	}
}

// WithWorkspaceURL sets the BV-BRC Workspace service endpoint the web UI
// uses for browsing and uploads. Every UI workspace call runs under the
// logged-in user's own token; there is no server-side service-account
// caller. Empty selects production.
func WithWorkspaceURL(url string) Option {
	return func(s *Server) {
		s.workspaceURL = url
	}
}

// WithUIUploadMaxSize caps the request body of web UI workspace uploads, in
// bytes. Zero keeps the UI's default (1 GB).
func WithUIUploadMaxSize(n int64) Option {
	return func(s *Server) {
		s.uiUploadMaxSize = n
	}
}

// WithWorkspaceStager sets the BV-BRC Workspace stager used by the admin
// output verification and re-delivery endpoints. Without it those endpoints
// answer 503.
func WithWorkspaceStager(ws *staging.WorkspaceStager) Option {
	return func(s *Server) {
		s.wsStager = ws
	}
}

// WithServerSideStaging records whether the scheduler was configured for
// server-side workspace pre/post-staging (--workspace-staging=server), as
// distinct from wsStager being set (which also happens in passthrough mode,
// solely for the admin output verification/re-delivery endpoints). Used by
// handleRetrySubmission (#267) to decide whether a retry needs to reset the
// pre-stage markers and route back through PENDING instead of RUNNING.
func WithServerSideStaging(enabled bool) Option {
	return func(s *Server) {
		s.serverSideStaging = enabled
	}
}

// WithMetrics sets the Prometheus metrics registry. A nil Registry (the
// default when this option is never applied) leaves instrumentation
// disabled — every Registry method no-ops on a nil receiver, so handler code
// never checks for this.
func WithMetrics(m *metrics.Registry) Option {
	return func(s *Server) {
		s.metrics = m
	}
}

// WithRedeliverSourceDirs sets the directories the admin re-delivery endpoint
// may read local originals from (symlinks resolved, segment-aware prefix).
// Without it, re-delivery never opens a local file.
func WithRedeliverSourceDirs(dirs []string) Option {
	return func(s *Server) {
		s.redeliverSourceDirs = nil
		for _, d := range dirs {
			if d = strings.TrimSpace(d); d != "" {
				s.redeliverSourceDirs = append(s.redeliverSourceDirs, d)
			}
		}
	}
}

// WithTestApps injects a static app list for smoke-testing without BV-BRC connectivity.
func WithTestApps(apps []map[string]any) Option {
	return func(s *Server) {
		s.testApps = apps
	}
}

// WithAdminConfig sets the admin role configuration.
func WithAdminConfig(cfg *AdminConfig) Option {
	return func(s *Server) {
		s.adminConfig = cfg
	}
}

// WithGroupPolicy sets the worker-group access policy (#261): submissions
// that would use a group their submitter may not use are refused with 403
// (REST) or an error on the form (UI). The scheduler enforces the same policy
// at dispatch. The admin worker-groups endpoints write the store and reload
// this policy, so it must be the handle the scheduler holds too. nil (the
// default) allows every group and the admin endpoints answer 503.
func WithGroupPolicy(p *groupacl.Policy) Option {
	return func(s *Server) {
		s.groupPolicy = p
	}
}

// WithAnonymousConfig sets the anonymous access configuration.
func WithAnonymousConfig(cfg *AnonymousConfig) Option {
	return func(s *Server) {
		s.anonConfig = cfg
	}
}

// WithWorkerKeyConfig sets the worker key authentication configuration.
func WithWorkerKeyConfig(cfg *WorkerKeyConfig) Option {
	return func(s *Server) {
		s.workerKeyConfig = cfg
	}
}

// WithTokenVerifier enables cryptographic verification of BV-BRC provider
// token signatures against a pinned issuer allowlist. Passing nil (or
// omitting this option) disables verification and preserves the previous
// behavior of trusting the un= field as claimed.
func WithTokenVerifier(v *bvbrc.Verifier) Option {
	return func(s *Server) {
		s.tokenVerifier = v
	}
}

// WithAllowUnverifiedMGRAST permits the X-MG-RAST-Token header path — which
// establishes identity with no signature check — even when a token
// verifier is configured. Has no effect when no verifier is set (that path
// is already unverified in that case).
func WithAllowUnverifiedMGRAST(allow bool) Option {
	return func(s *Server) {
		s.allowUnverifiedMGRAST = allow
	}
}

// WithBasePath mounts the web UI and API under the given path prefix (e.g.
// "/gowe"), for deployment behind a path-preserving reverse proxy (nginx
// proxy_pass with no URI part, where the prefix arrives in the request
// path). The server answers BOTH at root paths (unchanged, for workers/CLI/
// existing API clients) and under the prefix; every URL, redirect, and
// session-cookie path the UI emits is rendered under the prefix. Empty (the
// default) is root-mounted only, byte-identical to pre-#250 behavior. The
// value must already be normalized (leading "/", no trailing "/", not just
// "/") — see cmd/server's normalizeBasePath.
func WithBasePath(p string) Option {
	return func(s *Server) {
		s.basePath = p
	}
}

// WithSecretsRetention sets the default secrets_retention policy applied to
// a submission whose create request leaves secrets_retention empty (see
// --secrets-retention / GOWE_SECRETS_RETENTION in cmd/server). Explicit
// per-submission values (including "keep", used by dev/demo tenants for
// reproducible debugging) always override this default.
func WithSecretsRetention(policy model.SecretsRetentionPolicy) Option {
	return func(s *Server) {
		s.secretsRetention = policy
	}
}

// WithInputValidation sets the server's --input-validation mode (#273):
// warn, enforce, or off (see validate.Mode). Not setting it (the zero value)
// means warn. Threaded into handleCreateSubmission (validate.SubmissionInputs)
// and the web UI's Config.InputValidation.
func WithInputValidation(mode validate.Mode) Option {
	return func(s *Server) {
		s.inputValidation = mode
	}
}

// WithAuthDenylist sets a local, immediate-effect denylist of usernames and
// provider token IDs. Requests from a denylisted user or token are
// rejected after identity is established, whether or not the token
// signature was verified.
func WithAuthDenylist(users, tokenIDs []string) Option {
	return func(s *Server) {
		s.authDenylist = NewAuthDenylist(users, tokenIDs)
	}
}

// New creates a new Server with all routes registered.
// sched may be nil if no scheduling is desired (e.g. in tests).
func New(cfg config.ServerConfig, st store.Store, sched scheduler.Scheduler, logger *slog.Logger, opts ...Option) *Server {
	s := &Server{
		router:        chi.NewRouter(),
		logger:        logger.With("component", "server"),
		config:        cfg,
		startTime:     time.Now(),
		parser:        parser.New(logger),
		validator:     parser.NewValidator(logger),
		store:         st,
		scheduler:     sched,
		workflowNames: newWorkflowNameCache(defaultWorkflowNameCacheSize),
	}
	for _, opt := range opts {
		opt(s)
	}

	// Build the worker-key authenticator from static config (file/env) plus the
	// DB-backed per-worker keys managed via the admin API.
	s.workerAuth = NewWorkerKeyAuthenticator(s.workerKeyConfig, st, s.logger)

	// Server host executors (local, container, apptainer, ...) are for
	// admins and, as --anonymous-executors allows, the anonymous user. The
	// scheduler gets the same decision here, from the same options, so its
	// authoritative dispatch and retry checks cannot be left unwired: a
	// scheduler that cannot take the decision stops start-up (New has no
	// error return; this is a programming error, not a runtime condition).
	s.hostExecutorAllowed = hostExecutorPolicy(s.adminConfig, s.anonConfig)
	if hs, ok := sched.(hostExecutorSetter); ok {
		hs.SetHostExecutorPolicy(s.hostExecutorAllowed)
	} else if sched != nil {
		panic(errScheduleWithoutHostExecutorPolicy)
	}

	// The scheduler applies loadContents to the files of a submitter who
	// may not use a server host executor only below the directories the
	// server writes or already serves (serverFileRoots). Without this
	// call it applies it to none of them.
	if ls, ok := sched.(serverFileRootsSetter); ok {
		ls.SetServerFileRoots(s.serverFileRoots())
	}
	// Reference directories are further read-only roots for every
	// submitter (not download directories).
	if rs, ok := sched.(referenceDirsSetter); ok {
		rs.SetReferenceDirs(s.referenceDirs)
	}

	// UI resume/recompute re-queue a FAILED task through the scheduler's
	// credential policy (scheduler.Loop.AttachRequeueCredentials). A
	// scheduler without it is reported once: a requeued task then gets no
	// credential again.
	requeueCreds, ok := sched.(ui.RequeueCredentials)
	if !ok && sched != nil {
		s.logger.Warn("the scheduler does not re-attach credentials on a UI resume/recompute (no AttachRequeueCredentials): requeued tasks run without the submitter's credential")
	}

	// Create UI handler. Session cookies are marked Secure when TLS is
	// terminated in-process, when the operator opts in explicitly, or (behind a
	// trusted proxy) per-request based on X-Forwarded-Proto.
	s.ui = ui.New(st, logger, ui.Config{
		InputValidation:     s.inputValidation,
		SecureCookies:       cfg.SecureCookies || cfg.TLSEnabled(),
		TrustForwardedProto: cfg.BehindProxy,
		BehindProxy:         cfg.BehindProxy,
		WorkspaceURL:        s.workspaceURL,
		UploadMaxSize:       s.uiUploadMaxSize,
		GrafanaURL:          cfg.GrafanaURL,
		BasePath:            s.basePath,
		TokenBlessingDev:    s.tokenBlessingMode() == tokenBlessingDev,
		GroupPolicy:         s.groupPolicy,
		GroupAdmin:          s, // the worker group pages use the REST routes' operations (group_admin.go)
		WorkerTimeout:       defaultWorkerTimeout,
		Credentials:         requeueCreds,
		HostExecutors:       s,
		SubmissionSecrets:   s, // the form's secrets are prepared as the REST route's (submission_secrets.go)
		AuthDenylist:        s.authDenylist,
	})
	if s.bvbrcCaller != nil {
		s.ui.WithBVBRCCaller(s.bvbrcCaller)
	}
	if s.adminConfig != nil {
		s.ui.WithAdminChecker(s.adminConfig)
	}
	s.ui.WithMetrics(s.metrics)

	s.routes()
	return s
}

// StartScheduler begins the scheduling loop in a background goroutine.
func (s *Server) StartScheduler(ctx context.Context) {
	if s.scheduler == nil {
		return
	}
	go func() {
		if err := s.scheduler.Start(ctx); err != nil && err != context.Canceled {
			s.logger.Error("scheduler stopped", "error", err)
		}
	}()
}

// defaultWorkerTimeout is the duration after which a worker with no heartbeat
// is marked offline. Workers heartbeat every 5s, so 30s = 6 missed beats.
const defaultWorkerTimeout = 30 * time.Second

// workerRemovalSilence is how long a worker must have sent no heartbeat
// before the removal routes remove it (model.WorkerRemovalSilence: 3 x
// defaultWorkerTimeout). The UI applies the same rule to the timeout it is
// given (ui.Config.WorkerTimeout).
var workerRemovalSilence = model.WorkerRemovalSilence(defaultWorkerTimeout)

// StartWorkerReaper runs a background loop that marks workers as offline
// when their heartbeat times out, and requeues their running tasks.
func (s *Server) StartWorkerReaper(ctx context.Context) {
	go s.reapWorkers(ctx, 10*time.Second, defaultWorkerTimeout)
}

// reapWorkers is the reaper loop: a pass every interval over the workers
// silent for timeout. It reaps nothing during the first timeout after its
// start, nor for one timeout after a failed pass (the database was away, so
// heartbeats could not be stored either): the workers' silence is then the
// server's own, and they must get the time to heartbeat and to report the
// tasks that ended meanwhile before those are requeued.
func (s *Server) reapWorkers(ctx context.Context, interval, timeout time.Duration) {
	graceStart := time.Now()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if time.Since(graceStart) < timeout {
				continue
			}
			// One transaction: on failure nothing is marked offline,
			// so a later tick retries.
			reaped, stranded, err := s.store.ReapStaleWorkers(ctx, timeout)
			if err != nil {
				s.logger.Error("worker reaper: reap stale workers", "error", err)
				graceStart = time.Now()
				// Ticks count from here: else the last tick of the grace
				// comes just too early and it lasts one interval longer.
				ticker.Reset(interval)
				continue
			}
			for _, rw := range reaped {
				w := rw.Worker
				s.logger.Warn("worker marked offline (heartbeat timeout)",
					"id", w.ID, "name", w.Name, "last_seen", w.LastSeen)
				if rw.Requeued > 0 {
					s.logger.Info("requeued tasks from offline worker", "worker_id", w.ID, "count", rw.Requeued)
				}
			}
			if stranded > 0 {
				s.logger.Warn("requeued tasks stranded on offline workers", "count", stranded)
			}
		}
	}
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.router.ServeHTTP(w, r)
}

// Handler returns the http.Handler for this server. When WithBasePath is
// set, the returned handler answers both at root paths (unchanged) and
// under the configured prefix — see withBasePath.
func (s *Server) Handler() http.Handler {
	if s.basePath == "" {
		return s.router
	}
	return withBasePath(s.basePath, s.router)
}

// withBasePath wraps next so it is dual-mounted: requests are served both at
// root paths exactly as before, and under the "base" prefix by stripping the
// prefix and re-routing through the same handler. The prefix is stripped
// only on a real path-segment boundary — for base "/a/b", "/a/b" and
// "/a/b/..." are stripped, but "/a/bfoo" is left untouched (and falls
// through to next unmodified, which 404s exactly like any other unmatched
// root path). "GET <base>" (no trailing slash) redirects to "<base>/"
// rather than 404ing, matching the usual trailing-slash-canonicalization
// pattern for a mount point.
func withBasePath(base string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path

		if p == base {
			http.Redirect(w, r, base+"/", http.StatusMovedPermanently)
			return
		}

		if p == base+"/" || strings.HasPrefix(p, base+"/") {
			stripped := strings.TrimPrefix(p, base)
			if stripped == "" {
				stripped = "/"
			}
			r2 := r.Clone(r.Context())
			r2.URL.Path = stripped
			r2.URL.RawPath = ""
			next.ServeHTTP(w, r2)
			return
		}

		// Not under the prefix (or only a lookalike, e.g. "/a/bfoo" against
		// base "/a/b"): serve unchanged at the root path.
		next.ServeHTTP(w, r)
	})
}

func (s *Server) routes() {
	r := s.router

	// Global middleware. peerAddrMiddleware keeps the connection's address
	// before RealIP replaces it with client-supplied header values.
	r.Use(peerAddrMiddleware)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(requestIDMiddleware)
	r.Use(loggingMiddleware(s.logger))

	// Static files (JS, CSS, images)
	r.Handle("/static/*", ui.StaticHandler("ui/assets"))

	// UI routes (HTML)
	s.ui.RegisterRoutes(r)

	// API routes (JSON)
	r.Route("/api/v1", func(r chi.Router) {
		// Opt-in CORS (--cors-origins). Off by default: a token-issuing API
		// must not become browser-reachable by accident. Mounted first in
		// this scope so a preflight OPTIONS request from a listed origin is
		// answered before it ever reaches worker/user auth middleware below.
		if len(s.config.CORSOrigins) > 0 {
			r.Use(corsMiddleware(s.config.CORSOrigins))
		}

		// Public endpoints (no auth required)
		r.Get("/", s.handleDiscovery)
		r.Get("/health", s.handleHealth)

		// Worker endpoints (separate auth model using X-Worker-Key)
		r.Route("/workers", func(r chi.Router) {
			r.Use(workerAuthMiddleware(s.workerAuth, s.logger))
			r.Get("/", s.handleListWorkers)
			r.Post("/", s.handleRegisterWorker)
			r.Route("/{id}", func(r chi.Router) {
				r.Put("/heartbeat", s.handleWorkerHeartbeat)
				r.Get("/work", s.handleWorkerCheckout)
				r.Get("/services", s.handleWorkerServices)
				r.Delete("/", s.handleDeregisterWorker)
				r.Route("/tasks/{tid}", func(r chi.Router) {
					r.Put("/status", s.handleWorkerTaskStatus)
					r.Put("/complete", s.handleWorkerTaskComplete)
				})
			})
		})

		// Protected endpoints (user auth required)
		r.Group(func(r chi.Router) {
			r.Use(apiAuthMiddleware(s.store, s.adminConfig, s.anonConfig, s.logger, s.tokenVerifier, s.allowUnverifiedMGRAST, s.authDenylist))

			// Workflows
			r.Route("/workflows", func(r chi.Router) {
				r.Get("/", s.handleListWorkflows)
				r.Post("/", s.handleCreateWorkflow)
				r.Route("/{id}", func(r chi.Router) {
					r.Get("/", s.handleGetWorkflow)
					r.Get("/inputs", s.handleGetWorkflowInputs)
					r.Get("/outputs", s.handleGetWorkflowOutputs)
					r.Put("/", s.handleUpdateWorkflow)
					r.Patch("/labels", s.handlePatchWorkflowLabels)
					r.Delete("/", s.handleDeleteWorkflow)
					r.Post("/validate", s.handleValidateWorkflow)
				})
			})

			// Submissions
			r.Route("/submissions", func(r chi.Router) {
				r.Get("/", s.handleListSubmissions)
				r.Post("/", s.handleCreateSubmission)
				r.Route("/{id}", func(r chi.Router) {
					r.Get("/", s.handleGetSubmission)
					r.Get("/timing", s.handleSubmissionTiming)
					r.Put("/cancel", s.handleCancelSubmission)
					r.Delete("/", s.handleDeleteSubmission)
					r.Put("/retry", s.handleRetrySubmission)
					r.Delete("/secrets", s.handleDeleteSubmissionSecrets)
					// Tasks nested under submissions
					r.Route("/tasks", func(r chi.Router) {
						r.Get("/", s.handleListTasks)
						r.Route("/{tid}", func(r chi.Router) {
							r.Get("/", s.handleGetTask)
							r.Get("/logs", s.handleGetTaskLogs)
							r.Get("/attempts", s.handleListTaskAttempts)
							// Admins and the task's group managers only (checked in the handler).
							r.Post("/force-release", s.handleForceReleaseService)
						})
					})
				})
			})

			// Fleet roster: slim, read-only worker status for any signed-in user
			// (no worker key required). Distinct from GET /workers, which sits
			// behind workerAuthMiddleware and returns the full record.
			r.Get("/fleet", s.handleFleetRoster)
			// Per-host view (#323): same auth and hostname policy as /fleet.
			r.Get("/hosts", s.handleListHosts)
			// Services (gowe:Service tasks) the caller may see: own
			// submissions, managed groups, all for admins (ListServices).
			r.Get("/services", s.handleListServices)
			// Active tasks the caller may see, by the same rule
			// (ListActiveTasks).
			r.Get("/tasks/active", s.handleListVisibleActiveTasks)

			// Apps (BV-BRC proxy)
			r.Route("/apps", func(r chi.Router) {
				r.Get("/", s.handleListApps)
				r.Route("/{appID}", func(r chi.Router) {
					r.Get("/", s.handleGetApp)
					r.Get("/cwl-tool", s.handleGetAppCWLTool)
				})
			})

			// Workspace (BV-BRC proxy)
			r.Get("/workspace", s.handleListWorkspace)

			// File upload/download proxy
			r.Post("/files", s.handleUploadFile)
			r.Get("/files/download", s.handleDownloadFile)

			// SSE endpoints for real-time updates
			r.Route("/sse", func(r chi.Router) {
				r.Get("/submissions/{id}", s.handleSSESubmission)
			})

			// Label vocabulary (read-only for authenticated users)
			r.Get("/labels", s.handleListLabelVocabulary)

			// Worker group managers (and server admins): users and
			// group-only worker keys of the groups they manage. The
			// right is checked per route (handler_worker_group_managers.go).
			r.Route("/worker-groups", s.managedWorkerGroupRoutes)

			// Admin endpoints (require admin role)
			r.Route("/admin", func(r chi.Router) {
				r.Use(requireAdmin(s.logger))
				r.Get("/tasks/active", s.handleListActiveTasks)
				r.Put("/tasks/{tid}/priority", s.handleSetTaskPriority)
				// Queue pause (#458): server, group, worker, submissions.
				r.Get("/queue", s.handleGetQueue)
				r.Put("/queue", s.handleSetQueue)
				r.Route("/submissions/{id}", func(r chi.Router) {
					r.Put("/priority", s.handleSetSubmissionPriority)
					r.Post("/verify-outputs", s.handleAdminVerifyOutputs)
					r.Post("/redeliver", s.handleAdminRedeliverOutputs)
				})
				r.Get("/users", s.handleListUsers)
				r.Route("/users/{username}", func(r chi.Router) {
					r.Put("/role", s.handleSetUserRole)
				})
				r.Route("/worker-keys", func(r chi.Router) {
					r.Get("/", s.handleListWorkerKeys)
					r.Post("/", s.handleCreateWorkerKey)
					r.Route("/{id}", func(r chi.Router) {
						r.Patch("/", s.handleUpdateWorkerKey)
						r.Delete("/", s.handleRevokeWorkerKey)
					})
				})
				// Service tokens: identities of programs ("<name>@service.gowe").
				r.Route("/service-tokens", func(r chi.Router) {
					r.Get("/", s.handleListServiceTokens)
					r.Post("/", s.handleCreateServiceToken)
					r.Delete("/{id}", s.handleRevokeServiceToken)
				})
				r.Delete("/workers/{id}", s.handleAdminRemoveWorker)
				r.Route("/tool-blessings", s.toolBlessingRoutes)
				s.workerGroupRoutes(r)
				r.Route("/labels", func(r chi.Router) {
					r.Get("/", s.handleListLabelVocabulary)
					r.Post("/", s.handleCreateLabelVocabulary)
					r.Delete("/{id}", s.handleDeleteLabelVocabulary)
				})
			})
		})
	})
}
