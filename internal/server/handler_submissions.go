package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/me/gowe/internal/cancelseq"
	"github.com/me/gowe/internal/groupacl"
	"github.com/me/gowe/internal/loadcontents"
	"github.com/me/gowe/internal/scheduler"
	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/internal/tokencheck"
	"github.com/me/gowe/internal/validate"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// maxSubmissionBodyBytes caps the POST /submissions request body (#273): the
// largest stored submission inputs observed in production are ~206 KB, so
// 16 MiB is generous headroom while still bounding worst-case memory use
// from an arbitrarily large body.
const maxSubmissionBodyBytes = 16 << 20

// findNonASCIIRune returns the first rune above U+007F in s, and true, or
// (0, false) if s is entirely ASCII.
func findNonASCIIRune(s string) (rune, bool) {
	for _, r := range s {
		if r > 0x7F {
			return r, true
		}
	}
	return 0, false
}

// validateWorkspacePaths rejects ws:// workspace paths (from inputs' File/
// Directory locations, or outputDestination) containing a non-ASCII
// character: the BV-BRC Workspace API cannot escape one — observed in
// production as Workspace.get_download_url failing on a filename containing
// U+2010 (non-ASCII hyphen) with "Can't escape \x{2010}, try
// uri_escape_utf8() instead" (#267). "#", "%", and "?" are valid ASCII
// workspace path characters with caller-defined semantics and are
// deliberately NOT rejected here. Names the offending input (or
// "output_destination"), the code point, and the basename only — never the
// full path, which may be long or itself sensitive. Returns nil when every
// path is clean.
func validateWorkspacePaths(inputs map[string]any, outputDestination string) *model.APIError {
	for id, v := range inputs {
		// Reuse the scheduler's ws:// walker per top-level input so the
		// error can name which input the bad path came from; FindWSLocations
		// itself is shape-agnostic (files, directories, arrays, nested
		// records) and does not track a path back to a top-level key.
		for _, loc := range scheduler.FindWSLocations(map[string]any{id: v}) {
			if r, bad := findNonASCIIRune(loc.Path); bad {
				base := filepath.Base(loc.Path)
				msg := fmt.Sprintf("input %q: workspace path contains a character (U+%04X) the BV-BRC Workspace API cannot escape: %s", id, r, base)
				return model.NewValidationError(msg, model.FieldError{Field: id, Message: msg})
			}
		}
	}
	// The output destination: ws:// as above, shock:// for form (the same
	// check as the web UI's).
	if err := staging.ValidateOutputDestination(outputDestination); err != nil {
		return model.NewValidationError(err.Error(), model.FieldError{Field: "output_destination", Message: err.Error()})
	}
	return nil
}

// submissionResponse wraps a submission with secrets_state, computed from
// SecretNames/SecretsPurgedAt (model.Submission.SecretsState() is a method,
// not a field, so it is invisible to plain json.Marshal). secret_names,
// secrets_retention, and secrets_purged_at already carry their own json
// tags on model.Submission and need no wrapping; Secrets itself is
// json:"-" and never round-trips through this or any other response type.
// Used everywhere a full submission is serialized: create, get, list.
type submissionResponse struct {
	*model.Submission
	SecretsState string `json:"secrets_state,omitempty"`
	// Warnings carries #273 input-validation field errors when the server
	// is running in warn mode: the submission was accepted as-is (unlike
	// enforce, which rejects with 400), but the values did not match their
	// declared CWL types. Only ever set by handleCreateSubmission.
	Warnings []model.FieldError `json:"warnings,omitempty"`
	// StorageCredential is true in the create answer when a storage_token
	// was stored with the submission (the token itself is never returned).
	// Only ever set by handleCreateSubmission.
	StorageCredential bool `json:"storage_credential,omitempty"`
}

func newSubmissionResponse(sub *model.Submission) *submissionResponse {
	if sub == nil {
		return nil
	}
	sub = sanitizeSubmissionTasks(sub)
	return &submissionResponse{Submission: sub, SecretsState: sub.SecretsState()}
}

// sanitizeSubmissionTasks returns a copy of sub with its embedded Tasks
// (populated by GetSubmission, never by the list/create paths) sanitized via
// sanitizeTaskValueSlice — the same RuntimeHints.Secrets/HTTPCredential
// stripping applied to every other task-serializing surface (C1). Returns
// sub itself, unmodified, when there are no tasks to scrub. sub and its
// original Tasks slice are left untouched either way.
func sanitizeSubmissionTasks(sub *model.Submission) *model.Submission {
	if sub == nil || len(sub.Tasks) == 0 {
		return sub
	}
	out := *sub
	out.Tasks = sanitizeTaskValueSlice(sub.Tasks)
	return &out
}

func newSubmissionListResponse(subs []*model.Submission) []*submissionResponse {
	out := make([]*submissionResponse, len(subs))
	for i, sub := range subs {
		out[i] = newSubmissionResponse(sub)
	}
	return out
}

// requireSubmissionAccess checks whether the given user context has permission
// to access the submission. Admins and unauthenticated contexts (nil) are always
// allowed; regular users may only access their own submissions.
func requireSubmissionAccess(sub *model.Submission, userCtx *UserContext) bool {
	if userCtx == nil || userCtx.User.IsAdmin() {
		return true
	}
	return sub.SubmittedBy == userCtx.User.Username
}

func (s *Server) handleCreateSubmission(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())

	// Bound the request body so an arbitrarily large submission cannot pin
	// unbounded memory while it is JSON-decoded below (#273). Decode returns
	// an error once the limit is exceeded, handled by the existing "Invalid
	// JSON body" 400 path.
	r.Body = http.MaxBytesReader(w, r.Body, maxSubmissionBodyBytes)

	// Get authenticated user context.
	userCtx := UserFromContext(r.Context())
	if userCtx == nil {
		respondError(w, reqID, http.StatusUnauthorized, &model.APIError{
			Code:    model.ErrUnauthorized,
			Message: "authentication required",
		})
		return
	}

	var req struct {
		WorkflowID        string            `json:"workflow_id"`
		Inputs            map[string]any    `json:"inputs"`
		Labels            map[string]string `json:"labels"`
		OutputDestination string            `json:"output_destination"`
		Secrets           map[string]string `json:"secrets"`
		SecretsRetention  string            `json:"secrets_retention"`
		// StorageToken is a service identity's storage credential (its
		// own Shock secret). Present (even empty) = sent.
		StorageToken *string `json:"storage_token"`
		// StorageHost is the one Shock host (host or host:port) the
		// storage credential may be sent to: required with StorageToken,
		// refused without it.
		StorageHost *string `json:"storage_host"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			respondError(w, reqID, http.StatusRequestEntityTooLarge, &model.APIError{
				Code:    model.ErrPayloadTooLarge,
				Message: fmt.Sprintf("request body exceeds the %d byte limit", maxSubmissionBodyBytes),
			})
			return
		}
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: "Invalid JSON body: " + err.Error(),
		})
		return
	}

	// storage_token: accepted only from a service identity (users stage with
	// their provider token, anonymous callers have no principal to own the
	// data). Never logged, never echoed; messages never contain it.
	var storageToken string
	if req.StorageToken != nil {
		if !isServiceCaller(userCtx) {
			s.logger.Warn("submission refused: storage_token from a caller that is not a service identity",
				"user", userCtx.User.Username)
			respondError(w, reqID, http.StatusForbidden, &model.APIError{
				Code:    model.ErrForbidden,
				Message: model.StorageTokenServiceOnly,
			})
			return
		}
		if err := model.ValidateStorageToken(*req.StorageToken); err != nil {
			respondError(w, reqID, http.StatusBadRequest,
				model.NewValidationError(err.Error(), model.FieldError{Field: "storage_token", Message: err.Error()}))
			return
		}
		storageToken = *req.StorageToken
	}
	// storage_host: the one Shock host the storage credential is bound to,
	// normalised like the workers' --shock-host allow-list (lower case,
	// default port dropped). Required with storage_token, refused without.
	var storageHost string
	switch {
	case req.StorageToken != nil && (req.StorageHost == nil || *req.StorageHost == ""):
		respondError(w, reqID, http.StatusBadRequest,
			model.NewValidationError(model.StorageHostRequired, model.FieldError{Field: "storage_host", Message: model.StorageHostRequired}))
		return
	case req.StorageToken == nil && req.StorageHost != nil:
		respondError(w, reqID, http.StatusBadRequest,
			model.NewValidationError(model.StorageHostWithoutToken, model.FieldError{Field: "storage_host", Message: model.StorageHostWithoutToken}))
		return
	case req.StorageToken != nil:
		h, err := staging.NormalizeShockHost(*req.StorageHost)
		if err != nil {
			msg := "storage_host: " + err.Error()
			respondError(w, reqID, http.StatusBadRequest,
				model.NewValidationError(msg, model.FieldError{Field: "storage_host", Message: msg}))
			return
		}
		storageHost = h
	}
	// A shock:// output destination of a submission with a storage token is
	// written with that credential: it must name exactly the storage host.
	if storageToken != "" && staging.IsShockLocation(req.OutputDestination) {
		destHost, err := staging.ShockDestinationHost(req.OutputDestination)
		if err == nil && !staging.SameShockHost(destHost, storageHost) {
			msg := fmt.Sprintf("output_destination names Shock host %q, but the storage credential is bound to %q (storage_host): with a storage_token a shock:// output_destination must name that host", destHost, storageHost)
			respondError(w, reqID, http.StatusBadRequest,
				model.NewValidationError(msg, model.FieldError{Field: "output_destination", Message: msg}))
			return
		}
		// A malformed destination is refused by validateWorkspacePaths below.
	}

	if req.WorkflowID == "" {
		respondError(w, reqID, http.StatusBadRequest,
			model.NewValidationError("missing required field",
				model.FieldError{Field: "workflow_id", Message: "workflow_id is required"}))
		return
	}

	// Reject non-ASCII ws:// workspace paths up front (#267): the BV-BRC
	// Workspace API cannot escape them, so staging would fail later with a
	// confusing service error naming a raw path instead.
	if apiErr := validateWorkspacePaths(req.Inputs, req.OutputDestination); apiErr != nil {
		respondError(w, reqID, http.StatusBadRequest, apiErr)
		return
	}

	// Resolve workflow: try by ID first, fall back to name lookup.
	wf, err := s.resolveWorkflow(r.Context(), req.WorkflowID)
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}
	if wf == nil {
		respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("workflow", req.WorkflowID))
		return
	}

	// Check anonymous restrictions.
	if userCtx.User.IsAnonymous() && s.anonConfig != nil {
		if err := s.validateAnonymousSubmission(wf); err != nil {
			respondError(w, reqID, http.StatusForbidden, &model.APIError{
				Code:    model.ErrForbidden,
				Message: err.Error(),
			})
			return
		}
	}

	// A service identity has no BV-BRC token and may not use the BV-BRC
	// executor (never the server's own account). Dispatch re-checks
	// authoritatively, nested sub-workflows included.
	if isServiceCaller(userCtx) {
		if err := s.validateServiceSubmission(wf); err != nil {
			s.logger.Warn("submission refused: service identity and BV-BRC executor",
				"user", userCtx.User.Username, "workflow_id", wf.ID)
			respondError(w, reqID, http.StatusForbidden, &model.APIError{
				Code:    model.ErrForbidden,
				Message: err.Error(),
			})
			return
		}
	}

	// A service workflow (gowe:Service) never gets the storage credential:
	// refuse a storage_token for one up front (dispatch re-checks).
	if apiErr := tokencheck.ServiceStorageToken(wf, storageToken != ""); apiErr != nil {
		s.logger.Warn("submission refused: storage_token for a service workflow",
			"user", userCtx.User.Username, "workflow_id", wf.ID)
		respondError(w, reqID, http.StatusBadRequest, apiErr)
		return
	}

	// The BV-BRC executor needs the submitter's own token: a caller without
	// a provider token (anonymous, whatever --anonymous-executors says, or
	// any other token-less identity) is refused up front instead of having
	// the task fail at dispatch. The scheduler re-checks authoritatively.
	if userCtx.Token == "" {
		if err := s.validateTokenlessSubmission(wf); err != nil {
			s.logger.Warn("submission refused: BV-BRC executor without a provider token",
				"user", userCtx.User.Username, "workflow_id", wf.ID)
			respondError(w, reqID, http.StatusForbidden, &model.APIError{
				Code:    model.ErrForbidden,
				Message: err.Error(),
			})
			return
		}
	}

	// A shock:// output destination is written with the submitter's own
	// provider token, or by a service identity with its storage_token:
	// never anonymously.
	if err := staging.CheckShockDestinationCaller(req.OutputDestination, userCtx.Token != "", isServiceCaller(userCtx), storageToken != ""); err != nil {
		s.logger.Warn("submission refused: shock:// output_destination without a credential",
			"user", userCtx.User.Username, "workflow_id", wf.ID)
		respondError(w, reqID, http.StatusForbidden, &model.APIError{
			Code:    model.ErrForbidden,
			Message: err.Error(),
		})
		return
	}

	// Worker-group access fast-fail (#261): the groups known now (the
	// worker_group label and the stored steps' hints) must all be allowed
	// for the submitter. Dispatch re-checks authoritatively, including
	// nested sub-workflows.
	if err := s.groupPolicy.Check(userCtx.User.Username, groupacl.SubmissionGroups(req.Labels, wf.Steps)); err != nil {
		s.logger.Warn("submission refused: worker group not allowed",
			"user", userCtx.User.Username, "workflow_id", wf.ID, "error", err)
		respondError(w, reqID, http.StatusForbidden, &model.APIError{
			Code:    model.ErrForbidden,
			Message: err.Error(),
		})
		return
	}

	// Server host executor fast-fail: only admins (and the anonymous user,
	// as --anonymous-executors allows) may run steps on the server host.
	// Dispatch re-checks authoritatively, including nested sub-workflows.
	if err := s.CheckHostExecutors(userCtx.User.Username, wf); err != nil {
		s.logger.Warn("submission refused: server host executor not allowed",
			"user", userCtx.User.Username, "workflow_id", wf.ID)
		respondError(w, reqID, http.StatusForbidden, &model.APIError{
			Code:    model.ErrForbidden,
			Message: err.Error(),
		})
		return
	}

	// Provider-token policy fast-fail (SPECIFICATION.md §13.5): every step
	// whose tool requests the user's token must be admin-blessed, byte for
	// byte as it will run. Dispatch re-checks authoritatively.
	tokenErr, tokenWarnings := s.checkTokenRequests(r.Context(), wf, req.Inputs, req.Labels, userCtx.Token != "")
	if tokenErr != nil {
		respondError(w, reqID, http.StatusBadRequest, tokenErr)
		return
	}

	// Anonymous submissions never carry secrets. A submission's secrets are
	// scoped to its submitter (owner/admin-only purge, retention tied to
	// the submitting identity); the anonymous identity is shared by every
	// unauthenticated caller in --allow-anonymous deployments, so there is
	// no principal to scope that access to. Refuse up front — mirroring how
	// delegated provider tokens are handled, secrets are a credential and
	// anonymous submissions carry none today.
	if userCtx.User.IsAnonymous() {
		declaresSecretInput := false
		for _, id := range wf.SecretInputs {
			if _, ok := req.Inputs[id]; ok {
				declaresSecretInput = true
				break
			}
		}
		if len(req.Secrets) > 0 || declaresSecretInput {
			respondError(w, reqID, http.StatusForbidden, &model.APIError{
				Code:    model.ErrForbidden,
				Message: "anonymous submissions may not include secrets; authenticate first",
			})
			return
		}
	}

	// Input validation (#273): validate submitted inputs against the
	// workflow's declared CWL types, re-parsed fresh from the stored RawCWL
	// (never persisted), BEFORE the dry-run branch and before secret
	// stripping below (which replaces declared-secret values with a
	// placeholder) — so validation always sees the real submitted value. A
	// parse failure of our own is logged and treated as "could not
	// validate", never as a rejection.
	inputValidationMode := s.inputValidation.Effective()
	var inputValidationErrs []model.FieldError
	if inputValidationMode != validate.ModeOff {
		var verr error
		inputValidationErrs, verr = validate.SubmissionInputs([]byte(wf.RawCWL), wf.SecretInputs, req.Inputs, validate.Options{})
		if verr != nil {
			s.logger.Warn("input validation: could not parse workflow CWL", "workflow_id", wf.ID, "workflow", wf.Name, "error", verr)
			inputValidationErrs = nil
		}
	}

	// Dry-run: validate without creating a submission. Field errors from
	// input validation are reported (in every mode, including warn — dry-run
	// is diagnostic) but never block the dry-run response itself.
	if r.URL.Query().Get("dry_run") == "true" {
		report := s.buildDryRunReport(wf, req.Inputs)
		if len(inputValidationErrs) > 0 {
			errs, _ := report["errors"].([]map[string]string)
			for _, fe := range inputValidationErrs {
				msg := fe.Message
				if fe.Path != "" {
					msg = fe.Path + ": " + msg
				}
				errs = append(errs, map[string]string{
					"field":   "inputs." + fe.Field,
					"message": msg,
				})
			}
			report["errors"] = errs
			report["inputs_valid"] = false
			report["valid"] = false
		}
		respondOK(w, reqID, report)
		return
	}

	if inputValidationMode == validate.ModeEnforce && len(inputValidationErrs) > 0 {
		details := make([]model.FieldError, len(inputValidationErrs))
		for i, fe := range inputValidationErrs {
			details[i] = model.FieldError{Field: "inputs." + fe.Field, Path: fe.Path, Message: fe.Message}
		}
		respondError(w, reqID, http.StatusBadRequest,
			model.NewValidationError(validate.SummarizeErrors(inputValidationErrs), details...))
		return
	}

	if err := model.ValidateSecrets(req.Secrets); err != nil {
		respondError(w, reqID, http.StatusBadRequest,
			model.NewValidationError(err.Error()))
		return
	}

	// secrets_retention: empty means "use the server default"
	// (--secrets-retention, see server.WithSecretsRetention); an explicit
	// value (including "keep", used by dev/demo tenants for reproducible
	// debugging) always wins. Persist the normalized String() form so later
	// reads never have to re-parse a client-supplied spelling.
	retentionStr := req.SecretsRetention
	if retentionStr == "" {
		retentionStr = s.secretsRetention.String()
	}
	retentionPolicy, err := model.ParseSecretsRetention(retentionStr)
	if err != nil {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: err.Error(),
		})
		return
	}

	// SecretNameForInput derives a name by collapsing every character
	// outside [A-Z0-9] to '_', so distinct input ids (e.g. "pw-1" and
	// "pw_1") — or an input id and a user-supplied secrets key — can
	// collide on the same derived name. Detect that up front, before
	// mutating req.Secrets/req.Inputs below, and refuse the submission
	// rather than let one value silently overwrite another (#260 M12).
	derivedFrom := make(map[string]string, len(wf.SecretInputs)) // derived name -> input id that claimed it
	for _, id := range wf.SecretInputs {
		if _, ok := req.Inputs[id]; !ok {
			continue // optional input, not supplied: nothing to derive.
		}
		derived := model.SecretNameForInput(id)
		if other, taken := derivedFrom[derived]; taken {
			msg := fmt.Sprintf("declared secret inputs %q and %q both derive secret name %q",
				other, id, derived)
			respondError(w, reqID, http.StatusBadRequest,
				model.NewValidationError(msg, model.FieldError{Field: id, Message: msg}))
			return
		}
		derivedFrom[derived] = id
		if _, exists := req.Secrets[derived]; exists {
			msg := fmt.Sprintf("declared secret input %q derives secret name %q, which is also a key in the supplied secrets map",
				id, derived)
			respondError(w, reqID, http.StatusBadRequest,
				model.NewValidationError(msg, model.FieldError{Field: id, Message: msg}))
			return
		}
	}

	// cwltool:Secrets stripping: move the value of every workflow input
	// declared secret out of req.Inputs and into the submission's secrets
	// store, replacing it with the shared placeholder, BEFORE Inputs /
	// SubmittedInputs are captured below. A declared-but-absent input
	// (optional input, not supplied) is left alone. See
	// pkg/model.SecretNameForInput for the key the worker derives back.
	secrets := req.Secrets
	for _, id := range wf.SecretInputs {
		v, ok := req.Inputs[id]
		if !ok {
			continue
		}
		strVal, isStr := v.(string)
		if !isStr {
			respondError(w, reqID, http.StatusBadRequest,
				model.NewValidationError("declared secret input must be a string value",
					model.FieldError{Field: id, Message: "input is declared secret via cwltool:Secrets and must be a string"}))
			return
		}
		if secrets == nil {
			secrets = map[string]string{}
		}
		secrets[model.SecretNameForInput(id)] = strVal
		req.Inputs[id] = model.SecretInputPlaceholder
	}

	var secretNames []string
	for name := range secrets {
		secretNames = append(secretNames, name)
	}
	sort.Strings(secretNames)

	now := time.Now().UTC()
	sub := &model.Submission{
		ID:                "sub_" + uuid.New().String(),
		WorkflowID:        wf.ID,
		WorkflowName:      wf.Name,
		State:             model.SubmissionStatePending,
		Inputs:            loadcontents.StripUnavailableMap(req.Inputs), // a mark is never taken from a client
		Outputs:           map[string]any{},
		Labels:            req.Labels,
		SubmittedBy:       userCtx.User.Username,
		UserToken:         userCtx.Token,
		TokenExpiry:       userCtx.Expiry,
		AuthProvider:      string(userCtx.Provider),
		StorageToken:      storageToken,
		StorageHost:       storageHost,
		OutputDestination: req.OutputDestination,
		CreatedAt:         now,
		Secrets:           secrets,
		SecretNames:       secretNames,
		SecretsRetention:  retentionPolicy.String(),
	}
	if sub.Inputs == nil {
		sub.Inputs = map[string]any{}
	}
	if sub.Labels == nil {
		sub.Labels = map[string]string{}
	}

	// Materialize file literals in submission inputs.
	// CWL file literals are File objects with "contents" but no path/location.
	// These must be written to temp files before execution: into the
	// submission's own private literal directory (a root of its server file
	// policy), never a directory shared between submitters.
	if err := scheduler.MaterializeInputLiterals(sub.ID, sub.Inputs); err != nil {
		s.logger.Warn("materialize file literal", "submission_id", sub.ID, "error", err)
	}

	if err := s.store.CreateSubmission(r.Context(), sub); err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}

	// Create a StepInstance for each workflow step (3-level state architecture).
	// StepInstances track step lifecycle; Tasks are created later by the scheduler
	// when a step is dispatched.
	// CreatedAt is staggered by one nanosecond per step: steps are read back
	// ORDER BY created_at, and PostgreSQL returns rows with equal keys in no
	// particular order, so equal timestamps would lose the workflow order.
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
	if err := s.store.BatchCreateStepInstances(r.Context(), stepInstances); err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}

	s.logger.Info("submission created", "id", sub.ID, "workflow_id", wf.ID, "steps", len(wf.Steps))

	// Tasks is empty for a newly created submission (tasks are created later
	// by the scheduler), but set it to a non-nil slice for clean JSON output.
	sub.Tasks = []model.Task{}

	resp := newSubmissionResponse(sub)
	// The echo older servers never send: the CLI fails without it when it
	// sent a storage_token (an older server would silently drop it).
	resp.StorageCredential = sub.StorageToken != ""
	if len(tokenWarnings) > 0 {
		resp.Warnings = append(resp.Warnings, tokenWarnings...)
		for _, tw := range tokenWarnings {
			s.logger.Warn("DEV MODE: submission accepted with an unblessed token-requesting tool", "id", sub.ID, "workflow", wf.Name, "detail", tw.Message)
		}
	}

	// warn mode (#273): the submission was accepted despite type mismatches
	// (enforce already returned 400 above, off never populated
	// inputValidationErrs) — surface a warning on the response, log a
	// structured line naming only the fields (never values), and record one
	// metric observation per distinct input.
	if inputValidationMode == validate.ModeWarn && len(inputValidationErrs) > 0 {
		details := make([]model.FieldError, len(inputValidationErrs))
		fields := make([]string, len(inputValidationErrs))
		seen := make(map[string]bool, len(inputValidationErrs))
		for i, fe := range inputValidationErrs {
			details[i] = model.FieldError{Field: "inputs." + fe.Field, Path: fe.Path, Message: fe.Message}
			fields[i] = fe.Field
			if !seen[fe.Field] {
				seen[fe.Field] = true
				s.metrics.IncInputValidationFailure(wf.Name, fe.Field, string(inputValidationMode))
			}
		}
		resp.Warnings = details
		s.logger.Warn("submission accepted with input validation warnings",
			"id", sub.ID, "workflow_id", wf.ID, "workflow", wf.Name, "fields", fields)
	}

	respondCreated(w, reqID, resp)
}

func (s *Server) handleListSubmissions(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())

	opts := parseListOptions(r)

	// Child submissions (scatter/sub-workflow fan-out) are hidden by default
	// so a 64-shard run does not flood the listing; pass include_children=true
	// to see them.
	opts.ExcludeChildren = r.URL.Query().Get("include_children") != "true"

	// Non-admin users only see their own submissions.
	userCtx := UserFromContext(r.Context())
	if userCtx != nil && !userCtx.User.IsAdmin() {
		opts.SubmittedBy = userCtx.User.Username
	}

	if opts.WorkflowID != "" {
		// workflow_id may be an exact workflow ID (single version — keep
		// current single-version semantics) or a workflow name (which is not
		// unique: re-registering under the same name creates a new ID/row).
		// Resolve by ID only; if that fails, filter by name so submissions
		// across every version sharing that name are returned. Do not use
		// resolveWorkflow/GetWorkflowByName here — that resolves a name to a
		// single newest ID and would silently drop older submissions.
		if wf, err := s.store.GetWorkflow(r.Context(), opts.WorkflowID); err == nil && wf != nil {
			opts.WorkflowID = wf.ID
		} else {
			opts.WorkflowName = opts.WorkflowID
			opts.WorkflowID = ""
		}
	}

	subs, total, err := s.store.ListSubmissions(r.Context(), opts)
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}

	// Compute task summaries in a single batch query.
	if len(subs) > 0 {
		ids := make([]string, len(subs))
		for i, sub := range subs {
			ids[i] = sub.ID
		}
		if summaries, err := s.store.GetTaskSummaries(r.Context(), ids); err == nil {
			for _, sub := range subs {
				if ts, ok := summaries[sub.ID]; ok {
					sub.TaskSummary = ts
				}
			}
		}
	}

	respondList(w, reqID, newSubmissionListResponse(subs), &model.Pagination{
		Total:   total,
		Limit:   opts.Limit,
		Offset:  opts.Offset,
		HasMore: opts.Offset+opts.Limit < total,
	})
}

func (s *Server) handleGetSubmission(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	id := chi.URLParam(r, "id")

	sub, err := s.store.GetSubmission(r.Context(), id)
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}
	if sub == nil {
		respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("submission", id))
		return
	}

	// Ownership check: non-admin users can only view their own submissions.
	userCtx := UserFromContext(r.Context())
	if !requireSubmissionAccess(sub, userCtx) {
		respondError(w, reqID, http.StatusForbidden, &model.APIError{
			Code: model.ErrForbidden, Message: "access denied: you can only access your own submissions",
		})
		return
	}

	// Compute task summary via aggregate query.
	if summaries, err := s.store.GetTaskSummaries(r.Context(), []string{sub.ID}); err == nil {
		if ts, ok := summaries[sub.ID]; ok {
			sub.TaskSummary = ts
		}
	}

	respondOK(w, reqID, newSubmissionResponse(sub))
}

func (s *Server) handleCancelSubmission(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	id := chi.URLParam(r, "id")

	sub, err := s.store.GetSubmission(r.Context(), id)
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}
	if sub == nil {
		respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("submission", id))
		return
	}

	// Ownership check: non-admin users can only cancel their own submissions.
	userCtx := UserFromContext(r.Context())
	if !requireSubmissionAccess(sub, userCtx) {
		respondError(w, reqID, http.StatusForbidden, &model.APIError{
			Code: model.ErrForbidden, Message: "access denied: you can only access your own submissions",
		})
		return
	}

	if !sub.State.CanTransitionTo(model.SubmissionStateCancelled) {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrValidation,
			Message: "cannot cancel submission in state " + string(sub.State),
		})
		return
	}

	now := time.Now().UTC()
	sub.State = model.SubmissionStateCancelled
	sub.CompletedAt = &now

	// The full cancel sequence (persist, cancel non-terminal steps/tasks,
	// synchronous descendant fan-out, metrics) is shared with the web UI's
	// cancel handler via internal/cancelseq — see that package's doc comment
	// for why it's the seam (closes #185: the UI handler used to skip all of
	// this). Fan-out is a belt over the scheduler's braces:
	// CancelNonTerminalTasks deliberately excludes subworkflow proxies so
	// the scheduler's per-tick reconciliation can cascade the cancel one
	// nesting level per tick — but that leaves children RUNNING until the
	// scheduler gets around to them. Cancelling them here, at cancel-accept
	// time, means workers see the kill signal on their next heartbeat even
	// if the scheduler is slow or stopped. Every write is CAS, so this is
	// idempotent against a concurrently-running scheduler cascade (and vice
	// versa).
	result, err := cancelseq.Run(r.Context(), s.store, s.metrics, s.logger, sub, now)
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}

	// A RUNNING service with a stop request stays RUNNING until its worker
	// confirms: it is in services_stopping, neither cancelled nor completed.
	respondOK(w, reqID, map[string]any{
		"id":                      sub.ID,
		"state":                   sub.State,
		"steps_cancelled":         result.StepsCancelled,
		"tasks_cancelled":         result.TasksCancelled,
		"services_stopping":       result.ServicesStopping,
		"tasks_already_completed": max(0, len(sub.Tasks)-result.TasksCancelled-result.ServicesStopping),
		"children_cancelled":      result.ChildrenCancelled,
	})
}

// cancelDescendantSubmissions is a thin wrapper around
// cancelseq.CancelDescendants, kept so existing tests that exercise the
// descendant fan-out directly (bypassing the HTTP handler) don't need to
// import internal/cancelseq themselves.
func (s *Server) cancelDescendantSubmissions(ctx context.Context, submissionID string, now time.Time, visited map[string]bool) int {
	return cancelseq.CancelDescendants(ctx, s.store, s.metrics, s.logger, submissionID, now, visited)
}

// hasActiveChildSubmissions reports whether any child submission spawned by the
// given submission's subworkflow proxy tasks (recursively, any depth) is still
// non-terminal. The visited set guards against cycles.
func (s *Server) hasActiveChildSubmissions(ctx context.Context, submissionID string, visited map[string]bool) (bool, error) {
	if visited[submissionID] {
		return false, nil
	}
	visited[submissionID] = true

	tasks, err := s.store.ListTasksBySubmission(ctx, submissionID)
	if err != nil {
		return false, fmt.Errorf("list tasks for %s: %w", submissionID, err)
	}
	for _, task := range tasks {
		if task.ExecutorType != model.ExecutorTypeSubworkflow {
			continue
		}
		children, err := s.store.GetChildSubmissions(ctx, task.ID)
		if err != nil {
			return false, fmt.Errorf("list children of task %s: %w", task.ID, err)
		}
		for _, child := range children {
			if !child.State.IsTerminal() {
				return true, nil
			}
			active, err := s.hasActiveChildSubmissions(ctx, child.ID, visited)
			if err != nil {
				return false, err
			}
			if active {
				return true, nil
			}
		}
	}
	return false, nil
}

// submissionTreeForCleanup returns the ids whose server staging directories
// (serverfs.RemoveSubmissionDirs) go with sub when it is deleted: sub and
// its descendants for a top-level submission, none for a child one (its
// files may be outputs of its ancestors). Read before the delete, which
// removes the proxy tasks that lead to the children.
func (s *Server) submissionTreeForCleanup(ctx context.Context, sub *model.Submission) []string {
	if sub.ParentTaskID != "" {
		return nil
	}
	ids, err := store.SubmissionTreeIDs(ctx, s.store, sub.ID)
	if err != nil {
		s.logger.Warn("delete submission: list child submissions", "submission_id", sub.ID, "error", err)
		return []string{sub.ID}
	}
	return ids
}

// removeSubmissionDirs removes the server staging directories of ids.
func removeSubmissionDirs(logger *slog.Logger, ids []string) {
	if len(ids) == 0 {
		return
	}
	if err := serverfs.RemoveSubmissionDirs(ids...); err != nil {
		logger.Warn("delete submission: remove staging directories", "submission_id", ids[0], "error", err)
	}
}

func (s *Server) handleDeleteSubmission(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	id := chi.URLParam(r, "id")

	sub, err := s.store.GetSubmission(r.Context(), id)
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}
	if sub == nil {
		respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("submission", id))
		return
	}

	// Deletion is a permanent, cascading operation (unlike the reversible cancel),
	// so require an authenticated, non-anonymous principal: in --allow-anonymous
	// mode all callers share the anonymous identity, and requireSubmissionAccess
	// treats a nil/anonymous context as authorized — acceptable for read/cancel
	// but not for an irreversible delete of another user's submission.
	userCtx := UserFromContext(r.Context())
	if userCtx == nil || userCtx.User == nil || userCtx.User.IsAnonymous() {
		respondError(w, reqID, http.StatusForbidden, &model.APIError{
			Code: model.ErrForbidden, Message: "deleting a submission requires authentication",
		})
		return
	}
	// Ownership check: non-admin users can only delete their own submissions.
	if !requireSubmissionAccess(sub, userCtx) {
		respondError(w, reqID, http.StatusForbidden, &model.APIError{
			Code: model.ErrForbidden, Message: "access denied: you can only access your own submissions",
		})
		return
	}

	// Deleting the rows would also delete any subworkflow proxy tasks — the
	// scheduler's only handle for cascading a cancel to child submissions. If
	// active children exist (at any nesting depth), refuse: cancel first and
	// let the cascade finish, then delete.
	if active, err := s.hasActiveChildSubmissions(r.Context(), id, map[string]bool{}); err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	} else if active {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrConflict,
			Message: "submission has active child submissions; cancel it and wait for them to finish before deleting",
		})
		return
	}

	// A running service holds its worker's GPUs until the worker reports it
	// stopped; deleting the rows would never tell the worker to stop it and
	// would drop its charges. Refuse here before anything is changed. The
	// store's delete refuses too, for a service checked out after this check;
	// the cancel below has then already been applied, so it is completed
	// (see DeleteSubmission's refusal below) rather than left half done.
	if running, err := s.store.HasRunningService(r.Context(), id); err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	} else if running {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code: model.ErrConflict, Message: store.ErrSubmissionHasRunningService.Error(),
		})
		return
	}

	treeIDs := s.submissionTreeForCleanup(r.Context(), sub)

	// Cancel any in-flight work before deleting rows so workers see the
	// cancellation on their next poll rather than reporting to a missing task.
	now := time.Now().UTC()
	stepsCancelled, _ := s.store.CancelNonTerminalSteps(r.Context(), id, now)
	tasksCancelled, _ := s.store.CancelNonTerminalTasks(r.Context(), id, now)

	if err := s.store.DeleteSubmission(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrSubmissionHasRunningService) {
			// A service was checked out after the check above, and the
			// cancel above has already skipped the other steps and tasks
			// and asked the service to stop. Complete the cancel (the
			// submission becomes CANCELLED, descendants are handled) so it
			// is not left half-cancelled, e.g. completing once the service
			// ends, then refuse the delete.
			sub.State = model.SubmissionStateCancelled
			sub.CompletedAt = &now
			if _, err := cancelseq.Run(r.Context(), s.store, s.metrics, s.logger, sub, now); err != nil {
				s.logger.Error("delete refused: cancel submission", "submission_id", id, "error", err)
			}
			// The cancel applies only to a submission still active: say what
			// the submission really is now (another writer may have ended it
			// first), not what the cancel meant it to be.
			after, err := s.store.GetSubmission(r.Context(), id)
			if err != nil {
				respondError(w, reqID, http.StatusInternalServerError,
					&model.APIError{Code: model.ErrInternal, Message: err.Error()})
				return
			}
			if after == nil {
				respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("submission", id))
				return
			}
			respondError(w, reqID, http.StatusConflict, &model.APIError{
				Code: model.ErrConflict, Message: store.DeleteRefusedMessage(after.State),
			})
			return
		}
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}

	removeSubmissionDirs(s.logger, treeIDs)

	respondOK(w, reqID, map[string]any{
		"id":              id,
		"deleted":         true,
		"steps_cancelled": stepsCancelled,
		"tasks_cancelled": tasksCancelled,
	})
}

func (s *Server) handleRetrySubmission(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	id := chi.URLParam(r, "id")

	sub, err := s.store.GetSubmission(r.Context(), id)
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}
	if sub == nil {
		respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("submission", id))
		return
	}

	// Ownership check: non-admin users can only retry their own submissions.
	userCtx := UserFromContext(r.Context())
	if !requireSubmissionAccess(sub, userCtx) {
		respondError(w, reqID, http.StatusForbidden, &model.APIError{
			Code: model.ErrForbidden, Message: "access denied: you can only access your own submissions",
		})
		return
	}

	if sub.State != model.SubmissionStateFailed {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrValidation,
			Message: "cannot retry submission in state " + string(sub.State) + "; only FAILED submissions can be retried",
		})
		return
	}

	// A service (gowe:Service) is never re-run: its submission is submitted
	// again instead. Decided first from the submission's own tasks (any task
	// stored as a service), whatever the workflow holds now (it may have been
	// replaced or deleted since); then from the workflow, for a submission
	// whose service task was never created.
	tasks, err := s.store.ListTasksBySubmission(r.Context(), sub.ID)
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}
	for _, t := range tasks {
		if t.IsService {
			respondError(w, reqID, http.StatusConflict, &model.APIError{
				Code:    model.ErrConflict,
				Message: model.ServiceNotRerun,
			})
			return
		}
	}

	wf, err := s.store.GetWorkflow(r.Context(), sub.WorkflowID)
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}
	if _, isService, _ := model.ValidateServiceWorkflow(wf); isService {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrConflict,
			Message: model.ServiceNotRerun,
		})
		return
	}

	// A retry re-runs the submission for its submitter: a service identity
	// (the caller or the submitter) may not use the BV-BRC executor, and
	// neither may a retry by a caller without a provider token or of a
	// submission that carries none, as at creation. Dispatch re-checks
	// authoritatively.
	serviceRetry := isServiceCaller(userCtx) || model.IsServiceUsername(sub.SubmittedBy)
	tokenlessRetry := userCtx == nil || userCtx.Token == "" || sub.UserToken == ""
	if serviceRetry || tokenlessRetry {
		if wf == nil {
			respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("workflow", sub.WorkflowID))
			return
		}
		check := s.validateTokenlessSubmission
		if serviceRetry {
			check = s.validateServiceSubmission
		}
		if err := check(wf); err != nil {
			respondError(w, reqID, http.StatusForbidden, &model.APIError{
				Code:    model.ErrForbidden,
				Message: err.Error(),
			})
			return
		}
	}

	// Secrets purged (retention sweep or manual DELETE .../secrets) means the
	// scheduler has nothing to re-attach to the retried tasks: refuse rather
	// than silently run without them. Resubmitting (with secrets again) is
	// the supported path.
	// The storage credential purged with them (StorageTokenPurgedAt) is
	// named too. A storage token cleared alone (the retention rule for
	// "keep") does not purge the secrets: that retry goes ahead, and the
	// scheduler fails its Shock tasks with model.StorageCredentialMissing.
	if sub.SecretsState() == "purged" {
		msg := "secrets purged; resubmit with secrets"
		if sub.StorageTokenPurgedAt != nil {
			msg = "secrets purged, including the storage credential (storage_token); resubmit with secrets and with storage_token and storage_host"
		}
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrConflict,
			Message: msg,
		})
		return
	}

	// A PRESTAGE_FAILED submission (#267), or any submission whose inputs
	// still carry unstaged ws:// locations while server-side staging is
	// configured, must re-run pre-staging before it dispatches again —
	// otherwise the scheduler would re-dispatch the same ws:// inputs, which
	// fails identically (workers never get the credential to stage them
	// themselves in server-staging mode; see addUserToken). Route it back
	// through PENDING with the pre-stage markers reset so
	// prestageWorkspaceInputs picks it up fresh, instead of RUNNING.
	needsRestage := sub.Error != nil && sub.Error.Code == scheduler.PrestageFailedCode
	if !needsRestage && s.serverSideStaging {
		needsRestage = len(scheduler.FindWSLocations(sub.Inputs)) > 0
	}

	sub.Error = nil
	sub.CompletedAt = nil
	sub.OutputState = ""
	if needsRestage {
		sub.State = model.SubmissionStatePending
		sub.PrestageStartedAt = nil
		sub.PrestageCompletedAt = nil
	} else {
		// Reset the submission to RUNNING so the scheduler picks it up.
		sub.State = model.SubmissionStateRunning
	}

	if err := s.store.UpdateSubmission(r.Context(), sub); err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}

	// Batch-reset FAILED steps and tasks.
	stepsReset, err := s.store.ResetFailedSteps(r.Context(), sub.ID)
	if err != nil {
		s.logger.Error("retry: reset failed steps", "submission_id", sub.ID, "error", err)
	}
	tasksReset, err := s.store.ResetFailedTasks(r.Context(), sub.ID)
	if err != nil {
		s.logger.Error("retry: reset failed tasks", "submission_id", sub.ID, "error", err)
	}

	s.logger.Info("submission retried",
		"id", sub.ID,
		"steps_reset", stepsReset,
		"tasks_reset", tasksReset,
	)

	respondOK(w, reqID, map[string]any{
		"id":          sub.ID,
		"state":       sub.State,
		"steps_reset": stepsReset,
		"tasks_reset": tasksReset,
	})
}

// handleDeleteSubmissionSecrets implements DELETE /api/v1/submissions/{id}/secrets:
// an owner/admin-only manual purge of a submission's secret values (the
// "manual" row of the retention table — see pkg/model.SecretsRetentionPolicy
// and the scheduler's retention sweep for the automatic policies). Purges
// this submission and, recursively, every descendant child submission
// reached through its sub-workflow proxy tasks, so a re-delivered secret
// cannot survive in a nested child after the parent's is gone.
func (s *Server) handleDeleteSubmissionSecrets(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	id := chi.URLParam(r, "id")

	sub, err := s.store.GetSubmission(r.Context(), id)
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}
	if sub == nil {
		respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("submission", id))
		return
	}

	// Ownership check: non-admin users can only purge their own submissions.
	userCtx := UserFromContext(r.Context())
	if !requireSubmissionAccess(sub, userCtx) {
		respondError(w, reqID, http.StatusForbidden, &model.APIError{
			Code: model.ErrForbidden, Message: "access denied: you can only access your own submissions",
		})
		return
	}

	// A storage credential is purged by the same route, also on a
	// submission that has no other secret.
	if sub.SecretsState() != "present" && sub.StorageToken == "" {
		respondError(w, reqID, http.StatusNotFound, &model.APIError{
			Code:    model.ErrNotFound,
			Message: "submission has no secrets to purge",
		})
		return
	}

	// A purge while the submission is still non-terminal would delete the
	// secrets a running task depends on out from under it (and, before H2,
	// the scheduler's terminal scrub would never even fire to leave a
	// task-row copy behind — this guard closes that window entirely). The
	// retention sweep never sees a non-terminal submission in the first
	// place (ListSubmissionsWithSecretsForRetention only returns terminal
	// rows), so this only affects the manual DELETE path.
	if !sub.State.IsTerminal() {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrConflict,
			Message: "submission is not terminal; cancel it first or wait for completion",
		})
		return
	}

	now := time.Now().UTC()
	purged, err := s.purgeSecretsCascade(r.Context(), sub.ID, now, map[string]bool{})
	if err != nil {
		respondError(w, reqID, http.StatusInternalServerError,
			&model.APIError{Code: model.ErrInternal, Message: err.Error()})
		return
	}

	hadStorageToken := sub.StorageToken != ""
	sub.Secrets = nil
	sub.StorageToken = ""
	sub.StorageHost = ""
	sub.SecretsPurgedAt = &now

	s.logger.Info("submission secrets purged", "id", sub.ID, "names", len(sub.SecretNames),
		"storage_credential", hadStorageToken, "submissions_purged", purged)

	respondOK(w, reqID, map[string]any{
		"id":                 sub.ID,
		"secrets_state":      sub.SecretsState(),
		"secret_names":       sub.SecretNames,
		"secrets_retention":  sub.SecretsRetention,
		"secrets_purged_at":  sub.SecretsPurgedAt,
		"submissions_purged": purged,
	})
}

// purgeSecretsCascade purges secret values for the submission id and every
// descendant child submission reachable through its subworkflow proxy tasks
// (any nesting depth), following the same task -> GetChildSubmissions link
// hasActiveChildSubmissions/cancelseq use. store.PurgeSubmissionSecrets is a
// no-op on a submission that already has no secret value (already NULL), so
// purging every descendant unconditionally is safe and sidesteps
// GetChildSubmissions' lean column set (it does not load secret metadata,
// so child.SecretsState() would be unreliable here). visited guards against
// cycles; returns the number of submissions purged (including id itself).
func (s *Server) purgeSecretsCascade(ctx context.Context, id string, now time.Time, visited map[string]bool) (int, error) {
	if visited[id] {
		return 0, nil
	}
	visited[id] = true

	if err := s.store.PurgeSubmissionSecrets(ctx, id, now); err != nil {
		return 0, fmt.Errorf("purge submission %s: %w", id, err)
	}
	// PurgeSubmissionSecrets only clears the submissions row; the per-task
	// subset of secrets delivered to this submission's tasks lives in
	// tasks.runtime_hints and survives it untouched otherwise (#260 H3).
	if _, err := s.store.ScrubTaskSecretsForSubmission(ctx, id); err != nil {
		return 0, fmt.Errorf("scrub task secrets for submission %s: %w", id, err)
	}
	count := 1

	tasks, err := s.store.ListTasksBySubmission(ctx, id)
	if err != nil {
		return count, fmt.Errorf("list tasks for %s: %w", id, err)
	}
	for _, task := range tasks {
		if task.ExecutorType != model.ExecutorTypeSubworkflow {
			continue
		}
		children, err := s.store.GetChildSubmissions(ctx, task.ID)
		if err != nil {
			return count, fmt.Errorf("list children of task %s: %w", task.ID, err)
		}
		for _, child := range children {
			n, err := s.purgeSecretsCascade(ctx, child.ID, now, visited)
			count += n
			if err != nil {
				return count, err
			}
		}
	}
	return count, nil
}

// buildDryRunReport validates a workflow and inputs without creating a submission.
func (s *Server) buildDryRunReport(wf *model.Workflow, inputs map[string]any) map[string]any {
	var errors []map[string]string
	var warnings []map[string]string

	if inputs == nil {
		inputs = map[string]any{}
	}

	// --- Input validation ---
	inputsValid := true
	provided := make(map[string]bool, len(inputs))
	for k := range inputs {
		provided[k] = true
	}

	// Check for missing required inputs.
	for _, inp := range wf.Inputs {
		if inp.Required && inp.Default == nil {
			if !provided[inp.ID] {
				inputsValid = false
				errors = append(errors, map[string]string{
					"field":   "inputs." + inp.ID,
					"message": "required input " + inp.ID + " is missing",
				})
			}
		}
		delete(provided, inp.ID)
	}

	// Check for unknown inputs.
	for k := range provided {
		warnings = append(warnings, map[string]string{
			"field":   "inputs." + k,
			"message": "unknown input " + k + " (not declared in workflow)",
		})
	}

	// Warn about Directory inputs that look like they may not exist.
	for _, inp := range wf.Inputs {
		baseType := strings.TrimSuffix(inp.Type, "?")
		if baseType != "Directory" {
			continue
		}
		val, _ := inputs[inp.ID].(string)
		if val == "" {
			continue
		}
		// Bare string without scheme — likely a workspace path; warn if it
		// doesn't start with / (common typo).
		if !strings.HasPrefix(val, "/") && !strings.Contains(val, "://") {
			warnings = append(warnings, map[string]string{
				"field":   "inputs." + inp.ID,
				"message": "Directory path " + val + " does not start with / or contain a scheme",
			})
		}
	}

	// --- Step analysis ---
	steps := make([]map[string]any, 0, len(wf.Steps))
	executorSet := make(map[model.ExecutorType]bool)

	for _, step := range wf.Steps {
		execType := model.ExecutorTypeLocal
		// Executor selection: force > hint > auto-promote > default > local.
		if s.config.ForceExecutor != "" {
			execType = model.ExecutorType(s.config.ForceExecutor)
		} else if step.Hints != nil && step.Hints.ExecutorType != "" && step.Hints.ExecutorType != model.ExecutorTypeContainer {
			execType = step.Hints.ExecutorType
		} else if step.Hints != nil && step.Hints.DockerImage != "" {
			execType = model.ExecutorTypeWorker
		} else if s.config.DefaultExecutor != "" {
			execType = model.ExecutorType(s.config.DefaultExecutor)
		}
		executorSet[execType] = true

		available := s.registry != nil && s.registry.Has(execType)
		if !available {
			errors = append(errors, map[string]string{
				"field":   "steps." + step.ID,
				"message": "executor " + string(execType) + " is not available",
			})
		}

		stepInfo := map[string]any{
			"id":                 step.ID,
			"executor_type":      string(execType),
			"depends_on":         step.DependsOn,
			"executor_available": available,
		}
		if step.Hints != nil && step.Hints.BVBRCAppID != "" {
			stepInfo["bvbrc_app_id"] = step.Hints.BVBRCAppID
		}
		steps = append(steps, stepInfo)
	}

	// --- Execution order (topological sort from DependsOn) ---
	order := topoSort(wf.Steps)
	dagAcyclic := len(order) == len(wf.Steps)
	if !dagAcyclic {
		errors = append(errors, map[string]string{
			"field":   "steps",
			"message": "cyclic dependency detected",
		})
	}

	// --- Executor availability summary ---
	execAvail := make(map[string]string, len(executorSet))
	for et := range executorSet {
		if s.registry != nil && s.registry.Has(et) {
			execAvail[string(et)] = "available"
		} else {
			execAvail[string(et)] = "unavailable"
		}
	}

	valid := len(errors) == 0

	// Ensure non-nil slices for clean JSON.
	if errors == nil {
		errors = []map[string]string{}
	}
	if warnings == nil {
		warnings = []map[string]string{}
	}

	return map[string]any{
		"dry_run":               true,
		"valid":                 valid,
		"workflow":              map[string]any{"id": wf.ID, "name": wf.Name, "step_count": len(wf.Steps)},
		"inputs_valid":          inputsValid,
		"steps":                 steps,
		"dag_acyclic":           dagAcyclic,
		"execution_order":       order,
		"executor_availability": execAvail,
		"errors":                errors,
		"warnings":              warnings,
	}
}

// topoSort returns step IDs in topological order using Kahn's algorithm.
// Returns a partial result if a cycle exists.
func topoSort(steps []model.Step) []string {
	inDegree := make(map[string]int, len(steps))
	forward := make(map[string][]string, len(steps))

	for _, s := range steps {
		if _, ok := inDegree[s.ID]; !ok {
			inDegree[s.ID] = 0
		}
		for _, dep := range s.DependsOn {
			forward[dep] = append(forward[dep], s.ID)
			inDegree[s.ID]++
		}
	}

	var queue, order []string
	for _, s := range steps {
		if inDegree[s.ID] == 0 {
			queue = append(queue, s.ID)
		}
	}

	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		order = append(order, node)
		for _, succ := range forward[node] {
			inDegree[succ]--
			if inDegree[succ] == 0 {
				queue = append(queue, succ)
			}
		}
	}

	return order
}

// validateAnonymousSubmission checks if an anonymous user can submit this workflow.
// Returns an error if the workflow uses executors not allowed for anonymous users.
func (s *Server) validateAnonymousSubmission(wf *model.Workflow) error {
	if s.anonConfig == nil {
		return nil
	}

	for _, execType := range s.submissionExecutorTypes(wf) {
		if !s.anonConfig.IsExecutorAllowed(execType) {
			return fmt.Errorf("anonymous users cannot use executor type %q; authentication required", execType)
		}
	}

	return nil
}

// validateServiceSubmission refuses a workflow of which any step resolves to
// the BV-BRC executor as far as known at submission time
// (submissionExecutorTypes): a service identity has no BV-BRC token. The
// scheduler re-checks at dispatch (nested sub-workflows included) and on
// retry, and the executor refuses a task without a token.
func (s *Server) validateServiceSubmission(wf *model.Workflow) error {
	for _, execType := range s.submissionExecutorTypes(wf) {
		if execType == model.ExecutorTypeBVBRC {
			return errors.New(model.ServiceBVBRCDenied)
		}
	}
	return nil
}

// validateTokenlessSubmission refuses, for a submission without the
// submitter's provider token, a workflow of which any step resolves to the
// BV-BRC executor as far as known at submission time: that executor starts a
// job only with the submitter's own token. The scheduler fails such a task
// permanently at dispatch and on retry (nested sub-workflows included).
func (s *Server) validateTokenlessSubmission(wf *model.Workflow) error {
	for _, execType := range s.submissionExecutorTypes(wf) {
		if execType == model.ExecutorTypeBVBRC {
			return errors.New(model.BVBRCTokenRequired)
		}
	}
	return nil
}

// submissionExecutorTypes returns, for every top-level step of wf, the
// executor it resolves to as far as known at submission time, in step order.
// Executor selection: force > hint > DockerRequirement (worker) > default >
// local, as the scheduler's determineExecutorType applies it (which promotes
// a DockerRequirement step to worker only while workers are online).
func (s *Server) submissionExecutorTypes(wf *model.Workflow) []model.ExecutorType {
	out := make([]model.ExecutorType, 0, len(wf.Steps))
	for _, step := range wf.Steps {
		execType := model.ExecutorTypeLocal
		if s.config.ForceExecutor != "" {
			execType = model.ExecutorType(s.config.ForceExecutor)
		} else if step.Hints != nil && step.Hints.ExecutorType != "" && step.Hints.ExecutorType != model.ExecutorTypeContainer {
			execType = step.Hints.ExecutorType
		} else if step.Hints != nil && step.Hints.DockerImage != "" {
			execType = model.ExecutorTypeWorker
		} else if s.config.DefaultExecutor != "" {
			execType = model.ExecutorType(s.config.DefaultExecutor)
		}
		out = append(out, execType)
	}
	return out
}

// isServiceCaller reports whether the request is made by a service identity:
// authenticated with a service token, or (defensively) a username in the
// reserved service realm.
func isServiceCaller(uc *UserContext) bool {
	return uc != nil && (uc.IsService || (uc.User != nil && model.IsServiceUsername(uc.User.Username)))
}

// resolveWorkflow looks up a workflow by ID first, then falls back to name lookup.
// This allows workflow_id to accept either "wf_..." IDs or workflow names.
func (s *Server) resolveWorkflow(ctx context.Context, idOrName string) (*model.Workflow, error) {
	// Try by ID first.
	wf, err := s.store.GetWorkflow(ctx, idOrName)
	if err != nil {
		return nil, err
	}
	if wf != nil {
		return wf, nil
	}

	// Fall back to name lookup.
	return s.store.GetWorkflowByName(ctx, idOrName)
}
