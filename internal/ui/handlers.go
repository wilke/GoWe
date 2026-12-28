package ui

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/me/gowe/internal/bvbrc"
	"github.com/me/gowe/internal/cancelseq"
	"github.com/me/gowe/internal/groupacl"
	"github.com/me/gowe/internal/loadcontents"
	"github.com/me/gowe/internal/metrics"
	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/internal/queuepause"
	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/internal/timing"
	"github.com/me/gowe/internal/tokencheck"
	"github.com/me/gowe/internal/validate"
	bvbrcpkg "github.com/me/gowe/pkg/bvbrc"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// AdminChecker determines whether a username has admin privileges.
type AdminChecker interface {
	IsAdmin(username string) bool
}

// UI handles the web user interface.
type UI struct {
	store        store.Store
	sessions     *SessionManager
	logger       *slog.Logger
	bvbrcCaller  bvbrc.RPCCaller // AppService caller
	adminChecker AdminChecker    // Admin role checker (nil = no admins)
	startTime    time.Time

	// metrics is nil unless the server was started with --metrics-addr;
	// every Registry method no-ops on a nil receiver, so handler code never
	// checks for this.
	metrics *metrics.Registry

	// workspaceURL is the BV-BRC Workspace JSON-RPC endpoint. Every
	// workspace operation builds a per-request client against it with the
	// session's token; see workspaceClient.
	workspaceURL string
	// uploadMaxSize caps the request body of a workspace upload.
	uploadMaxSize int64

	// Session cookie hardening.
	secureCookies       bool // Always set the Secure attribute on session cookies
	trustForwardedProto bool // Honor X-Forwarded-Proto when deciding the Secure attribute
	// behindProxy lets SameOriginMiddleware accept an Origin matching the
	// first X-Forwarded-Host value (Config.BehindProxy).
	behindProxy bool

	// grafanaURL is rendered as a nav link (target _blank) when non-empty.
	grafanaURL string
	// apiBaseURL overrides the base URL used for the admin outputs
	// loopback calls (see admin_outputs.go). Empty (the production default)
	// derives it per-request from the connection's local address; tests set
	// this to an httptest.Server URL instead.
	apiBaseURL string

	// basePath mounts the UI under this path prefix (e.g. "/gowe") behind a
	// reverse proxy. Empty (the default) is root-mounted, byte-identical to
	// pre-#250 behavior. Already normalized by the caller (leading "/", no
	// trailing "/", never just "/") — see cmd/server's normalizeBasePath.
	// Every URL, redirect, and session-cookie path the UI emits goes
	// through href (or the "base" template func) so it lands under this
	// prefix when set.
	basePath string

	// inputValidation is the server's --input-validation mode (#273),
	// copied from Config.InputValidation. Read through Effective() (never
	// the zero value directly) so an unset mode means warn.
	inputValidation  validate.Mode
	tokenBlessingDev bool             // --token-blessing=dev banner
	groupPolicy      *groupacl.Policy // worker-group access (#261); nil allows every group
	// groups runs the worker group operations of the worker group pages
	// (nil: the pages answer 503).
	groups GroupAdmin
	// workerTimeout is the server reaper's heartbeat timeout; a worker may be
	// deleted once it has sent no heartbeat for removalSilence (3 x this).
	workerTimeout time.Duration
	// credentials re-attaches a task's credentials before resume/recompute
	// re-queue it (nil: re-queued without, as before).
	credentials RequeueCredentials
	// hostExecutors decides who may use a server host executor (nil:
	// everyone, as before).
	hostExecutors HostExecutors
	// secrets prepares the secrets of a new submission (nil: a workflow
	// with declared secret inputs is refused).
	secrets SubmissionSecrets
	// denylist refuses denylisted users and tokens at login and on every
	// authenticated request (nil: none).
	denylist AuthDenylist
	// authenticate exchanges a username and password for a provider token
	// (authenticateBVBRC; tests replace it).
	authenticate func(ctx context.Context, username, password string) (string, error)
}

// SubmissionSecrets prepares the secrets of a new submission as the REST
// submission route does: the values of the workflow's declared secret inputs
// (cwltool:Secrets) are moved out of the inputs into the encrypted secrets
// store, a placeholder left in their place, and the server's default
// retention applied. Implemented once by *server.Server, which the REST
// route uses too.
type SubmissionSecrets interface {
	// PrepareSecrets validates supplied and retention (empty: the server
	// default), moves every declared secret input present in inputs into
	// the secrets (inputs is changed in place) and returns them. A refusal
	// is a validation error.
	PrepareSecrets(wf *model.Workflow, inputs map[string]any, supplied map[string]string, retention string) (*PreparedSecrets, *model.APIError)
}

// PreparedSecrets is the answer of SubmissionSecrets.PrepareSecrets: what a
// new submission stores as Secrets, SecretNames and SecretsRetention.
type PreparedSecrets struct {
	Secrets   map[string]string
	Names     []string
	Retention string
}

// AuthDenylist is the server's local denylist of usernames and provider
// token ids (--auth-denylist), which the REST API checks on every request.
// Implemented by *server.AuthDenylist (a nil one denies nothing).
type AuthDenylist interface {
	Denied(username, tokenID string) bool
}

// HostExecutors is the server host executor policy (only admins, and the
// anonymous user as --anonymous-executors allows, may run steps on the
// server host). Implemented by *server.Server.
type HostExecutors interface {
	// CheckHostExecutors refuses a workflow with a step that would use a
	// server host executor username may not use.
	CheckHostExecutors(username string, wf *model.Workflow) error
	// HostExecutorAllowed reports whether username may use executor t.
	HostExecutorAllowed(username string, t model.ExecutorType) bool
}

// RequeueCredentials re-runs the scheduler's credential policy on a FAILED
// task before the UI puts it back in the queue (resume, recompute): its
// credential and secrets were scrubbed when it failed, and the policy may
// refuse it now (an expired token, a revoked blessing). Implemented by
// scheduler.Loop.AttachRequeueCredentials.
type RequeueCredentials interface {
	AttachRequeueCredentials(ctx context.Context, task *model.Task, sub *model.Submission) error
}

// Config holds UI configuration.
type Config struct {
	// InputValidation is the server's --input-validation mode (#273): how the
	// submission form treats input values that do not match their declared CWL
	// types. The zero value means warn.
	InputValidation validate.Mode
	// SecureCookies forces the Secure attribute on session cookies for every
	// request. Set this when TLS is terminated in-process, or by a trusted
	// upstream proxy that always speaks HTTPS to clients.
	SecureCookies bool
	// TrustForwardedProto enables honoring the X-Forwarded-Proto header to
	// decide the Secure attribute per-request. Enable only when the server sits
	// behind a trusted reverse proxy that sets this header, since a client can
	// otherwise spoof it.
	TrustForwardedProto bool
	// BehindProxy is set when the server runs with --behind-proxy: the
	// cross-site check of state-changing UI requests (SameOriginMiddleware)
	// then also accepts an Origin whose host equals the first value of
	// X-Forwarded-Host, which a trusted proxy sets to the host the browser
	// used.
	BehindProxy bool
	// WorkspaceURL is the BV-BRC Workspace service endpoint used by the
	// workspace browser, the file picker and uploads. Empty selects
	// production.
	WorkspaceURL string
	// UploadMaxSize is the largest workspace upload request body accepted,
	// in bytes. Zero selects DefaultUploadMaxSize.
	UploadMaxSize int64
	// GrafanaURL is an external link to a Grafana instance, rendered in the
	// nav/header when non-empty (target _blank). Empty hides the link.
	GrafanaURL string
	// TokenBlessingDev shows a loud banner on every page: the server runs with
	// --token-blessing=dev, so tools that request the user's token get it
	// without an administrator blessing.
	TokenBlessingDev bool
	// GroupPolicy is the worker-group access policy (#261): the submission
	// form refuses a submission using a group the user may not use. nil
	// allows every group.
	GroupPolicy *groupacl.Policy
	// GroupAdmin runs the operations of the worker group pages
	// (/admin/worker-groups, /worker-groups): the server passes itself, so
	// the pages and the REST API share one implementation, authorization
	// included. nil makes those pages answer 503.
	GroupAdmin GroupAdmin
	// BasePath mounts the UI under this path prefix behind a reverse proxy.
	// Empty (the default) is root-mounted, byte-identical to pre-#250
	// behavior. Must already be normalized — see cmd/server's
	// normalizeBasePath (leading "/", no trailing "/", never just "/").
	BasePath string
	// WorkerTimeout is the server reaper's heartbeat timeout: a worker is
	// deleted only when it is offline and has sent no heartbeat for
	// model.WorkerRemovalSilence(WorkerTimeout) (3 x this). Zero selects
	// DefaultWorkerTimeout.
	WorkerTimeout time.Duration
	// Credentials re-attaches a FAILED task's credentials before resume and
	// recompute re-queue it (the server passes its scheduler). nil: tasks are
	// re-queued without credentials.
	Credentials RequeueCredentials
	// HostExecutors refuses submissions and re-queues that would run a step
	// on a server host executor the user may not use (the server passes
	// itself). nil allows every executor.
	HostExecutors HostExecutors
	// SubmissionSecrets prepares the secrets of a submission made with the
	// form, as the REST API does (the server passes itself). nil refuses a
	// workflow that declares secret inputs.
	SubmissionSecrets SubmissionSecrets
	// AuthDenylist refuses a denylisted user or token at login and ends an
	// existing session of one on its next request (the server passes its
	// --auth-denylist). nil denies nothing.
	AuthDenylist AuthDenylist
}

// DefaultUploadMaxSize is the workspace upload cap when none is configured.
const DefaultUploadMaxSize int64 = 1 << 30

// DefaultWorkerTimeout is Config.WorkerTimeout when none is configured; the
// server passes its reaper timeout, which is the same value.
const DefaultWorkerTimeout = 30 * time.Second

// New creates a new UI handler.
func New(st store.Store, logger *slog.Logger, cfg Config) *UI {
	workspaceURL := cfg.WorkspaceURL
	if workspaceURL == "" {
		workspaceURL = bvbrcpkg.DefaultWorkspaceURL
	}
	uploadMaxSize := cfg.UploadMaxSize
	if uploadMaxSize <= 0 {
		uploadMaxSize = DefaultUploadMaxSize
	}
	workerTimeout := cfg.WorkerTimeout
	if workerTimeout <= 0 {
		workerTimeout = DefaultWorkerTimeout
	}
	u := &UI{
		store:               st,
		sessions:            NewSessionManager(st),
		logger:              logger.With("component", "ui"),
		startTime:           time.Now(),
		secureCookies:       cfg.SecureCookies,
		trustForwardedProto: cfg.TrustForwardedProto,
		behindProxy:         cfg.BehindProxy,
		workspaceURL:        workspaceURL,
		uploadMaxSize:       uploadMaxSize,
		grafanaURL:          cfg.GrafanaURL,
		basePath:            cfg.BasePath,
		inputValidation:     cfg.InputValidation,
		tokenBlessingDev:    cfg.TokenBlessingDev,
		groupPolicy:         cfg.GroupPolicy,
		groups:              cfg.GroupAdmin,
		workerTimeout:       workerTimeout,
		credentials:         cfg.Credentials,
		hostExecutors:       cfg.HostExecutors,
		secrets:             cfg.SubmissionSecrets,
		denylist:            cfg.AuthDenylist,
	}
	u.authenticate = u.authenticateBVBRC
	return u
}

// href prepends the configured base path (empty when unset) to a
// root-absolute path, e.g. href("/login") -> "/gowe/login" when mounted
// under "/gowe", or "/login" unchanged when unset. Every redirect and
// cookie path the UI emits goes through this (or the equivalent "base"
// template func for HTML emitted from the template constants) so it lands
// under the prefix when one is configured.
func (ui *UI) href(p string) string {
	return ui.basePath + p
}

// resolveSecureCookie decides whether a session cookie should carry the Secure
// attribute for the given request. A cookie is marked Secure when any of the
// following hold:
//   - forceSecure is set (native TLS, or an operator opting in explicitly);
//   - the request reached the server over an in-process TLS connection;
//   - trustForwardedProto is enabled and the upstream proxy reports the
//     original client scheme as HTTPS via X-Forwarded-Proto.
func resolveSecureCookie(r *http.Request, forceSecure, trustForwardedProto bool) bool {
	if forceSecure {
		return true
	}
	if r.TLS != nil {
		return true
	}
	if trustForwardedProto && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		return true
	}
	return false
}

// secureCookie reports whether the session cookie for this request should be
// marked Secure, based on the server's configuration and the request scheme.
func (ui *UI) secureCookie(r *http.Request) bool {
	return resolveSecureCookie(r, ui.secureCookies, ui.trustForwardedProto)
}

// WithBVBRCCaller sets the BV-BRC RPC caller for AppService operations.
func (ui *UI) WithBVBRCCaller(caller bvbrc.RPCCaller) {
	ui.bvbrcCaller = caller
}

// WithAdminChecker sets the admin role checker.
func (ui *UI) WithAdminChecker(checker AdminChecker) {
	ui.adminChecker = checker
}

// WithMetrics sets the Prometheus metrics registry (nil is valid and leaves
// instrumentation disabled).
func (ui *UI) WithMetrics(m *metrics.Registry) {
	ui.metrics = m
}

// HandleLogin renders the login page.
func (ui *UI) HandleLogin(w http.ResponseWriter, r *http.Request) {
	// If already logged in, redirect to dashboard.
	if sess, _ := ui.sessionFromRequest(r); sess != nil {
		http.Redirect(w, r, ui.href("/"), http.StatusSeeOther)
		return
	}

	data := map[string]any{
		"Title": "Login - GoWe",
		"Error": r.URL.Query().Get("error"),
	}
	ui.render(w, "login", data)
}

// HandleLoginPost processes the login form.
func (ui *UI) HandleLoginPost(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, ui.href("/login?error=Invalid+request"), http.StatusSeeOther)
		return
	}

	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")

	if username == "" || password == "" {
		http.Redirect(w, r, ui.href("/login?error=Username+and+password+required"), http.StatusSeeOther)
		return
	}

	// The service realm is reserved for GoWe service tokens: refuse it
	// before the password is sent anywhere.
	if model.IsServiceUsername(username) {
		ui.logger.Warn("login refused: username in the reserved service realm", "username", username)
		http.Redirect(w, r, ui.href("/login?error=Invalid+credentials"), http.StatusSeeOther)
		return
	}

	// Authenticate with BV-BRC.
	token, err := ui.authenticate(r.Context(), username, password)
	if err != nil {
		ui.logger.Warn("login failed", "username", username, "error", err)
		http.Redirect(w, r, ui.href("/login?error=Invalid+credentials"), http.StatusSeeOther)
		return
	}

	// Parse token to get expiry and canonical username.
	tokenInfo := bvbrc.ParseToken(token)

	// Use token username (e.g., "awilke@bvbrc") for session - this is needed for workspace paths.
	sessionUsername := tokenInfo.Username
	if sessionUsername == "" {
		sessionUsername = username // Fallback to form input if token parsing fails
	}
	if model.IsServiceUsername(sessionUsername) {
		ui.logger.Warn("login refused: token username in the reserved service realm", "username", sessionUsername)
		http.Redirect(w, r, ui.href("/login?error=Invalid+credentials"), http.StatusSeeOther)
		return
	}
	// The auth denylist, as the REST API applies it.
	if ui.denylist != nil && ui.denylist.Denied(sessionUsername, tokenInfo.TokenID) {
		ui.logger.Warn("login refused: user or token on the auth denylist", "username", sessionUsername)
		http.Redirect(w, r, ui.href("/login?error=Invalid+credentials"), http.StatusSeeOther)
		return
	}

	// Determine role (admin list can be configured via env or config).
	role := model.RoleUser
	if ui.isAdminUser(sessionUsername) {
		role = model.RoleAdmin
	}

	// Create session.
	sess, err := ui.sessions.CreateSession(r.Context(), sessionUsername, sessionUsername, string(role), token, tokenInfo.Expiry)
	if err != nil {
		ui.logger.Error("create session failed", "error", err)
		http.Redirect(w, r, ui.href("/login?error=Session+creation+failed"), http.StatusSeeOther)
		return
	}

	// Set session cookie.
	SetSessionCookie(w, sess, ui.secureCookie(r), ui.basePath)

	ui.logger.Info("user logged in", "username", username, "session", sessionLogID(sess.ID))
	http.Redirect(w, r, ui.href("/"), http.StatusSeeOther)
}

// HandleLogout clears the session and redirects to login.
func (ui *UI) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if sess, _ := ui.sessions.GetSessionFromRequest(r); sess != nil {
		if err := ui.sessions.DeleteSession(r.Context(), sess.ID); err != nil {
			slog.Error("logout: failed to delete session", "session_id", sessionLogID(sess.ID), "error", err)
		}
		ui.logger.Info("user logged out", "username", sess.Username, "session", sessionLogID(sess.ID))
	}
	ClearSessionCookie(w, ui.basePath)
	http.Redirect(w, r, ui.href("/login"), http.StatusSeeOther)
}

// HandleDashboard renders the main dashboard.
func (ui *UI) HandleDashboard(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())

	// Get workflow count and recent workflows.
	workflows, workflowCount, err := ui.store.ListWorkflows(r.Context(), model.ListOptions{Limit: 5})
	if err != nil {
		slog.Error("dashboard: failed to list workflows", "error", err)
	}

	// Submissions and counts: the user's own; a server admin's: everyone's
	// (the submissions list's rule).
	owner := ""
	if sess != nil && !sess.IsAdmin() {
		owner = sess.Username
	}

	// Get recent submissions (top-level only; scatter children would flood the list).
	submissions, _, err := ui.store.ListSubmissions(r.Context(), model.ListOptions{Limit: 5, ExcludeChildren: true, SubmittedBy: owner})
	if err != nil {
		slog.Error("dashboard: failed to list submissions", "error", err)
	}

	// Count submissions by state for the last 24 hours.
	// Note: the counts include child submissions.
	since24h := time.Now().UTC().Add(-24 * time.Hour)
	stats24h, err := ui.store.CountSubmissionsByState(r.Context(), since24h, owner)
	if err != nil {
		slog.Error("dashboard: failed to count submissions by state (24h)", "error", err)
	}

	// Count currently running (all time — running is a live state).
	allStats, err := ui.store.CountSubmissionsByState(r.Context(), time.Time{}, owner)
	if err != nil {
		slog.Error("dashboard: failed to count submissions by state (all-time)", "error", err)
	}

	data := map[string]any{
		"Title":             "Dashboard - GoWe",
		"Session":           sess,
		"WorkflowCount":     workflowCount,
		"RecentWorkflows":   workflows,
		"RecentSubmissions": submissions,
		"Stats": map[string]int{
			"Running":   allStats["RUNNING"],
			"Completed": stats24h["COMPLETED"],
			"Failed":    stats24h["FAILED"],
		},
		"Uptime": time.Since(ui.startTime).Round(time.Second).String(),
	}
	ui.render(w, "dashboard", data)
}

// --- Workflow Handlers ---

// HandleWorkflowList renders the workflow list page.
func (ui *UI) HandleWorkflowList(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())
	opts := ui.parseListOptions(r)

	// Workflow-specific filters (search is already parsed by parseListOptions).
	opts.Class = r.URL.Query().Get("class")
	if labels := r.URL.Query()["label"]; len(labels) > 0 {
		opts.Labels = labels
	}

	workflows, total, err := ui.store.ListWorkflows(r.Context(), opts)
	if err != nil {
		ui.renderError(w, "Failed to load workflows", err)
		return
	}

	// Fetch CV for label filter pills.
	vocab, err := ui.store.ListLabelVocabulary(r.Context())
	if err != nil {
		slog.Error("failed to load label vocabulary", "error", err)
	}

	// Build active label filter set for highlighting.
	activeLabelSet := make(map[string]bool)
	for _, l := range opts.Labels {
		activeLabelSet[l] = true
	}

	// Base filter params (without sort) for column header links.
	filterBase := filterQuery(
		"search", opts.Search,
		"class", opts.Class,
	)
	for _, l := range opts.Labels {
		filterBase += filterQuery("label", l)
	}
	// Full filter params (with sort) for pagination links.
	filterParams := filterBase + filterQuery(
		"sort", opts.SortBy,
		"dir", opts.SortDir,
	)

	data := map[string]any{
		"Title":        "Workflows - GoWe",
		"Session":      sess,
		"Workflows":    workflows,
		"Pagination":   ui.buildPagination(opts, total, len(workflows), filterParams, []int{10, 20, 50, 100}),
		"SearchQuery":  opts.Search,
		"ClassFilter":  opts.Class,
		"LabelFilters": opts.Labels,
		"ActiveLabels": activeLabelSet,
		"LabelVocab":   vocab,
		"SortBy":       opts.SortBy,
		"SortDir":      opts.SortDir,
		"FilterBase":   filterBase,
	}
	ui.render(w, "workflows/list", data)
}

// HandleWorkflowDetail renders a single workflow.
func (ui *UI) HandleWorkflowDetail(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())
	id := ui.pathParam(r, "id")

	wf, err := ui.store.GetWorkflow(r.Context(), id)
	if err != nil {
		ui.renderError(w, "Failed to load workflow", err)
		return
	}
	if wf == nil {
		ui.renderNotFound(w, "Workflow not found")
		return
	}

	data := map[string]any{
		"Title":    wf.Name + " - GoWe",
		"Session":  sess,
		"Workflow": wf,
	}
	ui.render(w, "workflows/detail", data)
}

// HandleWorkflowCreate renders the workflow creation form.
func (ui *UI) HandleWorkflowCreate(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())

	data := map[string]any{
		"Title":   "Create Workflow - GoWe",
		"Session": sess,
		"Error":   r.URL.Query().Get("error"),
	}
	ui.render(w, "workflows/create", data)
}

// HandleWorkflowEdit renders the workflow edit form.
func (ui *UI) HandleWorkflowEdit(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())
	id := ui.pathParam(r, "id")

	wf, err := ui.store.GetWorkflow(r.Context(), id)
	if err != nil {
		ui.renderError(w, "Failed to load workflow", err)
		return
	}
	if wf == nil {
		ui.renderNotFound(w, "Workflow not found")
		return
	}

	// The edit form exposes the raw CWL and leads to a mutation; restrict it to
	// the owner or an admin, matching handleUpdateWorkflow's save-side check.
	// (Legacy workflows with no recorded owner remain editable.)
	if sess != nil && !sess.IsAdmin() && wf.CreatedBy != "" && wf.CreatedBy != sess.Username {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	data := map[string]any{
		"Title":    "Edit " + wf.Name + " - GoWe",
		"Session":  sess,
		"Workflow": wf,
	}
	ui.render(w, "workflows/edit", data)
}

// HandleWorkflowDelete deletes a workflow (HTMX). A service workflow
// (gowe:Service) is deleted only by a server admin or a manager of its worker
// group, decided by the server (GroupAdmin.MayChangeWorkflow, the rule of the
// REST routes); without a GroupAdmin it is refused. The route runs under
// LiveRoleMiddleware, so a server admin is one now.
func (ui *UI) HandleWorkflowDelete(w http.ResponseWriter, r *http.Request) {
	id := ui.pathParam(r, "id")

	wf, err := ui.store.GetWorkflow(r.Context(), id)
	if err != nil {
		w.Header().Set("HX-Reswap", "none")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	// Only the owner or an admin deletes a workflow, as on the REST route
	// (legacy workflows with no recorded owner stay deletable).
	if sess := SessionFromContext(r.Context()); wf != nil && sess != nil && !sess.IsAdmin() &&
		wf.CreatedBy != "" && wf.CreatedBy != sess.Username {
		w.Header().Set("HX-Reswap", "none")
		http.Error(w, "you can only delete workflows you created", http.StatusForbidden)
		return
	}
	if wf != nil {
		var refusal error
		if ui.groups != nil {
			refusal = ui.groups.MayChangeWorkflow(r.Context(), requestGroupActor(r), wf)
		} else if _, isService, _ := model.ValidateServiceWorkflow(wf); isService {
			refusal = &GroupError{Kind: GroupErrUnavailable, Message: "deleting a service workflow (gowe:Service) is not available on this server"}
		}
		if refusal != nil {
			ge := AsGroupError(refusal)
			w.Header().Set("HX-Reswap", "none")
			http.Error(w, ge.Message, ge.HTTPStatus())
			return
		}
	}

	if err := ui.store.DeleteWorkflow(r.Context(), id); err != nil {
		w.Header().Set("HX-Reswap", "none")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// Return empty response for HTMX to remove the element.
	w.WriteHeader(http.StatusOK)
}

// --- Submission Handlers ---

// HandleSubmissionList renders the submission list page.
func (ui *UI) HandleSubmissionList(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())

	// Non-admin users only see their own submissions.
	opts := ui.parseListOptions(r)
	if sess != nil && !sess.IsAdmin() {
		opts.SubmittedBy = sess.Username
	}
	// Hide child submissions (scatter/sub-workflow fan-out) from the list view.
	opts.ExcludeChildren = true

	// View mode: "cards" (default) or "table".
	viewMode := r.URL.Query().Get("view")
	if viewMode != "table" {
		viewMode = "cards"
	}
	// Default page sizes: 9 for cards (3x3 grid), 20 for table.
	if r.URL.Query().Get("limit") == "" {
		if viewMode == "table" {
			opts.Limit = 20
		} else {
			opts.Limit = 9
		}
	}

	// Parse date filters
	dateStart := r.URL.Query().Get("date_start")
	dateEnd := r.URL.Query().Get("date_end")
	if dateStart != "" {
		opts.DateStart = dateStart
	}
	if dateEnd != "" {
		opts.DateEnd = dateEnd
	}

	submissions, total, err := ui.store.ListSubmissions(r.Context(), opts)
	if err != nil {
		ui.renderError(w, "Failed to load submissions", err)
		return
	}

	// Calculate queue position for pending submissions
	queuePosition := 1

	// Get task summaries and tasks for each submission.
	for _, sub := range submissions {
		tasks, err := ui.store.ListTasksBySubmission(r.Context(), sub.ID)
		if err != nil {
			slog.Error("submission list: failed to list tasks", "submission_id", sub.ID, "error", err)
		}
		taskList := make([]model.Task, len(tasks))
		for i, t := range tasks {
			taskList[i] = *t
		}
		// The list template renders only each task's StepID and State (no
		// runtime hints, no JSON): no scrub is needed here, unlike the
		// detail page (scrubTasksForView).
		sub.Tasks = taskList
		sub.TaskSummary = model.ComputeTaskSummary(taskList)

		// Set queue position for pending submissions
		if sub.State == model.SubmissionStatePending {
			sub.QueuePosition = queuePosition
			queuePosition++
		}
	}

	// Page sizes depend on view mode.
	pageSizes := []int{10, 20, 50, 100}
	if viewMode == "cards" {
		pageSizes = []int{9, 18, 36}
	}

	// Base filter params (without sort) for column header links.
	filterBase := filterQuery(
		"state", opts.State,
		"search", opts.Search,
		"date_start", dateStart,
		"date_end", dateEnd,
		"view", viewMode,
	)
	// Full filter params (with sort) for pagination links.
	filterParams := filterBase + filterQuery(
		"sort", opts.SortBy,
		"dir", opts.SortDir,
	)

	data := map[string]any{
		"Title":       "Submissions - GoWe",
		"Session":     sess,
		"Submissions": submissions,
		"Pagination":  ui.buildPagination(opts, total, len(submissions), filterParams, pageSizes),
		"StateFilter": opts.State,
		"SearchQuery": opts.Search,
		"DateStart":   dateStart,
		"DateEnd":     dateEnd,
		"ViewMode":    viewMode,
		"SortBy":      opts.SortBy,
		"SortDir":     opts.SortDir,
		"FilterBase":  filterBase,
	}
	ui.render(w, "submissions/list", data)
}

// scrubTasksForView returns tasks with every credential removed from their
// runtime hints (RuntimeHints.ScrubSecrets on a copy: the submitter's token,
// the storage credential and its host, delivered secrets; and the per-task
// HTTP headers, which may carry one), safe to render into a page (the detail
// page embeds the tasks as JSON for the DAG view). tasks and the hints they
// point to are left untouched.
func scrubTasksForView(tasks []model.Task) []model.Task {
	out := make([]model.Task, len(tasks))
	for i := range tasks {
		out[i] = tasks[i]
		if h := tasks[i].RuntimeHints; h != nil {
			cp := *h
			if h.StagerOverrides != nil {
				so := *h.StagerOverrides
				so.HTTPHeaders = nil
				cp.StagerOverrides = &so
			}
			cp.ScrubSecrets()
			out[i].RuntimeHints = &cp
		}
	}
	return out
}

// HandleSubmissionDetail renders a single submission with its tasks.
func (ui *UI) HandleSubmissionDetail(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())
	id := ui.pathParam(r, "id")

	sub, err := ui.store.GetSubmission(r.Context(), id)
	if err != nil {
		ui.renderError(w, "Failed to load submission", err)
		return
	}
	if sub == nil {
		ui.renderNotFound(w, "Submission not found")
		return
	}
	// The page embeds the tasks (DAG view): never their credentials.
	sub.Tasks = scrubTasksForView(sub.Tasks)

	// Ownership check: non-admin users can only view their own submissions.
	if sess != nil && !sess.IsAdmin() && sub.SubmittedBy != sess.Username {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	// Compute task summary
	sub.TaskSummary = model.ComputeTaskSummary(sub.Tasks)

	// Calculate queue position if pending. Child submissions (scatter items)
	// are excluded from the pending list this searches, so a position would
	// never match — skip them; their scheduling is driven by the parent.
	if sub.State == model.SubmissionStatePending && sub.ParentTaskID == "" {
		pendingSubs, _, err := ui.store.ListSubmissions(r.Context(), model.ListOptions{
			State:           "PENDING",
			Limit:           1000,
			ExcludeChildren: true, // queue position counts top-level submissions only
		})
		if err != nil {
			slog.Error("submission detail: failed to list pending submissions for queue position", "error", err)
		}
		for i, ps := range pendingSubs {
			if ps.ID == sub.ID {
				sub.QueuePosition = i + 1
				break
			}
		}
	}

	// Load workflow for DAG visualization
	var workflow *model.Workflow
	if sub.WorkflowID != "" {
		workflow, err = ui.store.GetWorkflow(r.Context(), sub.WorkflowID)
		if err != nil {
			slog.Error("submission detail: failed to load workflow for DAG", "workflow_id", sub.WorkflowID, "error", err)
		}
	}

	// #225: sub-workflow proxy tasks (executor_type "subworkflow") get a
	// recursive descendant task count so the Tasks panel can show "N total,
	// +M in sub-workflows" and each proxy row its own branch's count, without
	// eagerly fetching every descendant row (only proxy nodes are walked).
	descendants := ui.buildSubworkflowDescendants(r.Context(), sub.Tasks)

	// #226: the timing panel is backed by the exact same computation as
	// GET /api/v1/submissions/{id}/timing (internal/timing.BuildReport),
	// scoped to this submission's own tasks; the "include sub-workflows"
	// toggle re-fetches via HandleSubmissionTimingPanel.
	timingReport, err := timing.BuildReport(r.Context(), ui.store, ui.logger, sub, time.Now().UTC(), false, map[string]bool{}, 0)
	if err != nil {
		slog.Error("submission detail: failed to build timing report", "submission_id", sub.ID, "error", err)
		timingReport = nil
	}

	// Warning surfaces a non-blocking input-validation notice (#273,
	// validate.ModeWarn) carried through the post-create redirect. The
	// redirect only carries a boolean ?validation=warn flag (never the
	// message text - a raw ?warning=<text> param would let anyone render
	// arbitrary text on the page, #273 review); when present, the warning
	// is recomputed here, server-side, from the stored submission's own
	// inputs and the workflow's own CWL/secret list, so it can only ever
	// show what the validator itself would emit.
	var warning string
	if r.URL.Query().Get("validation") == "warn" && workflow != nil {
		inputs := sub.SubmittedInputs
		if inputs == nil {
			inputs = sub.Inputs
		}
		if fieldErrs, verr := validate.SubmissionInputs([]byte(workflow.RawCWL), workflow.SecretInputs, inputs, validate.Options{}); verr == nil && len(fieldErrs) > 0 {
			warning = formatFieldErrors(fieldErrs)
		}
	}

	data := map[string]any{
		"Title":                      fmt.Sprintf("Submission %s - GoWe", sub.ID),
		"Session":                    sess,
		"Submission":                 sub,
		"Workflow":                   workflow,
		"SubworkflowDescendants":     descendants,
		"SubworkflowDescendantTotal": subworkflowDescendantTotal(descendants),
		"Timing":                     timingReport,
		"TimingBars":                 buildTimingBars(timingReport),
		"Warning":                    warning,
		"Now":                        time.Now().UTC(), // service status lines are judged stale against it
		// The priority control: server admins now, top-level submissions.
		"CanSetPriority": ui.groups != nil && requestGroupActor(r).IsAdmin && sub.ParentTaskID == "",
	}
	ui.render(w, "submissions/detail", data)
}

// HandleSubmissionPriority sets the queue priority of a top-level
// submission (GroupAdmin.SetSubmissionPriority decides: server admins only)
// and redirects (303) to its page.
// POST /submissions/{id}/priority
func (ui *UI) HandleSubmissionPriority(w http.ResponseWriter, r *http.Request) {
	if !ui.requireGroupAdmin(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	id := ui.pathParam(r, "id")
	priority, err := strconv.Atoi(strings.TrimSpace(r.FormValue("priority")))
	if err != nil {
		ui.renderGroupError(w, r, &GroupError{Kind: GroupErrInvalid, Message: "priority must be an integer"})
		return
	}
	if _, err := ui.groups.SetSubmissionPriority(r.Context(), requestGroupActor(r), id, priority); err != nil {
		ui.renderGroupError(w, r, err)
		return
	}
	http.Redirect(w, r, ui.href("/submissions/"+url.PathEscape(id)), http.StatusSeeOther)
}

// HandleSubmissionCreate renders the submission creation form.
func (ui *UI) HandleSubmissionCreate(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())

	// Load available workflows.
	workflows, _, err := ui.store.ListWorkflows(r.Context(), model.ListOptions{Limit: 100})
	if err != nil {
		slog.Error("submission create: failed to list workflows", "error", err)
	}

	// Pre-select workflow if ID provided.
	workflowID := r.URL.Query().Get("workflow_id")
	var selectedWorkflow *model.Workflow
	if workflowID != "" {
		selectedWorkflow, err = ui.store.GetWorkflow(r.Context(), workflowID)
		if err != nil {
			slog.Error("submission create: failed to get selected workflow", "workflow_id", workflowID, "error", err)
		}
	}

	// Build workspace path for file picker.
	// Workspace is available if user has a session with a token (even if no global workspace caller).
	workspacePath := ""
	hasWorkspace := false
	if sess != nil && sess.Username != "" && sess.Token != "" {
		workspacePath = "/" + sess.Username + "/home"
		hasWorkspace = true
	}

	// Fetch worker groups for admin users (dropdown), non-admins type freely.
	isAdmin := sess != nil && sess.IsAdmin()
	var workerGroups []string
	if isAdmin {
		workerGroups, err = ui.store.ListWorkerGroups(r.Context())
		if err != nil {
			slog.Error("submission create: failed to list worker groups", "error", err)
		}
	}

	data := map[string]any{
		"Title":            "Submit Workflow - GoWe",
		"Session":          sess,
		"Workflows":        workflows,
		"SelectedWorkflow": selectedWorkflow,
		"WorkspacePath":    workspacePath,
		"HasWorkspace":     hasWorkspace,
		"WorkerGroups":     workerGroups,
		"IsAdmin":          isAdmin,
		"Error":            r.URL.Query().Get("error"),
	}
	ui.render(w, "submissions/create", data)
}

// HandleSubmissionCreatePost processes the submission creation form.
func (ui *UI) HandleSubmissionCreatePost(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, ui.href("/submissions/new?error=Invalid+request"), http.StatusSeeOther)
		return
	}

	workflowID := r.FormValue("workflow_id")
	if workflowID == "" {
		http.Redirect(w, r, ui.href("/submissions/new?error=Workflow+is+required"), http.StatusSeeOther)
		return
	}

	wf, err := ui.store.GetWorkflow(r.Context(), workflowID)
	if err != nil || wf == nil {
		http.Redirect(w, r, ui.href("/submissions/new?error=Workflow+not+found"), http.StatusSeeOther)
		return
	}

	// Submissions stopped by an administrator (same check as the REST API).
	if apiErr := queuepause.CheckSubmissions(r.Context(), ui.store); apiErr != nil {
		msg := apiErr.Message
		if apiErr.Code != model.ErrUnavailable {
			ui.logger.Error("submission refused: queue pause not read", "error", msg)
			msg = "internal error; try again later"
		}
		http.Redirect(w, r, ui.href("/submissions/new?workflow_id="+url.QueryEscape(workflowID)+"&error="+url.QueryEscape(string(apiErr.Code)+": "+msg)), http.StatusSeeOther)
		return
	}

	// Collect inputs from form fields named inputs[key], building proper CWL
	// values (File/Directory objects, typed arrays, long/int/float/double/
	// boolean) per the input's declared type BEFORE validation and storage
	// (#273) — see convertFormInput.
	inputs := make(map[string]any)
	for _, inp := range wf.Inputs {
		val := r.FormValue("inputs[" + inp.ID + "]")
		if val == "" {
			if inp.Default != nil {
				inputs[inp.ID] = inp.Default
			}
			continue
		}
		inputs[inp.ID] = convertFormInput(val, inp.Type)
	}

	// Validate inputs against the workflow's declared CWL types (#273),
	// unless the server has input validation switched off entirely. A parse
	// failure of the stored CWL is logged and never blocks the submission —
	// it means "could not validate", not "rejected". enforce re-renders the
	// creation form with a visible error instead of creating anything; warn
	// creates the submission as usual and carries a non-blocking notice
	// through to the resulting page.
	var validationWarning string
	mode := ui.inputValidation.Effective()
	if mode != validate.ModeOff {
		fieldErrs, verr := validate.SubmissionInputs([]byte(wf.RawCWL), wf.SecretInputs, inputs, validate.Options{})
		if verr != nil {
			ui.logger.Error("submission input validation: parse failed, skipping", "workflow_id", wf.ID, "error", verr)
		} else if len(fieldErrs) > 0 {
			msg := formatFieldErrors(fieldErrs)
			if mode == validate.ModeEnforce {
				http.Redirect(w, r, ui.href("/submissions/new?workflow_id="+workflowID+"&error="+url.QueryEscape(msg)), http.StatusSeeOther)
				return
			}
			validationWarning = msg
			// Mirror the server's warn-mode accounting (handler_submissions.go):
			// one gowe_input_validation_failures_total observation per distinct
			// input, plus a structured log line naming only the fields, never
			// values.
			fields := make([]string, 0, len(fieldErrs))
			seen := make(map[string]bool, len(fieldErrs))
			for _, fe := range fieldErrs {
				fields = append(fields, fe.Field)
				if !seen[fe.Field] {
					seen[fe.Field] = true
					ui.metrics.IncInputValidationFailure(wf.Name, fe.Field, string(mode))
				}
			}
			ui.logger.Warn("submission accepted with input validation warnings",
				"workflow_id", wf.ID, "workflow", wf.Name, "fields", fields)
		}
	}

	// Parse optional labels JSON.
	labels := map[string]string{}
	if labelsStr := r.FormValue("labels"); labelsStr != "" {
		_ = json.Unmarshal([]byte(labelsStr), &labels)
	}

	// Set worker group label if provided (mirrors CLI --group behavior).
	if workerGroup := strings.TrimSpace(r.FormValue("worker_group")); workerGroup != "" {
		labels["worker_group"] = workerGroup
	}

	// Worker-group access fast-fail (#261, same check as the REST API): the
	// scheduler would otherwise fail the step at dispatch.
	username := ""
	if sess != nil {
		username = sess.Username
	}
	if err := ui.groupPolicy.Check(username, groupacl.SubmissionGroups(labels, wf.Steps)); err != nil {
		ui.logger.Warn("submission refused: worker group not allowed", "user", username, "workflow_id", wf.ID, "error", err)
		http.Redirect(w, r, ui.href("/submissions/new?workflow_id="+url.QueryEscape(workflowID)+"&error="+url.QueryEscape(string(model.ErrForbidden)+": "+err.Error())), http.StatusSeeOther)
		return
	}

	// Server host executor fast-fail (same check as the REST API): the
	// scheduler would otherwise fail the step at dispatch.
	if ui.hostExecutors != nil {
		if err := ui.hostExecutors.CheckHostExecutors(username, wf); err != nil {
			ui.logger.Warn("submission refused: server host executor not allowed", "user", username, "workflow_id", wf.ID)
			http.Redirect(w, r, ui.href("/submissions/new?workflow_id="+url.QueryEscape(workflowID)+"&error="+url.QueryEscape(string(model.ErrForbidden)+": "+err.Error())), http.StatusSeeOther)
			return
		}
	}

	// Provider-token policy fast-fail (same check as the REST API): a step
	// whose tool requests the user's token must be admin-blessed. Without
	// this the user would only see a pre-dispatch task failure.
	tokenChecker := &tokencheck.Checker{Parser: parser.New(ui.logger), Store: ui.store, Logger: ui.logger, Dev: ui.tokenBlessingDev}
	tokenErr, tokenWarnings := tokenChecker.Check(r.Context(), wf, inputs, labels, sess != nil && sess.Token != "")
	if tokenErr != nil {
		http.Redirect(w, r, ui.href("/submissions/new?workflow_id="+url.QueryEscape(workflowID)+"&error="+url.QueryEscape(string(tokenErr.Code)+": "+tokenErr.Message)), http.StatusSeeOther)
		return
	}
	for _, tw := range tokenWarnings {
		ui.logger.Warn("DEV MODE: submission accepted with an unblessed token-requesting tool", "workflow", wf.Name, "detail", tw.Message)
	}

	// Declared secret inputs (cwltool:Secrets) go to the encrypted secrets
	// store, a placeholder in their place, as the REST API does.
	var prepared *PreparedSecrets
	if ui.secrets != nil {
		var apiErr *model.APIError
		if prepared, apiErr = ui.secrets.PrepareSecrets(wf, inputs, nil, ""); apiErr != nil {
			http.Redirect(w, r, ui.href("/submissions/new?workflow_id="+url.QueryEscape(workflowID)+"&error="+url.QueryEscape(string(apiErr.Code)+": "+apiErr.Message)), http.StatusSeeOther)
			return
		}
	} else if len(wf.SecretInputs) > 0 {
		http.Redirect(w, r, ui.href("/submissions/new?workflow_id="+url.QueryEscape(workflowID)+"&error="+url.QueryEscape(string(model.ErrValidation)+": this workflow declares secret inputs; submit it through the API")), http.StatusSeeOther)
		return
	}

	now := time.Now().UTC()
	sub := &model.Submission{
		ID:           "sub_" + uuid.New().String(),
		WorkflowID:   wf.ID,
		WorkflowName: wf.Name,
		State:        model.SubmissionStatePending,
		Inputs:       loadcontents.StripUnavailableMap(inputs), // a mark is never taken from a client
		Outputs:      map[string]any{},
		Labels:       labels,
		CreatedAt:    now,
	}
	if prepared != nil {
		sub.Secrets = prepared.Secrets
		sub.SecretNames = prepared.Names
		sub.SecretsRetention = prepared.Retention
	}
	if sess != nil {
		sub.SubmittedBy = sess.Username
		sub.UserToken = sess.Token
		if !sess.TokenExp.IsZero() {
			sub.TokenExpiry = sess.TokenExp
		}
		sub.AuthProvider = "bvbrc"
	}

	// Output destination from form (optional), checked like the REST API's:
	// its form, and a shock:// destination only with the submitter's own
	// provider token.
	if dest := r.FormValue("output_destination"); dest != "" {
		if err := staging.ValidateOutputDestination(dest); err != nil {
			http.Redirect(w, r, ui.href("/submissions/new?workflow_id="+url.QueryEscape(workflowID)+"&error="+url.QueryEscape(string(model.ErrValidation)+": "+err.Error())), http.StatusSeeOther)
			return
		}
		hasToken := sess != nil && sess.Token != ""
		service := sess != nil && model.IsServiceUsername(sess.Username)
		// The web UI has no storage_token (service identities cannot log in).
		if err := staging.CheckShockDestinationCaller(dest, hasToken, service, false); err != nil {
			http.Redirect(w, r, ui.href("/submissions/new?workflow_id="+url.QueryEscape(workflowID)+"&error="+url.QueryEscape(string(model.ErrForbidden)+": "+err.Error())), http.StatusSeeOther)
			return
		}
		sub.OutputDestination = dest
	}
	// A service identity's service workflow never stages through Shock, as
	// in the REST API (service identities cannot log in: defence in depth).
	if apiErr := tokencheck.ServiceShockStaging(wf, inputs, sub.OutputDestination, model.IsServiceUsername(sub.SubmittedBy)); apiErr != nil {
		http.Redirect(w, r, ui.href("/submissions/new?workflow_id="+url.QueryEscape(workflowID)+"&error="+url.QueryEscape(string(apiErr.Code)+": "+apiErr.Message)), http.StatusSeeOther)
		return
	}
	// The UI never carries a storage token: a service identity's service
	// with a Shock image or fetch dataset is refused.
	if apiErr := tokencheck.ServiceShockImage(wf, false, model.IsServiceUsername(sub.SubmittedBy)); apiErr != nil {
		http.Redirect(w, r, ui.href("/submissions/new?workflow_id="+url.QueryEscape(workflowID)+"&error="+url.QueryEscape(string(apiErr.Code)+": "+apiErr.Message)), http.StatusSeeOther)
		return
	}

	if err := ui.store.CreateSubmission(r.Context(), sub); err != nil {
		ui.logger.Error("create submission failed", "error", err)
		http.Redirect(w, r, ui.href("/submissions/new?workflow_id="+workflowID+"&error=Failed+to+create+submission"), http.StatusSeeOther)
		return
	}

	// Create StepInstances for each workflow step (3-level state architecture).
	// CreatedAt is staggered by one nanosecond per step so that reading the
	// steps ORDER BY created_at keeps the workflow order on PostgreSQL too.
	stepInstances := make([]*model.StepInstance, 0, len(wf.Steps))
	for i, step := range wf.Steps {
		stepInstances = append(stepInstances, &model.StepInstance{
			ID:           "si_" + uuid.New().String(),
			SubmissionID: sub.ID,
			StepID:       step.ID,
			State:        model.StepStateWaiting,
			Outputs:      map[string]any{},
			CreatedAt:    now.Add(time.Duration(i) * time.Nanosecond),
		})
	}
	if err := ui.store.BatchCreateStepInstances(r.Context(), stepInstances); err != nil {
		ui.logger.Error("batch create step instances failed", "error", err, "submission_id", sub.ID)
		// Submission with zero steps is an orphan the scheduler can't progress — treat as hard failure.
		http.Redirect(w, r, ui.href("/submissions/new?workflow_id="+workflowID+"&error=Failed+to+initialize+submission"), http.StatusSeeOther)
		return
	}

	ui.logger.Info("submission created via UI", "id", sub.ID, "workflow", wf.Name, "user", sub.SubmittedBy)
	dest := "/submissions/" + sub.ID
	if validationWarning != "" {
		// A boolean flag, never the message itself: the detail page below
		// recomputes the warning server-side from the stored submission and
		// workflow rather than rendering arbitrary text reflected off the
		// query string (#273 review - a `?warning=<attacker text>` param
		// would otherwise be rendered verbatim on the detail page).
		dest += "?validation=warn"
	}
	http.Redirect(w, r, ui.href(dest), http.StatusSeeOther)
}

// HandleSubmissionCancel cancels a running submission (HTMX).
//
// This runs the same cancel sequence as the API handler (internal/server),
// shared via internal/cancelseq: cancel non-terminal steps/tasks, fan out
// synchronously to sub-workflow child submissions, and observe metrics.
// Before internal/cancelseq existed, this handler finalized the submission
// directly and did none of that — a UI-initiated cancel left tasks running
// and workers never learned about it (issue #185).
func (ui *UI) HandleSubmissionCancel(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())
	id := ui.pathParam(r, "id")

	sub, err := ui.store.GetSubmission(r.Context(), id)
	if err != nil || sub == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Ownership check: non-admin users can only cancel their own submissions.
	if sess != nil && !sess.IsAdmin() && sub.SubmittedBy != sess.Username {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	if sub.State.IsTerminal() {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	sub.State = model.SubmissionStateCancelled
	now := time.Now().UTC()
	sub.CompletedAt = &now

	if _, err := cancelseq.Run(r.Context(), ui.store, ui.metrics, ui.logger, sub, now); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// Redirect to refresh the page.
	w.Header().Set("HX-Redirect", ui.href("/submissions/"+id))
	w.WriteHeader(http.StatusOK)
}

// HandleSubmissionDelete deletes a submission and all its tasks/steps (HTMX).
func (ui *UI) HandleSubmissionDelete(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())
	id := ui.pathParam(r, "id")

	sub, err := ui.store.GetSubmission(r.Context(), id)
	if err != nil || sub == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Deletion is permanent and cascading; require an authenticated session so an
	// unauthenticated/anonymous caller cannot delete submissions. Non-admins may
	// delete only their own.
	if sess == nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if !sess.IsAdmin() && sub.SubmittedBy != sess.Username {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	// A running service holds its worker's GPUs until the worker reports it
	// stopped: refuse here before anything is changed. The store's delete
	// refuses too, for a service checked out after this check; the cancel
	// below has then already been applied, so it is completed rather than
	// left half done (see DeleteSubmission's refusal below).
	if running, err := ui.store.HasRunningService(r.Context(), id); err != nil {
		ui.logger.Error("delete submission: check running services", "submission_id", id, "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	} else if running {
		http.Error(w, store.ErrSubmissionHasRunningService.Error(), http.StatusConflict)
		return
	}

	// The server staging directories go with a top-level submission and
	// its descendants (read before the delete removes the proxy tasks); a
	// child's may hold outputs of its ancestors and stay.
	var treeIDs []string
	if sub.ParentTaskID == "" {
		if treeIDs, err = store.SubmissionTreeIDs(r.Context(), ui.store, id); err != nil {
			ui.logger.Warn("delete submission: list child submissions", "submission_id", id, "error", err)
			treeIDs = []string{id}
		}
	}

	// Cancel any in-flight work before deleting rows so workers see the
	// cancellation on their next poll rather than reporting to a missing task.
	now := time.Now().UTC()
	ui.store.CancelNonTerminalSteps(r.Context(), id, now)
	ui.store.CancelNonTerminalTasks(r.Context(), id, now)
	// Scrub task-embedded secrets before the delete: if DeleteSubmission
	// fails part-way, no task row is left holding a secret copy (#260).
	if _, err := ui.store.ScrubTaskSecretsForSubmission(r.Context(), id); err != nil {
		ui.logger.Warn("scrub task secrets before delete", "submission_id", id, "error", err)
	}

	if err := ui.store.DeleteSubmission(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrSubmissionHasRunningService) {
			// A service was checked out after the check above, and the
			// cancel above has already skipped the other steps and tasks
			// and asked the service to stop: complete the cancel (the
			// submission becomes CANCELLED, descendants are handled), then
			// refuse the delete.
			sub.State = model.SubmissionStateCancelled
			sub.CompletedAt = &now
			if _, err := cancelseq.Run(r.Context(), ui.store, ui.metrics, ui.logger, sub, now); err != nil {
				ui.logger.Error("delete refused: cancel submission", "submission_id", id, "error", err)
			}
			// The cancel applies only to a submission still active: say what
			// the submission really is now (another writer may have ended it
			// first), not what the cancel meant it to be.
			after, err := ui.store.GetSubmission(r.Context(), id)
			if err != nil {
				ui.logger.Error("delete refused: re-read submission", "submission_id", id, "error", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if after == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			http.Error(w, store.DeleteRefusedMessage(after.State), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	if len(treeIDs) > 0 {
		if err := serverfs.RemoveSubmissionDirs(treeIDs...); err != nil {
			ui.logger.Warn("delete submission: remove staging directories", "submission_id", id, "error", err)
		}
	}

	// Redirect to the submission list after deletion.
	w.Header().Set("HX-Redirect", ui.href("/submissions"))
	w.WriteHeader(http.StatusOK)
}

// HandleTaskLogs renders task logs (stdout/stderr).
func (ui *UI) HandleTaskLogs(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())
	subID := ui.pathParam(r, "id")
	taskID := ui.pathParam(r, "tid")

	// The submission must exist (a lookup error is never a skipped check)
	// and be the caller's; the task must belong to it.
	sub, subErr := ui.store.GetSubmission(r.Context(), subID)
	if subErr != nil {
		ui.logger.Error("task logs: failed to load submission", "submission_id", subID, "error", subErr)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	if sub == nil {
		ui.renderNotFound(w, "Submission not found")
		return
	}
	if sess != nil && !sess.IsAdmin() && sub.SubmittedBy != sess.Username {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	task, err := ui.store.GetTask(r.Context(), taskID)
	if err != nil || task == nil || task.SubmissionID != subID {
		ui.renderNotFound(w, "Task not found")
		return
	}

	attempts, err := ui.store.ListTaskAttempts(r.Context(), task.ID)
	if err != nil {
		ui.logger.Warn("list task attempts", "task_id", task.ID, "error", err)
		attempts = nil
	}

	data := map[string]any{
		"Title":        fmt.Sprintf("Task Logs %s - GoWe", task.ID),
		"Session":      sess,
		"Task":         task,
		"SubmissionID": subID,
		"Attempts":     taskAttemptViews(attempts),
	}
	ui.render(w, "submissions/task_logs", data)
}

// taskAttemptView is an earlier attempt of a task as the task logs page
// shows it: a one-line summary and the attempt's output.
type taskAttemptView struct {
	Summary string
	Stdout  string
	Stderr  string
}

// attemptReasonLabels are the human labels of the attempt reasons.
var attemptReasonLabels = map[string]string{
	model.AttemptReasonRetry:         "failed, retried",
	model.AttemptReasonReset:         "failed, re-queued by a user",
	model.AttemptReasonWorkerOffline: "worker stopped responding",
	model.AttemptReasonWorkerRemoved: "worker was removed",
	model.AttemptReasonRequeued:      "re-queued",
}

// taskAttemptViews builds the views of attempts, in their order. The summary
// is "Attempt K: <reason>, exit <code or ->, worker <WorkerLabel>,
// <started> to <ended>"; html/template escapes every field.
func taskAttemptViews(attempts []model.TaskAttempt) []taskAttemptView {
	out := make([]taskAttemptView, 0, len(attempts))
	for _, a := range attempts {
		reason, ok := attemptReasonLabels[a.Reason]
		if !ok {
			reason = a.Reason
		}
		exit := "-"
		if a.ExitCode != nil {
			exit = strconv.Itoa(*a.ExitCode)
		}
		out = append(out, taskAttemptView{
			Summary: fmt.Sprintf("Attempt %d: %s, exit %s, worker %s, %s to %s",
				a.Attempt, reason, exit, a.WorkerLabel(), attemptTime(a.StartedAt), attemptTime(a.CompletedAt)),
			Stdout: a.Stdout,
			Stderr: a.Stderr,
		})
	}
	return out
}

// attemptTime formats an attempt's start or end like the formatTimePtr
// template function ("-" when unknown).
func attemptTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return t.Format("2006-01-02 15:04:05")
}

// HandleSubmissionExport exports submissions as CSV.
func (ui *UI) HandleSubmissionExport(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())
	opts := ui.parseListOptions(r)
	opts.Limit = 10000 // Export up to 10k records
	// Export is deliberately global: it includes child submissions (scatter
	// items), unlike the list view, so exported data is complete.

	// Non-admin users only export their own submissions.
	if sess != nil && !sess.IsAdmin() {
		opts.SubmittedBy = sess.Username
	}

	// Parse date filters
	if dateStart := r.URL.Query().Get("date_start"); dateStart != "" {
		opts.DateStart = dateStart
	}
	if dateEnd := r.URL.Query().Get("date_end"); dateEnd != "" {
		opts.DateEnd = dateEnd
	}

	submissions, _, err := ui.store.ListSubmissions(r.Context(), opts)
	if err != nil {
		http.Error(w, "Failed to load submissions", http.StatusInternalServerError)
		return
	}

	// Set CSV headers
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=submissions_%s.csv", time.Now().Format("20060102_150405")))

	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"ID", "Workflow ID", "Workflow Name", "State", "Submitted By", "Created At", "Completed At", "Total Tasks", "Completed Tasks", "Failed Tasks"})

	// Write data rows
	for _, sub := range submissions {
		tasks, err := ui.store.ListTasksBySubmission(r.Context(), sub.ID)
		if err != nil {
			slog.Error("submission export: failed to list tasks", "submission_id", sub.ID, "error", err)
		}
		taskList := make([]model.Task, len(tasks))
		for i, t := range tasks {
			taskList[i] = *t
		}
		summary := model.ComputeTaskSummary(taskList)

		completedAt := ""
		if sub.CompletedAt != nil {
			completedAt = sub.CompletedAt.Format(time.RFC3339)
		}

		_ = cw.Write([]string{
			csvCell(sub.ID),
			csvCell(sub.WorkflowID),
			csvCell(sub.WorkflowName),
			csvCell(string(sub.State)),
			csvCell(sub.SubmittedBy),
			sub.CreatedAt.Format(time.RFC3339),
			completedAt,
			strconv.Itoa(summary.Total),
			strconv.Itoa(summary.Success),
			strconv.Itoa(summary.Failed),
		})
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		slog.Error("submission export: failed to write CSV", "error", err)
	}
}

// csvCell returns s for a text cell of the submission export, with a leading
// ' when a spreadsheet would otherwise read it as a formula (first character
// =, +, -, @, tab or carriage return).
func csvCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// resetFailedTaskForQueue prepares a FAILED task snapshot for re-execution
// (QUEUED, cleared retry/output bookkeeping) and writes it back only while
// the task is still exactly FAILED in the store — a guarded full-row write
// in the same style as CASTaskState, through ArchiveAndResetTask (the
// exact-state compare-and-set of TerminalizeTaskFrom) instead of an
// unconditional UpdateTask. A concurrent scheduler write (markRetries'
// FAILED→RETRYING CAS, or a cancel SKIP) between the caller's read and this
// write makes the guard reject the write (applied=false, no error) instead
// of the stale UI snapshot clobbering the winning state — the caller must
// skip/count/report that task rather than treat it as reset.
//
// The same transaction archives the failed attempt (reason reset), only
// when the write applies.
//
// Before that, the scheduler's credential policy re-attaches the task's
// credential and secrets (ui.credentials; scrubbed when it failed). A
// refusal is returned as a *requeueRefusal and nothing is written.
func (ui *UI) resetFailedTaskForQueue(ctx context.Context, sub *model.Submission, task model.Task) (bool, error) {
	if ui.credentials != nil {
		if err := ui.credentials.AttachRequeueCredentials(ctx, &task, sub); err != nil {
			return false, &requeueRefusal{reason: err.Error()}
		}
	}
	task.State = model.TaskStateQueued
	task.RetryCount = 0
	task.Stdout = ""
	task.Stderr = ""
	task.ExitCode = nil
	task.StartedAt = nil
	task.CompletedAt = nil
	return ui.store.ArchiveAndResetTask(ctx, &task, model.TaskStateFailed, model.AttemptReasonReset)
}

// requeueRefusal is the credential policy's refusal to re-queue a task
// (resetFailedTaskForQueue); it is reported like a worker-group denial.
type requeueRefusal struct{ reason string }

func (e *requeueRefusal) Error() string { return e.reason }

// requeueGroupDenied returns the reason the worker-group policy (#261)
// refuses putting task of sub back in the queue, or "" when it may go. Same
// rule as the scheduler's retry check: only worker tasks are checked, with
// the group stored on the task (nil hints or "" = the default group) and the
// submission's submitter. A BV-BRC task of a service identity is refused
// too, as the scheduler's retry refuses it, and so is a service task
// (gowe:Service), which is never re-run, and a server host executor task of
// a submitter who may not use that executor (model.HostExecutorDenied).
func (ui *UI) requeueGroupDenied(sub *model.Submission, task *model.Task) string {
	if task.IsService || (task.RuntimeHints != nil && task.RuntimeHints.Service != nil) {
		return model.ServiceNotRerun
	}
	if task.ExecutorType == model.ExecutorTypeBVBRC && model.IsServiceUsername(sub.SubmittedBy) {
		return model.ServiceBVBRCDenied
	}
	if ui.hostExecutors != nil && !ui.hostExecutors.HostExecutorAllowed(sub.SubmittedBy, task.ExecutorType) {
		return model.HostExecutorDenied
	}
	if task.ExecutorType != model.ExecutorTypeWorker {
		return ""
	}
	group := ""
	if task.RuntimeHints != nil {
		group = task.RuntimeHints.WorkerGroup
	}
	if ui.groupPolicy.Allowed(sub.SubmittedBy, group) {
		return ""
	}
	return groupacl.DeniedReason(sub.SubmittedBy, group)
}

// deniedSuffix formats the tasks a bulk requeue skipped under the
// worker-group policy for the response body ("" when there are none).
func deniedSuffix(n int, reasons []string) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(", denied %d: %s", n, strings.Join(reasons, "; "))
}

// HandleSubmissionResume resumes a failed submission.
func (ui *UI) HandleSubmissionResume(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())
	id := ui.pathParam(r, "id")

	sub, err := ui.store.GetSubmission(r.Context(), id)
	if err != nil || sub == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Ownership check: non-admin users can only resume their own submissions.
	if sess != nil && !sess.IsAdmin() && sub.SubmittedBy != sess.Username {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	if sub.State != model.SubmissionStateFailed {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// Not while submissions are stopped: this restarts the submission.
	if ui.refuseWhileStopped(w, r) {
		return
	}

	// Reset failed tasks to QUEUED and their parent step instances to DISPATCHED.
	requeuedCount := 0
	skippedCount := 0
	deniedCount := 0
	var deniedReasons []string
	resetSteps := map[string]bool{}
	for _, task := range sub.Tasks {
		if task.State != model.TaskStateFailed {
			continue
		}
		if reason := ui.requeueGroupDenied(sub, &task); reason != "" {
			deniedCount++
			if !slices.Contains(deniedReasons, reason) {
				deniedReasons = append(deniedReasons, reason)
			}
			ui.logger.Warn("resume: task not requeued: worker group not allowed for submitter", "task_id", task.ID, "submission_id", id, "reason", reason)
			continue
		}
		applied, err := ui.resetFailedTaskForQueue(r.Context(), sub, task)
		var refused *requeueRefusal
		if errors.As(err, &refused) {
			deniedCount++
			if !slices.Contains(deniedReasons, refused.reason) {
				deniedReasons = append(deniedReasons, refused.reason)
			}
			ui.logger.Warn("resume: task not requeued: credentials refused", "task_id", task.ID, "submission_id", id, "reason", refused.reason)
			continue
		}
		if err != nil {
			ui.logger.Error("failed to reset task", "task_id", task.ID, "error", err)
			continue
		}
		if !applied {
			skippedCount++
			ui.logger.Info("resume: task no longer FAILED, skipping", "task_id", task.ID, "submission_id", id)
			continue
		}
		requeuedCount++
		if task.StepInstanceID != "" {
			resetSteps[task.StepInstanceID] = true
		}
	}
	// Every failed task refused by the worker-group policy: nothing to
	// resume, the submission stays FAILED.
	if requeuedCount == 0 && deniedCount > 0 {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "requeued 0, skipped %d%s", skippedCount, deniedSuffix(deniedCount, deniedReasons))
		return
	}
	// Reset parent step instances so scheduler re-evaluates them.
	for siID := range resetSteps {
		si, err := ui.store.GetStepInstance(r.Context(), siID)
		if err != nil || si == nil {
			continue
		}
		si.State = model.StepStateDispatched
		si.CompletedAt = nil
		if err := ui.store.UpdateStepInstance(r.Context(), si); err != nil {
			ui.logger.Error("failed to reset step instance", "si_id", siID, "error", err)
		}
	}

	// Set submission back to RUNNING.
	sub.State = model.SubmissionStateRunning
	sub.CompletedAt = nil
	if err := ui.store.UpdateSubmission(r.Context(), sub); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	ui.logger.Info("submission resumed", "id", id, "requeued", requeuedCount, "skipped", skippedCount, "denied", deniedCount)
	w.Header().Set("HX-Redirect", ui.href("/submissions/"+id))
	w.WriteHeader(http.StatusOK)
	// HTMX discards the body when HX-Redirect is set (it drives a full-page
	// navigation instead), so this is purely for API/test observability of
	// any CAS misses skipped above.
	fmt.Fprintf(w, "requeued %d, skipped %d%s", requeuedCount, skippedCount, deniedSuffix(deniedCount, deniedReasons))
}

// HandleRecomputeFailed recomputes all failed tasks in a submission.
func (ui *UI) HandleRecomputeFailed(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())
	id := ui.pathParam(r, "id")

	sub, err := ui.store.GetSubmission(r.Context(), id)
	if err != nil || sub == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Ownership check: non-admin users can only recompute their own submissions.
	if sess != nil && !sess.IsAdmin() && sub.SubmittedBy != sess.Username {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	// Gate on submission state: a cancelled submission is not actionable —
	// re-queuing its failed tasks would resurrect work the user explicitly
	// tore down (mirrors the cancel handler's terminal-state gate).
	if sub.State == model.SubmissionStateCancelled {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// Not while submissions are stopped: this would restart an ended
	// submission.
	if sub.State.IsTerminal() && ui.refuseWhileStopped(w, r) {
		return
	}

	// Reset all failed tasks and their parent step instances.
	recomputeCount := 0
	skippedCount := 0
	deniedCount := 0
	var deniedReasons []string
	resetSteps := map[string]bool{}
	for _, task := range sub.Tasks {
		if task.State != model.TaskStateFailed {
			continue
		}
		if reason := ui.requeueGroupDenied(sub, &task); reason != "" {
			deniedCount++
			if !slices.Contains(deniedReasons, reason) {
				deniedReasons = append(deniedReasons, reason)
			}
			ui.logger.Warn("recompute: task not requeued: worker group not allowed for submitter", "task_id", task.ID, "submission_id", id, "reason", reason)
			continue
		}
		applied, err := ui.resetFailedTaskForQueue(r.Context(), sub, task)
		var refused *requeueRefusal
		if errors.As(err, &refused) {
			deniedCount++
			if !slices.Contains(deniedReasons, refused.reason) {
				deniedReasons = append(deniedReasons, refused.reason)
			}
			ui.logger.Warn("recompute: task not requeued: credentials refused", "task_id", task.ID, "submission_id", id, "reason", refused.reason)
			continue
		}
		if err != nil {
			ui.logger.Error("failed to reset task", "task_id", task.ID, "error", err)
			continue
		}
		if !applied {
			skippedCount++
			ui.logger.Info("recompute: task no longer FAILED, skipping", "task_id", task.ID, "submission_id", id)
			continue
		}
		recomputeCount++
		if task.StepInstanceID != "" {
			resetSteps[task.StepInstanceID] = true
		}
	}
	// Every failed task refused by the worker-group policy: nothing changed.
	if recomputeCount == 0 && deniedCount > 0 {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "recomputed 0, skipped %d%s", skippedCount, deniedSuffix(deniedCount, deniedReasons))
		return
	}
	for siID := range resetSteps {
		si, err := ui.store.GetStepInstance(r.Context(), siID)
		if err != nil || si == nil {
			continue
		}
		si.State = model.StepStateDispatched
		si.CompletedAt = nil
		if err := ui.store.UpdateStepInstance(r.Context(), si); err != nil {
			ui.logger.Error("failed to reset step instance", "si_id", siID, "error", err)
		}
	}

	// If submission was terminal, set it back to RUNNING.
	if sub.State.IsTerminal() && recomputeCount > 0 {
		sub.State = model.SubmissionStateRunning
		sub.CompletedAt = nil
		if err := ui.store.UpdateSubmission(r.Context(), sub); err != nil {
			ui.logger.Error("failed to update submission", "id", id, "error", err)
		}
	}

	ui.logger.Info("recomputed failed tasks", "id", id, "count", recomputeCount, "skipped", skippedCount, "denied", deniedCount)
	w.Header().Set("HX-Redirect", ui.href("/submissions/"+id))
	w.WriteHeader(http.StatusOK)
	// HTMX discards the body when HX-Redirect is set (it drives a full-page
	// navigation instead), so this is purely for API/test observability of
	// any CAS misses skipped above.
	fmt.Fprintf(w, "recomputed %d, skipped %d%s", recomputeCount, skippedCount, deniedSuffix(deniedCount, deniedReasons))
}

// HandleTaskRecompute recomputes a single task.
func (ui *UI) HandleTaskRecompute(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())
	subID := ui.pathParam(r, "id")
	taskID := ui.pathParam(r, "tid")

	// The task snapshot is read first (the guarded write below compares
	// against it), but the answers come in this order: unknown submission
	// (404), not the caller's (403), task not of this submission (404), and
	// only then anything about the task's state. Before, a non-owner learned
	// a task's state (400) before the ownership check.
	task, taskErr := ui.store.GetTask(r.Context(), taskID)

	// The submission is fetched up front also so the CANCELLED check below
	// happens before any task write.
	sub, err := ui.store.GetSubmission(r.Context(), subID)
	if err != nil {
		ui.logger.Error("task recompute: failed to load submission", "submission_id", subID, "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if sub == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// Ownership check: non-admin users can only recompute their own submissions.
	if sess != nil && !sess.IsAdmin() && sub.SubmittedBy != sess.Username {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	if taskErr != nil || task == nil || task.SubmissionID != subID {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	if task.State != model.TaskStateFailed {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// Gate on submission state before writing: a cancelled submission is not
	// actionable (mirrors the cancel handler's terminal-state gate).
	if sub.State == model.SubmissionStateCancelled {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// Not while submissions are stopped: this would restart an ended
	// submission.
	if sub.State.IsTerminal() && ui.refuseWhileStopped(w, r) {
		return
	}
	if reason := ui.requeueGroupDenied(sub, task); reason != "" {
		ui.logger.Warn("task recompute refused: worker group not allowed for submitter", "task_id", taskID, "submission_id", subID, "reason", reason)
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, reason)
		return
	}

	// Reset the task via a guarded write: only applies while the task is
	// still exactly FAILED. A concurrent scheduler write (e.g. markRetries'
	// FAILED→RETRYING CAS winning the race against this handler's read
	// above) makes the guard reject the write instead of this stale
	// snapshot resurrecting/double-executing a task the scheduler already
	// claimed.
	applied, err := ui.resetFailedTaskForQueue(r.Context(), sub, *task)
	var refused *requeueRefusal
	if errors.As(err, &refused) {
		ui.logger.Warn("task recompute refused: credentials refused", "task_id", taskID, "submission_id", subID, "reason", refused.reason)
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, refused.reason)
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if !applied {
		ui.logger.Info("task recompute: task no longer FAILED, skipping", "task_id", taskID, "submission_id", subID)
		w.WriteHeader(http.StatusConflict)
		fmt.Fprintf(w, "task %s is no longer FAILED, skipped", taskID)
		return
	}

	// Reset parent step instance so scheduler re-evaluates it.
	if task.StepInstanceID != "" {
		si, err := ui.store.GetStepInstance(r.Context(), task.StepInstanceID)
		if err == nil && si != nil {
			si.State = model.StepStateDispatched
			si.CompletedAt = nil
			if err := ui.store.UpdateStepInstance(r.Context(), si); err != nil {
				ui.logger.Error("failed to reset step instance", "si_id", task.StepInstanceID, "error", err)
			}
		}
	}

	// Set submission back to RUNNING if it was terminal.
	if sub.State.IsTerminal() {
		sub.State = model.SubmissionStateRunning
		sub.CompletedAt = nil
		if err := ui.store.UpdateSubmission(r.Context(), sub); err != nil {
			ui.logger.Error("failed to update submission", "id", subID, "error", err)
		}
	}

	ui.logger.Info("task recomputed", "task_id", taskID, "submission_id", subID)
	w.Header().Set("HX-Redirect", ui.href("/submissions/"+subID))
	w.WriteHeader(http.StatusOK)
}

// --- Worker Handlers ---

// HandleWorkerList renders the worker status page.
func (ui *UI) HandleWorkerList(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())

	allWorkers, err := ui.store.ListWorkers(r.Context())
	if err != nil {
		ui.renderError(w, "Failed to load workers", err)
		return
	}
	// Every signed-in user sees this page, for every group; a server admin
	// sees every field, everyone else only the fleet roster's
	// (model.Worker.FleetView, as GET /api/v1/fleet), before the search
	// filter so it matches only what is shown. The store's objects are not
	// modified.
	admin := sess != nil && sess.IsAdmin()
	if !admin {
		allWorkers = workersFleetView(allWorkers)
	}

	// Parse filters.
	searchQuery := strings.TrimSpace(r.URL.Query().Get("search"))
	stateFilter := strings.ToLower(r.URL.Query().Get("state"))

	// Count offline workers (from all workers, pre-filter) for the purge button.
	offlineCount := 0
	for _, wk := range allWorkers {
		if wk.State == model.WorkerStateOffline {
			offlineCount++
		}
	}

	// Filter workers in memory.
	var workers []*model.Worker
	searchLower := strings.ToLower(searchQuery)
	for _, wk := range allWorkers {
		// State filter.
		if stateFilter != "" && strings.ToLower(string(wk.State)) != stateFilter {
			continue
		}
		// Search filter (name, hostname, group, ID).
		if searchQuery != "" {
			if !strings.Contains(strings.ToLower(wk.Name), searchLower) &&
				!strings.Contains(strings.ToLower(wk.Hostname), searchLower) &&
				!strings.Contains(strings.ToLower(wk.Group), searchLower) &&
				!strings.Contains(strings.ToLower(wk.ID), searchLower) {
				continue
			}
		}
		workers = append(workers, wk)
	}

	// Build task→submission map for linking current tasks (admins only: the
	// fleet roster names the task, not its submission).
	taskSubmission := map[string]string{}
	for _, wk := range workers {
		if admin && wk.CurrentTask != "" {
			if t, err := ui.store.GetTask(r.Context(), wk.CurrentTask); err == nil && t != nil {
				taskSubmission[wk.CurrentTask] = t.SubmissionID
			}
		}
	}

	data := map[string]any{
		"Title":          "Workers - GoWe",
		"Session":        sess,
		"Workers":        workers,
		"AllCount":       len(allWorkers),
		"OfflineCount":   offlineCount,
		"TaskSubmission": taskSubmission,
		"SearchQuery":    searchQuery,
		"StateFilter":    stateFilter,
	}
	ui.render(w, "workers", data)
}

// workersFleetView returns the fleet roster view (model.Worker.FleetView) of
// each worker of ws; ws and the workers it points to are not modified.
func workersFleetView(ws []*model.Worker) []*model.Worker {
	out := make([]*model.Worker, len(ws))
	for i, wk := range ws {
		out[i] = wk.FleetView()
	}
	return out
}

// removalSilence is how long a worker must have sent no heartbeat before it
// may be deleted: model.WorkerRemovalSilence (3 x the reaper's timeout).
func (ui *UI) removalSilence() time.Duration {
	return model.WorkerRemovalSilence(ui.workerTimeout)
}

// HandleWorkerDelete removes a single worker (HTMX). Only an offline worker
// that has sent no heartbeat for removalSilence (3 x the reaper's timeout)
// can be deleted: deleting requeues the worker's running tasks, and a worker
// that is still alive would keep executing them alongside whichever worker
// picks them up next. The check is part of the store's delete
// (DeleteOfflineWorker), so a heartbeat between a read and the delete cannot
// slip through.
func (ui *UI) HandleWorkerDelete(w http.ResponseWriter, r *http.Request) {
	id := ui.pathParam(r, "id")

	wk, err := ui.store.GetWorker(r.Context(), id)
	if err != nil || wk == nil {
		w.Header().Set("HX-Reswap", "none")
		w.WriteHeader(http.StatusNotFound)
		return
	}

	deleted, err := ui.store.DeleteOfflineWorker(r.Context(), id, "", ui.removalSilence())
	var svcErr *store.WorkerServicesError
	if errors.As(err, &svcErr) {
		w.Header().Set("HX-Reswap", "none")
		http.Error(w, svcErr.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		w.Header().Set("HX-Reswap", "none")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if !deleted {
		// The delete decided; a fresh read only explains why.
		cur, err := ui.store.GetWorker(r.Context(), id)
		if err == nil && cur == nil {
			w.Header().Set("HX-Reswap", "none")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err == nil {
			wk = cur
		}
		w.Header().Set("HX-Reswap", "none")
		if wk.State != model.WorkerStateOffline {
			http.Error(w, fmt.Sprintf("worker is %s; stop it first, it can be deleted once it is offline and has sent no heartbeat for %s (3 x the worker timeout)",
				wk.State, ui.removalSilence()), http.StatusConflict)
			return
		}
		http.Error(w, fmt.Sprintf("worker is offline but was last seen %s ago; it can be deleted once it has sent no heartbeat for %s (3 x the worker timeout)",
			time.Since(wk.LastSeen).Truncate(time.Second), ui.removalSilence()), http.StatusConflict)
		return
	}

	actor := ""
	if sess := SessionFromContext(r.Context()); sess != nil {
		actor = sess.Username
	}
	ui.logger.Info("worker deleted via UI", "actor", actor, "id", id, "group", wk.Group)
	w.WriteHeader(http.StatusOK)
}

// HandleWorkerPurgeOffline deletes all offline workers that have sent no
// heartbeat for removalSilence (HTMX), each with the same in-store check as
// HandleWorkerDelete. It logs at INFO how many were removed, how many
// offline workers were skipped (not removable yet) and how many were kept
// because they still hold running services, and at WARN each store error.
func (ui *UI) HandleWorkerPurgeOffline(w http.ResponseWriter, r *http.Request) {
	workers, err := ui.store.ListWorkers(r.Context())
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	removed, skipped, services, failed := 0, 0, 0, 0
	silence := ui.removalSilence()
	for _, wk := range workers {
		if wk.State != model.WorkerStateOffline {
			continue
		}
		deleted, err := ui.store.DeleteOfflineWorker(r.Context(), wk.ID, "", silence)
		switch {
		case errors.Is(err, store.ErrWorkerHasServices):
			services++
			ui.logger.Info("purge offline workers via UI: worker kept", "worker_id", wk.ID, "reason", err.Error())
		case err != nil:
			failed++
			ui.logger.Warn("purge offline workers via UI: delete failed", "worker_id", wk.ID, "error", err)
		case deleted:
			removed++
		default:
			skipped++
		}
	}

	ui.logger.Info("purged offline workers via UI", "removed", removed,
		"skipped_not_removable", skipped, "skipped_running_services", services, "failed", failed, "removal_silence", silence)
	w.Header().Set("HX-Redirect", ui.href("/workers"))
	w.WriteHeader(http.StatusOK)
}

// --- Admin Handlers ---

// HandleAdminStats renders system statistics.
func (ui *UI) HandleAdminStats(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())

	// Get counts.
	_, workflowCount, err := ui.store.ListWorkflows(r.Context(), model.ListOptions{Limit: 1})
	if err != nil {
		slog.Error("admin stats: failed to count workflows", "error", err)
	}
	_, submissionCount, err := ui.store.ListSubmissions(r.Context(), model.ListOptions{Limit: 1})
	if err != nil {
		slog.Error("admin stats: failed to count submissions", "error", err)
	}

	// All-time stats (for Running/Pending which are live states).
	// Note: CountSubmissionsByState is global — counts include child submissions.
	allStats, err := ui.store.CountSubmissionsByState(r.Context(), time.Time{}, "")
	if err != nil {
		slog.Error("admin stats: failed to count submissions by state", "error", err)
	}

	// Time-period breakdowns.
	now := time.Now().UTC()
	periods := []struct {
		Label string
		Since time.Time
	}{
		{"Hour", now.Add(-1 * time.Hour)},
		{"Day", now.Add(-24 * time.Hour)},
		{"Week", now.Add(-7 * 24 * time.Hour)},
		{"Month", now.Add(-30 * 24 * time.Hour)},
		{"Year", now.Add(-365 * 24 * time.Hour)},
		{"All", time.Time{}},
	}

	type periodStats struct {
		Label     string
		Running   int
		Completed int
		Failed    int
		Cancelled int
		Total     int
	}

	var breakdown []periodStats
	for _, p := range periods {
		counts, err := ui.store.CountSubmissionsByState(r.Context(), p.Since, "")
		if err != nil {
			slog.Error("admin stats: failed to count submissions by state for period", "period", p.Label, "error", err)
		}
		total := 0
		for _, c := range counts {
			total += c
		}
		breakdown = append(breakdown, periodStats{
			Label:     p.Label,
			Running:   counts["RUNNING"],
			Completed: counts["COMPLETED"],
			Failed:    counts["FAILED"],
			Cancelled: counts["CANCELLED"],
			Total:     total,
		})
	}

	data := map[string]any{
		"Title":           "System Stats - GoWe",
		"Session":         sess,
		"WorkflowCount":   workflowCount,
		"SubmissionCount": submissionCount,
		"SubmissionStats": map[string]int{
			"Pending":   allStats["PENDING"],
			"Running":   allStats["RUNNING"],
			"Completed": allStats["COMPLETED"],
			"Failed":    allStats["FAILED"],
		},
		"Breakdown": breakdown,
		"Uptime":    time.Since(ui.startTime).Round(time.Second).String(),
	}
	ui.render(w, "admin/stats", data)
}

// HandleAdminHealth renders the health dashboard.
func (ui *UI) HandleAdminHealth(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())

	data := map[string]any{
		"Title":     "System Health - GoWe",
		"Session":   sess,
		"Uptime":    time.Since(ui.startTime).Round(time.Second).String(),
		"StartTime": ui.startTime.Format(time.RFC3339),
		"HasBVBRC":  ui.bvbrcCaller != nil,
	}
	ui.render(w, "admin/health", data)
}

// --- Admin Label Vocabulary Handlers ---

// HandleAdminLabels renders the label vocabulary management page.
func (ui *UI) HandleAdminLabels(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())

	entries, err := ui.store.ListLabelVocabulary(r.Context())
	if err != nil {
		ui.renderError(w, "Failed to load label vocabulary", err)
		return
	}

	data := map[string]any{
		"Title":   "Label Vocabulary - GoWe",
		"Session": sess,
		"Entries": entries,
	}
	ui.render(w, "admin/labels", data)
}

// HandleAdminLabelCreate creates a new CV entry (form POST).
func (ui *UI) HandleAdminLabelCreate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}

	key := strings.TrimSpace(r.FormValue("key"))
	value := strings.TrimSpace(r.FormValue("value"))
	if key == "" || value == "" {
		http.Redirect(w, r, ui.href("/admin/labels?error=Key+and+value+are+required"), http.StatusSeeOther)
		return
	}

	lv := &model.LabelVocabulary{
		ID:          "lv_" + uuid.New().String(),
		Key:         key,
		Value:       value,
		Description: strings.TrimSpace(r.FormValue("description")),
		Color:       r.FormValue("color"),
		CreatedAt:   time.Now().UTC(),
	}

	if err := ui.store.CreateLabelVocabulary(r.Context(), lv); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			qv := url.Values{}
			qv.Set("error", fmt.Sprintf("Entry already exists for %s:%s", key, value))
			http.Redirect(w, r, ui.href("/admin/labels?"+qv.Encode()), http.StatusSeeOther)
			return
		}
		ui.renderError(w, "Failed to create label", err)
		return
	}

	http.Redirect(w, r, ui.href("/admin/labels"), http.StatusSeeOther)
}

// HandleAdminLabelDelete deletes a CV entry (HTMX DELETE).
func (ui *UI) HandleAdminLabelDelete(w http.ResponseWriter, r *http.Request) {
	id := ui.pathParam(r, "id")

	if err := ui.store.DeleteLabelVocabulary(r.Context(), id); err != nil {
		w.Header().Set("HX-Reswap", "none")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// --- Workspace Handlers ---

// Workspace client settings for user-facing operations. Listings and the
// JSON-RPC halves of an upload are short calls; the Shock PUT itself is
// carried by the client's dedicated upload transport and bounded only by the
// request context.
const (
	workspaceRPCTimeout    = 60 * time.Second
	workspaceRPCRetries    = 3
	workspaceUploadRetries = 3

	// workspaceUploadMemory is the in-memory budget for parsing an upload
	// form; parts beyond it spill to temporary files instead of RAM.
	workspaceUploadMemory = 32 << 20
)

// errNoWorkspaceSession is returned when a workspace operation has no BV-BRC
// token to act under.
var errNoWorkspaceSession = errors.New("workspace access requires a BV-BRC login")

// workspaceClient returns a typed Workspace client acting as the session's
// user. Workspace operations always run under the SESSION token: the object
// is created, PUT to Shock, and refreshed as the same identity, so ACLs on the
// Workspace row and on the Shock node agree. There is deliberately no
// service-account fallback — an object created by the service account inside
// a user's home but written with the user's token is exactly the ACL mismatch
// this replaced — so a session without a token cannot use the workspace.
func (ui *UI) workspaceClient(sess *model.Session) (*bvbrcpkg.Client, error) {
	if sess == nil || sess.Token == "" {
		return nil, errNoWorkspaceSession
	}
	return bvbrcpkg.NewClient(bvbrcpkg.Config{
		WorkspaceURL: ui.workspaceURL,
		Token:        sess.Token,
		Timeout:      workspaceRPCTimeout,
		MaxRetries:   workspaceRPCRetries,
		RetryDelay:   bvbrcpkg.DefaultRetryDelay,
	}, ui.logger), nil
}

// workspaceHome is the default browsing root for a session.
func workspaceHome(sess *model.Session) string {
	return "/" + sess.Username + "/home"
}

// listWorkspaceDir lists one workspace directory and returns its entries. The
// service keys its reply by the path it was given; tolerate a trailing slash
// on either side.
func listWorkspaceDir(ctx context.Context, client *bvbrcpkg.Client, dir string) ([]bvbrcpkg.WorkspaceObject, error) {
	result, err := client.WorkspaceLs(ctx, bvbrcpkg.WorkspaceLsInput{Paths: []string{dir}})
	if err != nil {
		return nil, err
	}

	if items, ok := result[dir]; ok {
		return items, nil
	}
	trimmed := strings.TrimSuffix(dir, "/")
	if items, ok := result[trimmed]; ok {
		return items, nil
	}
	if items, ok := result[trimmed+"/"]; ok {
		return items, nil
	}
	if len(result) == 0 {
		// The service answers with an empty map for a directory it knows
		// but has nothing to report for; that is an empty listing.
		return []bvbrcpkg.WorkspaceObject{}, nil
	}
	if len(result) == 1 {
		// Single-path request: whatever key the service used is our listing.
		for _, items := range result {
			return items, nil
		}
	}
	return nil, fmt.Errorf("workspace listing for path %q not found in response", dir)
}

// writeJSONError writes a JSON error body the UI's JavaScript understands.
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// HandleWorkspaceAPI returns workspace listing as JSON (for file picker modal).
func (ui *UI) HandleWorkspaceAPI(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())

	client, err := ui.workspaceClient(sess)
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}

	wsPath := r.URL.Query().Get("path")
	if wsPath == "" {
		wsPath = workspaceHome(sess)
	}

	items, err := listWorkspaceDir(r.Context(), client, wsPath)
	if err != nil {
		ui.logger.Error("workspace API ls failed", "path", wsPath, "error", err)
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	type wsItem struct {
		Path     string `json:"path"`
		Name     string `json:"name"`
		Type     string `json:"type"`
		Size     int64  `json:"size"`
		IsFolder bool   `json:"isFolder"`
	}

	response := struct {
		Path  string   `json:"path"`
		Items []wsItem `json:"items"`
	}{
		Path:  wsPath,
		Items: make([]wsItem, 0, len(items)),
	}

	for _, obj := range items {
		response.Items = append(response.Items, wsItem{
			Path:     obj.Path,
			Name:     obj.Name,
			Type:     string(obj.Type),
			Size:     obj.Size,
			IsFolder: isWorkspaceFolder(obj.Type),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

// isWorkspaceFolder reports whether an object type is browsed as a directory.
func isWorkspaceFolder(t bvbrcpkg.WorkspaceObjectType) bool {
	return t == bvbrcpkg.WorkspaceTypeFolder || t == "modelfolder"
}

// workspaceObjectTypeFor picks the Workspace object type from a file name.
func workspaceObjectTypeFor(filename string) bvbrcpkg.WorkspaceObjectType {
	lower := strings.ToLower(filename)
	switch {
	case strings.HasSuffix(lower, ".fasta") || strings.HasSuffix(lower, ".fa") || strings.HasSuffix(lower, ".fna"):
		return "contigs"
	case strings.HasSuffix(lower, ".fastq") || strings.HasSuffix(lower, ".fq"):
		return "reads"
	case strings.HasSuffix(lower, ".fastq.gz") || strings.HasSuffix(lower, ".fq.gz"):
		return "reads"
	case strings.HasSuffix(lower, ".gff") || strings.HasSuffix(lower, ".gff3"):
		return "gff"
	case strings.HasSuffix(lower, ".gbk") || strings.HasSuffix(lower, ".genbank"):
		return "genbank"
	case strings.HasSuffix(lower, ".csv"):
		return "csv"
	case strings.HasSuffix(lower, ".tsv") || strings.HasSuffix(lower, ".txt"):
		return "txt"
	}
	return bvbrcpkg.WorkspaceTypeUnspecified
}

// HandleWorkspaceUpload handles file upload to BV-BRC workspace.
//
// The upload form is parsed with a bounded memory budget — larger parts spill
// to a temporary file — and the part is streamed to the workspace under the
// session's token with an exact Content-Length. Every attempt rewinds the part
// and starts afresh, because WorkspaceUploadReader verifies what the service
// stored and cleans up after itself on failure.
func (ui *UI) HandleWorkspaceUpload(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())

	client, err := ui.workspaceClient(sess)
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}

	// Cap the whole request body; the cap surfaces as *http.MaxBytesError
	// from the form parser.
	r.Body = http.MaxBytesReader(w, r.Body, ui.uploadMaxSize)
	if err := r.ParseMultipartForm(workspaceUploadMemory); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("upload exceeds the %d byte limit", ui.uploadMaxSize))
			return
		}
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "No file provided")
		return
	}
	defer file.Close()

	// Browsers send a bare name, but never trust it: the object name must not
	// carry directory components.
	filename := path.Base(strings.ReplaceAll(header.Filename, "\\", "/"))
	switch filename {
	case "", ".", "..", "/":
		writeJSONError(w, http.StatusBadRequest, "Invalid file name")
		return
	}
	if strings.ContainsFunc(filename, unicode.IsControl) {
		writeJSONError(w, http.StatusBadRequest, "Invalid file name: control characters are not allowed")
		return
	}

	destFolder := r.FormValue("folder")
	if destFolder == "" {
		destFolder = workspaceHome(sess)
	}
	destPath := strings.TrimSuffix(destFolder, "/") + "/" + filename
	objType := workspaceObjectTypeFor(filename)

	ui.logger.Info("uploading file to workspace",
		"filename", filename,
		"destPath", destPath,
		"size", header.Size,
		"type", objType,
		"user", sess.Username,
	)

	obj, err := uploadWorkspaceFile(r.Context(), client, destPath, filename, file, header.Size, objType)
	if err != nil {
		ui.logger.Error("workspace upload failed", "path", destPath, "error", err)
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	response := struct {
		Path string `json:"path"`
		Name string `json:"name"`
		Type string `json:"type"`
		Size int64  `json:"size"`
	}{
		Path: destPath,
		Name: filename,
		Type: string(objType),
		Size: obj.Size,
	}
	if obj.Path != "" {
		response.Path = obj.Path
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

// uploadWorkspaceFile streams file into the workspace object at wsPath,
// rewinding the reader for every attempt.
func uploadWorkspaceFile(ctx context.Context, client *bvbrcpkg.Client, wsPath, filename string, file io.ReadSeeker, size int64, objType bvbrcpkg.WorkspaceObjectType) (*bvbrcpkg.WorkspaceObject, error) {
	var lastErr error
	for attempt := 0; attempt < workspaceUploadRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}

		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("rewinding upload: %w", err)
		}

		obj, err := client.WorkspaceUploadReader(ctx, wsPath, filename, file, size, objType)
		if err == nil {
			return obj, nil
		}
		lastErr = err
		if ctx.Err() != nil || permanentUploadError(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("after %d attempts: %w", workspaceUploadRetries, lastErr)
}

// permanentUploadError reports whether an upload failure is deterministic —
// an auth/permission refusal or a coded service error the client library
// itself would not retry — so another attempt cannot help. The gate is
// deliberately narrow: WorkspaceUploadReader wraps its verification failures
// (size and md5 mismatches, a bad Shock reply) in a code-less Error, and
// those must still be retried.
func permanentUploadError(err error) bool {
	if bvbrcpkg.IsAuthError(err) {
		return true
	}
	for e := err; e != nil; e = errors.Unwrap(e) {
		if be, ok := e.(*bvbrcpkg.Error); ok && be.Code != 0 && !bvbrcpkg.IsRetryable(be) {
			return true
		}
	}
	return false
}

// HandleWorkspace renders the workspace browser.
func (ui *UI) HandleWorkspace(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())

	client, err := ui.workspaceClient(sess)
	if err != nil {
		// The browser page needs a BV-BRC login; send the user there.
		http.Redirect(w, r, ui.href("/login"), http.StatusSeeOther)
		return
	}

	wsPath := r.URL.Query().Get("path")
	if wsPath == "" {
		wsPath = workspaceHome(sess)
	}

	ui.logger.Debug("workspace ls request", "path", wsPath)
	items, err := listWorkspaceDir(r.Context(), client, wsPath)
	if err != nil {
		ui.logger.Error("workspace ls failed", "path", wsPath, "error", err)
		ui.renderError(w, "Failed to list workspace", err)
		return
	}

	data := map[string]any{
		"Title":   "Workspace - GoWe",
		"Session": sess,
		"Path":    wsPath,
		"Items":   items,
	}
	ui.render(w, "workspace/browser", data)
}

// --- Helper Methods ---

func (ui *UI) authenticateBVBRC(ctx context.Context, username, password string) (string, error) {
	// BV-BRC authentication endpoint.
	const authURL = "https://user.patricbrc.org/authenticate"

	// BV-BRC expects form-urlencoded data, not JSON.
	data := url.Values{}
	data.Set("username", username)
	data.Set("password", password)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, authURL, strings.NewReader(data.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("authentication failed: %s", resp.Status)
	}

	// The response is the token as plain text.
	token := strings.TrimSpace(string(body))
	if token == "" {
		return "", fmt.Errorf("empty token received")
	}

	return token, nil
}

func (ui *UI) isAdminUser(username string) bool {
	if ui.adminChecker != nil {
		return ui.adminChecker.IsAdmin(username)
	}
	return false
}

func (ui *UI) parseListOptions(r *http.Request) model.ListOptions {
	opts := model.ListOptions{
		Limit:  20,
		Offset: 0,
	}

	if limit := r.URL.Query().Get("limit"); limit != "" {
		if n, err := strconv.Atoi(limit); err == nil && n > 0 && n <= 100 {
			opts.Limit = n
		}
	}

	if offset := r.URL.Query().Get("offset"); offset != "" {
		if n, err := strconv.Atoi(offset); err == nil && n >= 0 {
			opts.Offset = n
		}
	}

	if state := r.URL.Query().Get("state"); state != "" {
		opts.State = strings.ToUpper(state)
	}

	if search := r.URL.Query().Get("search"); search != "" {
		opts.Search = strings.TrimSpace(search)
	}

	if sortBy := r.URL.Query().Get("sort"); sortBy != "" {
		opts.SortBy = sortBy
	}

	if sortDir := r.URL.Query().Get("dir"); sortDir != "" {
		opts.SortDir = strings.ToLower(sortDir)
	}

	return opts
}

// filterQuery builds a URL query suffix (&key=val&...) from non-empty key-value pairs.
// Empty values are skipped. Keys are sorted lexicographically by url.Values.Encode().
// Returns template.URL so html/template won't double-encode in href attributes.
func filterQuery(pairs ...string) template.URL {
	v := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			v.Set(pairs[i], pairs[i+1])
		}
	}
	encoded := v.Encode()
	if encoded == "" {
		return ""
	}
	return template.URL("&" + encoded)
}

func (ui *UI) buildPagination(opts model.ListOptions, total, itemCount int, filterParams template.URL, pageSizes []int) map[string]any {
	hasMore := opts.Offset+opts.Limit < total
	hasPrev := opts.Offset > 0

	// Last page offset: largest multiple of limit that is < total.
	lastOffset := 0
	if total > opts.Limit {
		lastOffset = ((total - 1) / opts.Limit) * opts.Limit
	}

	totalPages := 1
	if total > 0 {
		totalPages = ((total - 1) / max(opts.Limit, 1)) + 1
	}

	return map[string]any{
		"Total":        total,
		"Limit":        opts.Limit,
		"Offset":       opts.Offset,
		"HasMore":      hasMore,
		"HasPrev":      hasPrev,
		"NextOffset":   opts.Offset + opts.Limit,
		"PrevOffset":   max(0, opts.Offset-opts.Limit),
		"LastOffset":   lastOffset,
		"Page":         (opts.Offset / opts.Limit) + 1,
		"TotalPages":   totalPages,
		"FilterParams": filterParams,
		"ItemCount":    itemCount,
		"PageSizes":    pageSizes,
	}
}

func (ui *UI) pathParam(r *http.Request, name string) string {
	// Chi uses path value context.
	return r.PathValue(name)
}

func (ui *UI) render(w http.ResponseWriter, template string, data map[string]any) {
	ui.renderStatus(w, http.StatusOK, template, data)
}

// renderStatus is render answering with status instead of 200.
func (ui *UI) renderStatus(w http.ResponseWriter, status int, template string, data map[string]any) {
	// For now, render a simple HTML response.
	// This will be replaced with templ templates.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	// GrafanaURL is nav-level chrome shared by the layout template on every
	// page; inject it here rather than in each handler. A handler that
	// already set it (none currently do) is left alone.
	if _, ok := data["GrafanaURL"]; !ok {
		data["GrafanaURL"] = ui.grafanaURL
	}
	if _, ok := data["BasePath"]; !ok {
		data["BasePath"] = ui.basePath
	}
	data["TokenBlessingDev"] = ui.tokenBlessingDev
	// The queue pause banner, for signed-in users (it names worker groups).
	if sess, _ := data["Session"].(*model.Session); sess != nil && ui.store != nil {
		data["QueueBanner"] = ui.queueBanner()
	}
	// The "Worker groups" nav link: for server admins and for users who
	// manage a group in the live policy, when the pages are available (a
	// GroupAdmin is configured). Only the link; the pages ask the group
	// operations, which decide.
	if sess, _ := data["Session"].(*model.Session); sess != nil {
		data["ShowWorkerGroups"] = ui.groups != nil && (sess.IsAdmin() || len(ui.groupPolicy.ManagedGroups(sess.Username)) > 0)
	}

	var buf bytes.Buffer
	if err := renderTemplate(&buf, template, data); err != nil {
		ui.logger.Error("template render failed", "template", template, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(status)
	buf.WriteTo(w)
}

// renderFragment renders a standalone "components/" partial (no layout
// wrapper) for an HTMX fragment-swap response. See renderFragment in
// templates.go for the naming convention.
func (ui *UI) renderFragment(w http.ResponseWriter, template string, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	if _, ok := data["BasePath"]; !ok {
		data["BasePath"] = ui.basePath
	}

	var buf bytes.Buffer
	if err := renderFragment(&buf, template, data); err != nil {
		ui.logger.Error("fragment render failed", "template", template, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	buf.WriteTo(w)
}

func (ui *UI) renderError(w http.ResponseWriter, message string, err error) {
	ui.logger.Error(message, "error", err)
	data := map[string]any{
		"Title":   "Error - GoWe",
		"Message": message,
	}
	w.WriteHeader(http.StatusInternalServerError)
	ui.render(w, "error", data)
}

func (ui *UI) renderNotFound(w http.ResponseWriter, message string) {
	data := map[string]any{
		"Title":   "Not Found - GoWe",
		"Message": message,
	}
	w.WriteHeader(http.StatusNotFound)
	ui.render(w, "error", data)
}
