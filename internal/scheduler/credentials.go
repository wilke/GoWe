package scheduler

// Credential policy: the ONLY place the scheduler decides whether a task row
// carries the submitting user's provider token, and whether the worker may put
// that token into the tool's environment.
//
// The rule (SPECIFICATION.md §13.5): the submitter's token reaches a tool's
// environment only when the tool itself requests it (gowe:Execution
// inject_bvbrc_token under the tool document's hints) AND an administrator
// has blessed that exact tool content (internal/toolhash digest of the final
// post-merge tool) AND the task runs on the worker executor in a permitted
// worker group. Otherwise the token is delivered to a worker only so it can
// stage data, only when staging needs it, and BV-BRC executor tasks keep the
// token exactly as before (it is used as an HTTP header by the executor, never
// placed in a tool environment).
//
// attachCredentials is the single entry point: applyTokenGrant -> addUserToken
// -> storageCredentialRefusal -> addStorageCredential -> addSecrets. dispatchStep, dispatchScatterStep and the retry re-attach
// call it and nothing else (the web UI's resume/recompute through
// AttachRequeueCredentials). The single-writer meta-test
// (credentials_assign_test.go) fails the build if any other file in the
// module writes RuntimeHints.InjectBVBRCToken, RuntimeHints.TokenBlessingID,
// StagerOverrides.HTTPCredential or StagerOverrides.StorageCredential (a
// service identity's storage credential, Shock only) (the allow-list is this file,
// pkg/model/task.go ScrubSecrets and internal/store/tokens.go copy-on-write),
// and the store refuses to persist a non-terminal task with
// InjectBVBRCToken=true and an empty TokenBlessingID (model.ErrUnblessedInject).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/me/gowe/internal/toolhash"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// Token-blessing modes (--token-blessing).
const (
	// TokenBlessingEnforce (default): a tool that requests the token gets it
	// only with an active administrator blessing for its exact content.
	TokenBlessingEnforce = "enforce"
	// TokenBlessingDev: an UNBLESSED tool that requests the token is granted
	// it anyway (loudly), so development workflows run end to end. The image
	// digest the worker verifies is computed server-side from --dev-image-dir.
	// Blessed tools behave identically in both modes.
	TokenBlessingDev = "dev"
)

// DevBlessingID is the TokenBlessingID stamped on dev-mode grants.
const DevBlessingID = "dev-mode"

// Outcomes of gowe_token_grants_total.
const (
	grantGranted          = "granted"
	grantGrantedDev       = "granted_dev"
	grantDeniedUnblessed  = "denied_unblessed"
	grantDeniedGroup      = "denied_group"
	grantDeniedInvalid    = "denied_invalid"
	grantDeniedExecutor   = "denied_executor"
	defaultWorkerGroupKey = "default"
)

// devMode reports whether --token-blessing=dev is in effect.
func (l *Loop) devMode() bool {
	return l.config.TokenBlessing == TokenBlessingDev
}

// cloneRuntimeHints returns a copy of h that is safe to mutate without
// touching other tasks created from the same StepInstance (scatter iterations
// share the temporary task's hints pointer).
func cloneRuntimeHints(h *model.RuntimeHints) *model.RuntimeHints {
	if h == nil {
		return &model.RuntimeHints{}
	}
	cp := *h
	if h.StagerOverrides != nil {
		so := *h.StagerOverrides
		cp.StagerOverrides = &so
	}
	if h.Service != nil {
		svc := *h.Service
		cp.Service = &svc
	}
	if h.Image != nil {
		img := *h.Image
		cp.Image = &img
	}
	cp.RequiredDatasets = slices.Clone(h.RequiredDatasets)
	return &cp
}

// attachCredentials applies the whole credential policy to a task about to be
// (re)submitted. step may be nil only on the retry path when the step no
// longer exists. A non-nil error means the task must NOT be dispatched:
// callers fail it pre-dispatch (failTaskPreDispatch / failRetryingTaskNow).
//
// It also checks the lifetime of the token a task gets (checkTokenLifetime)
// and marks the outputs of a task under a shock:// destination as final or
// intermediate (setOutputExpiration).
func (l *Loop) attachCredentials(ctx context.Context, task *model.Task, step *model.Step, wf *model.Workflow, sub *model.Submission) error {
	return l.attachCredentialsFor(ctx, task, step, wf, sub, true)
}

// AttachRequeueCredentials runs the credential policy on a FAILED task the
// web UI puts back in the queue (resume / recompute), which bypasses the
// scheduler's retry: the task's credential and secrets were scrubbed when it
// failed. sub must be the task's submission as stored (with its token). A
// non-nil error means the task must not be re-queued. The output
// classification (OutputExpiration) is kept as dispatched. Safe to call from
// an HTTP handler goroutine.
func (l *Loop) AttachRequeueCredentials(ctx context.Context, task *model.Task, sub *model.Submission) error {
	// A server host executor task goes back in the queue only while its
	// submitter may still use that executor (as the scheduler's retry).
	if !l.HostExecutorAllowed(sub.SubmittedBy, task.ExecutorType) {
		return errors.New(model.HostExecutorDenied)
	}
	// The tasks the retry re-attaches (reattachCredentialsForRetry).
	expects := task.ExecutorType == model.ExecutorTypeBVBRC || task.ExecutorType == model.ExecutorTypeWorker
	if h := task.RuntimeHints; h != nil &&
		(len(h.SecretEnvNames) > 0 || len(h.SecretInputs) > 0 || h.InjectBVBRCToken || h.TokenBlessingID != "") {
		expects = true
	}
	if !expects {
		return nil
	}
	wf, err := l.store.GetWorkflow(ctx, sub.WorkflowID)
	if err != nil || wf == nil {
		return fmt.Errorf("re-attach credentials: workflow %s unavailable", sub.WorkflowID)
	}
	task.RuntimeHints = cloneRuntimeHints(task.RuntimeHints)
	task.RuntimeHints.SecretInputs = nil
	task.RuntimeHints.SecretEnvNames = nil
	if err := l.attachCredentialsFor(ctx, task, findStep(wf, task.StepID), wf, sub, false); err != nil {
		task.RuntimeHints.ScrubSecrets() // never keep a half-attached credential
		return err
	}
	return nil
}

// attachCredentialsFor is attachCredentials; classify says whether to
// (re)compute the task's output classification, which needs the tick's
// worker snapshot (setOutputExpiration).
func (l *Loop) attachCredentialsFor(ctx context.Context, task *model.Task, step *model.Step, wf *model.Workflow, sub *model.Submission, classify bool) error {
	task.RuntimeHints = cloneRuntimeHints(task.RuntimeHints)

	// The BV-BRC executor starts a job only with the submitter's own token
	// (never the server's account). Without one the task can never run:
	// fail it now, permanently, instead of letting Submit refuse it on every
	// retry.
	if task.ExecutorType == model.ExecutorTypeBVBRC && sub.UserToken == "" {
		return errors.New(model.BVBRCTokenRequired)
	}

	if err := l.applyTokenGrant(ctx, task, step, wf, sub); err != nil {
		return err
	}
	l.addUserToken(task, sub)
	if err := storageCredentialRefusal(task, sub); err != nil {
		return err
	}
	addStorageCredential(task, sub)
	// The storage credential has no expiry: checkTokenLifetime looks at the
	// submitter's token only.
	if err := checkTokenLifetime(task, sub, time.Now()); err != nil {
		return err
	}
	if classify {
		l.setOutputExpiration(task, step, wf, sub)
	}

	var hints *model.StepHints
	if step != nil {
		hints = step.Hints
	}
	return l.addSecrets(task, sub, hints, wf)
}

// effectiveWorkerGroup is the group the task will be routed to: step hint >
// submission label > default (createTaskFromStep already folded the first two
// into RuntimeHints.WorkerGroup).
func effectiveWorkerGroup(task *model.Task) string {
	if task.RuntimeHints != nil && task.RuntimeHints.WorkerGroup != "" {
		return task.RuntimeHints.WorkerGroup
	}
	return defaultWorkerGroupKey
}

// resetTokenGrant clears any previous grant so the decision is always made
// afresh (retries re-enter with the previous attempt's metadata).
func resetTokenGrant(h *model.RuntimeHints) {
	h.InjectBVBRCToken = false
	h.TokenBlessingID = ""
	h.TokenEnvNames = nil
	h.ImageSHA256s = nil
}

// applyTokenGrant decides whether the task's tool may receive the user's token
// in its environment and, if so, sets InjectBVBRCToken together with the
// blessing metadata the worker verifies. It also stamps RuntimeHints.ToolHash
// (the digest of the final post-merge task.Tool) on every task that has a
// tool. A nil error with InjectBVBRCToken=false means "no injection requested".
// A non-nil error is a denial: the caller must fail the task pre-dispatch.
func (l *Loop) applyTokenGrant(ctx context.Context, task *model.Task, step *model.Step, wf *model.Workflow, sub *model.Submission) error {
	if task.RuntimeHints == nil {
		task.RuntimeHints = &model.RuntimeHints{}
	}
	h := task.RuntimeHints
	resetTokenGrant(h)

	if task.Tool == nil {
		return nil // legacy path: no tool document, can never be blessed
	}
	hash, hashErr := toolhash.Digest(task.Tool)
	if hashErr == nil {
		h.ToolHash = hash
	}
	if !toolhash.ToolRequestsToken(task.Tool) {
		return nil
	}
	// The blessing pins a .sif file's digest; a Shock image has no blessing
	// support yet (the registration refuses the combination).
	if h.Image != nil {
		l.metrics.IncTokenGrant(sub.WorkflowName, grantDeniedInvalid)
		return fmt.Errorf("token injection denied: tool %q requests the user's token, which is not supported for a tool whose image is a Shock node", l.toolLabel(task, step))
	}
	// Nor does a fetch dataset (the registration refuses it too).
	if hasFetchDatasets(task) {
		l.metrics.IncTokenGrant(sub.WorkflowName, grantDeniedInvalid)
		return fmt.Errorf("token injection denied: tool %q requests the user's token, which is not supported for a tool with a fetch dataset (gowe:ResourceData mode: fetch)", l.toolLabel(task, step))
	}

	if task.ExecutorType == model.ExecutorTypeBVBRC {
		// BV-BRC executor tasks never place the token in a tool environment:
		// the executor sends it as a request header, which addUserToken
		// already arranges. The request is a no-op there, not a denial.
		return nil
	}
	if task.ExecutorType != model.ExecutorTypeWorker {
		l.metrics.IncTokenGrant(sub.WorkflowName, grantDeniedExecutor)
		return fmt.Errorf("token injection denied: tool %q requests the user's token, which is only honoured on the worker executor (task executor is %q)",
			l.toolLabel(task, step), task.ExecutorType)
	}
	if sub.UserToken == "" {
		l.metrics.IncTokenGrant(sub.WorkflowName, grantDeniedInvalid)
		return fmt.Errorf("token injection denied: tool %q requests the user's token but the submission carries none (anonymous or token-less authentication)", l.toolLabel(task, step))
	}
	if toolhash.ImageRef(task.Tool) == "" {
		l.metrics.IncTokenGrant(sub.WorkflowName, grantDeniedInvalid)
		return fmt.Errorf("token injection denied: tool %q requests the user's token but declares no container image (DockerRequirement.dockerPull); only tools in a pinned image can be blessed", l.toolLabel(task, step))
	}
	if hashErr != nil {
		l.metrics.IncTokenGrant(sub.WorkflowName, grantDeniedInvalid)
		return fmt.Errorf("token injection denied: cannot compute the content digest of tool %q: %w", l.toolLabel(task, step), hashErr)
	}

	group := effectiveWorkerGroup(task)
	b, err := l.store.GetActiveToolBlessingByHash(ctx, hash)
	if err != nil {
		return fmt.Errorf("token injection denied: look up blessing for tool %q (%s): %w", l.toolLabel(task, step), hash, err)
	}

	if b == nil {
		if l.devMode() {
			return l.grantDev(task, step, sub, hash, group)
		}
		l.metrics.IncTokenGrant(sub.WorkflowName, grantDeniedUnblessed)
		return fmt.Errorf("token injection denied: tool %q (%s) requests the user's token but is not blessed. %s",
			l.toolLabel(task, step), hash, l.inheritedHint(wf, task, sub, step))
	}
	if !b.AllowsGroup(group) {
		l.metrics.IncTokenGrant(sub.WorkflowName, grantDeniedGroup)
		return fmt.Errorf("token injection denied: tool %q (%s) is blessed (%s) but not for worker group %q (allowed: %s)",
			l.toolLabel(task, step), hash, b.ID, group, strings.Join(b.WorkerGroups, ", "))
	}
	if len(b.ImageSHA256s) == 0 {
		l.metrics.IncTokenGrant(sub.WorkflowName, grantDeniedInvalid)
		return fmt.Errorf("token injection denied: blessing %s for tool %q pins no image digest", b.ID, l.toolLabel(task, step))
	}

	h.InjectBVBRCToken = true
	h.TokenBlessingID = b.ID
	h.TokenEnvNames = b.EffectiveEnvNames()
	h.ImageSHA256s = append([]string(nil), b.ImageSHA256s...)
	l.metrics.IncTokenGrant(sub.WorkflowName, grantGranted)
	return nil
}

// grantDev grants the token to an unblessed tool in dev mode. The worker
// still fails closed without an image digest to verify, so the digest of the
// tool's .sif is computed here from --dev-image-dir; anything else is denied.
func (l *Loop) grantDev(task *model.Task, step *model.Step, sub *model.Submission, hash, group string) error {
	h := task.RuntimeHints
	ref := toolhash.ImageRef(task.Tool)
	sha, err := l.devImageDigest(ref)
	if err != nil {
		l.metrics.IncTokenGrant(sub.WorkflowName, grantDeniedInvalid)
		return fmt.Errorf("token injection denied (dev mode): tool %q (%s) is not blessed and its image cannot be pinned server-side: %v", l.toolLabel(task, step), hash, err)
	}
	h.InjectBVBRCToken = true
	h.TokenBlessingID = DevBlessingID
	h.TokenEnvNames = append([]string(nil), model.DefaultTokenEnvNames...)
	h.ImageSHA256s = []string{sha}
	l.metrics.IncTokenGrant(sub.WorkflowName, grantGrantedDev)
	l.logger.Warn("DEV MODE: granting the user's token to an UNBLESSED tool (--token-blessing=dev)",
		"task_id", task.ID, "step_id", task.StepID, "tool", l.toolLabel(task, step), "tool_hash", hash,
		"image", ref, "image_sha256", sha, "worker_group", group, "workflow", sub.WorkflowName)
	return nil
}

// devImageDigest returns the hex sha256 of the .sif image ref names, resolved
// against --dev-image-dir (absolute refs are used as-is). Only local .sif
// files are supported; registry references are denied (fail closed).
func (l *Loop) devImageDigest(ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("tool declares no DockerRequirement image")
	}
	if !strings.HasSuffix(ref, ".sif") {
		return "", fmt.Errorf("image %q is not a local .sif file (dev mode pins only .sif images)", ref)
	}
	path := ref
	if !filepath.IsAbs(path) {
		dir := l.config.DevImageDir
		if dir == "" {
			return "", fmt.Errorf("image %q is relative and --dev-image-dir is not set", ref)
		}
		path = filepath.Join(dir, ref)
		if rel, err := filepath.Rel(dir, path); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("image %q escapes --dev-image-dir", ref)
		}
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve image %q: %w", ref, err)
	}
	return l.cachedFileSHA256(real)
}

type fileDigest struct {
	size    int64
	modNano int64
	sha     string
}

var devDigestCache sync.Map // resolved path -> fileDigest

func (l *Loop) cachedFileSHA256(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("stat image: %w", err)
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("image %q is not a regular file", path)
	}
	if v, ok := devDigestCache.Load(path); ok {
		if d := v.(fileDigest); d.size == st.Size() && d.modNano == st.ModTime().UnixNano() {
			return d.sha, nil
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open image: %w", err)
	}
	defer f.Close()
	hh := sha256.New()
	if _, err := io.Copy(hh, f); err != nil {
		return "", fmt.Errorf("hash image: %w", err)
	}
	sha := hex.EncodeToString(hh.Sum(nil))
	devDigestCache.Store(path, fileDigest{size: st.Size(), modNano: st.ModTime().UnixNano(), sha: sha})
	return sha, nil
}

// toolLabel names the tool of a task for messages.
func (l *Loop) toolLabel(task *model.Task, step *model.Step) string {
	if step != nil {
		if step.ToolRef != "" {
			return step.ToolRef
		}
		if step.ToolInline != nil && step.ToolInline.ID != "" {
			return step.ToolInline.ID
		}
		if step.ID != "" {
			return step.ID
		}
	}
	return task.StepID
}

// inheritedHint explains, for an unblessed request, whether the registered
// tool itself is blessed and the workflow/step/job adds something to it
// (inherited requirements change the hash), naming the classes.
func (l *Loop) inheritedHint(wf *model.Workflow, task *model.Task, sub *model.Submission, step *model.Step) string {
	hint := "Ask an administrator to bless it (gowe admin bless)."
	if wf == nil || wf.RawCWL == "" {
		return hint
	}
	var jobReqs []any
	if sub != nil {
		jobReqs = jobRequirements(step, sub.Inputs)
	}
	stepID := task.StepID
	res, err := toolhash.DigestForStep(wf.RawCWL, stepID, jobReqs)
	if err != nil || res == nil || len(res.Inherited) == 0 {
		return hint
	}
	return fmt.Sprintf("The registered tool is %s but this task inherits %s from the step, workflow or job requirements, which changes the blessed content; blessed tools must declare their own requirements.",
		res.PristineHash, strings.Join(res.Inherited, ", "))
}

// taskNeedsStagingToken reports whether a worker task needs the user's token
// ONLY so the worker can stage data: it has ws:// or shock:// inputs in its
// job, its tool's container image is a Shock node (RuntimeHints.Image, which
// the worker fetches with the task's credential), or the submission names an
// output destination the worker uploads to. The answer is independent of the
// staging mode.
//
// Who uploads what:
//   - passthrough mode (--workspace-staging unset): the worker stages
//     ws:// inputs in and uploads its own outputs to the output destination;
//     the server does nothing.
//   - server-staging mode: the server pre-stages ws:// inputs to file://
//     before dispatch (so the job has no remote inputs left). A worker that
//     holds the token uploads its own outputs to the destination and reports
//     ws:// locations; the server's post-stage then uploads only the file://
//     leftovers (server-side executor steps, or a worker with nothing to
//     upload — stageFileInTree visits file:// locations only) and writes
//     _gowe_outputs.json. No file is uploaded twice.
func taskNeedsStagingToken(task *model.Task, sub *model.Submission) bool {
	if task.ExecutorType != model.ExecutorTypeWorker {
		return false
	}
	if sub != nil && sub.OutputDestination != "" {
		return true
	}
	return hasShockArtifacts(task) || jobHasRemoteLocation(task.Job)
}

func jobHasRemoteLocation(job map[string]any) bool {
	found := false
	walkLocations(job, func(loc string) {
		// Lower-case schemes only: a location written otherwise never gets
		// the token (the worker refuses a SHOCK:// location anyway).
		if strings.HasPrefix(loc, "ws://") || strings.HasPrefix(loc, "shock://") {
			found = true
		}
	})
	return found
}

// groupGetsStagingToken reports whether the task's worker group is listed in
// --token-inject-groups. That flag is deprecated and staging-only: it can make
// the credential available for staging but never sets InjectBVBRCToken.
func (l *Loop) groupGetsStagingToken(task *model.Task) bool {
	if len(l.config.TokenInjectGroups) == 0 {
		return false
	}
	group := effectiveWorkerGroup(task)
	for _, g := range l.config.TokenInjectGroups {
		if g == group {
			return true
		}
	}
	return false
}

// addUserToken embeds the submitter's token as the task's HTTP credential when
// (and only when) one of these holds:
//   - the executor is BV-BRC (the executor sends it as a header; unchanged);
//   - applyTokenGrant granted injection (the worker also needs it for staging
//     and the credential is the delivery vehicle);
//   - a worker task needs it for staging (taskNeedsStagingToken);
//   - a worker task's group is listed in --token-inject-groups (deprecated,
//     staging only).
//
// It never sets InjectBVBRCToken: only applyTokenGrant may, after the
// blessing check. The old "no server-side staging" clause is gone, so a plain
// task with nothing to stage carries no token at rest.
func (l *Loop) addUserToken(task *model.Task, sub *model.Submission) {
	if task.RuntimeHints == nil {
		task.RuntimeHints = &model.RuntimeHints{}
	}
	needs := task.ExecutorType == model.ExecutorTypeBVBRC ||
		task.RuntimeHints.InjectBVBRCToken ||
		taskNeedsStagingToken(task, sub) ||
		(task.ExecutorType == model.ExecutorTypeWorker && l.groupGetsStagingToken(task))
	if sub.UserToken != "" && needs {
		if task.RuntimeHints.StagerOverrides == nil {
			task.RuntimeHints.StagerOverrides = &model.StagerOverrides{}
		}
		task.RuntimeHints.StagerOverrides.HTTPCredential = &model.HTTPCredential{
			Type:  "bearer",
			Token: sub.UserToken,
		}
	}

	// Propagate output destination so workers can stage outputs to the right place.
	if sub.OutputDestination != "" {
		task.RuntimeHints.OutputDestination = sub.OutputDestination
	}
}

// taskNeedsStorageCredential reports whether a task gets the submission's
// storage credential: a worker task that stages through Shock (a shock://
// location in its job, scheme in lower case as for the user token, a
// shock:// output destination, a container image stored as a Shock node,
// RuntimeHints.Image, or a fetch dataset), of a submission by a service identity that
// carries a storage token. Never a BV-BRC (or any non-worker) task. A
// gowe:Service task gets it only for its Shock artifacts (serviceArtifactCredential).
// The decision does not depend on the token grant or a
// blessing, and the credential is never injected into a tool's environment.
// Whether every Shock host the task names is the storage host is checked by
// storageCredentialRefusal, before.
func taskNeedsStorageCredential(task *model.Task, sub *model.Submission) bool {
	if task.ExecutorType != model.ExecutorTypeWorker || sub == nil || sub.StorageToken == "" ||
		!model.IsServiceUsername(sub.SubmittedBy) {
		return false
	}
	if isServiceTask(task) {
		return serviceArtifactCredential(task, sub)
	}
	if isShockLocation(sub.OutputDestination) || hasShockArtifacts(task) {
		return true
	}
	found := false
	walkLocations(task.Job, func(loc string) {
		if strings.HasPrefix(loc, "shock://") {
			found = true
		}
	})
	return found
}

// serviceArtifactCredential reports whether a gowe:Service task of a
// service identity's submission with a storage token gets that credential:
// only to fetch its Shock artifacts (its container image when that is a
// Shock node, and its fetch datasets), so only when it has at least one,
// every one of them is on the storage host, and the task stages nothing
// else through Shock (no shock:// location or path in its job, any letter
// case, no shock:// output destination).
func serviceArtifactCredential(task *model.Task, sub *model.Submission) bool {
	return hasShockArtifacts(task) && serviceArtifactOffHost(task, sub.StorageHost) == "" &&
		!isShockLocation(sub.OutputDestination) && !model.JobHasShockLocation(task.Job)
}

// serviceArtifactOffHost describes the first Shock artifact of task (its
// Shock image, then its fetch datasets in order) whose host is not host,
// or returns "" when every one is on host (or it has none).
func serviceArtifactOffHost(task *model.Task, host string) string {
	if hasShockImage(task) && !staging.SameShockHost(task.RuntimeHints.Image.Host, host) {
		return fmt.Sprintf("the image is on Shock host %q", task.RuntimeHints.Image.Host)
	}
	for _, ds := range task.RuntimeHints.FetchDatasets() {
		if !staging.SameShockHost(ds.Host, host) {
			return fmt.Sprintf("fetch dataset %q is on Shock host %q", ds.ID, ds.Host)
		}
	}
	return ""
}

// serviceStorageCredentialRefusal is storageCredentialRefusal for a
// gowe:Service task:
//   - a submission of anyone but a service identity that carries a storage
//     token: model.StorageTokenServiceOnly (the API accepts one only from a
//     service identity);
//   - a service identity's service with a shock:// location or path in its
//     job or a shock:// output destination, with or without a storage
//     token: model.ServiceShockStagingRefused;
//   - a storage token while the tool has no Shock artifact (Shock image or
//     fetch dataset), or one of them is not on the storage host:
//     model.ServiceStorageCredentialRefused (naming that artifact);
//   - a Shock artifact without a storage token: model.ServiceShockImageRefused.
//
// Anything else is nil: serviceArtifactCredential then holds exactly when
// the submission carries a storage token.
func serviceStorageCredentialRefusal(task *model.Task, sub *model.Submission) error {
	if !model.IsServiceUsername(sub.SubmittedBy) {
		if sub.StorageToken != "" {
			return errors.New(model.StorageTokenServiceOnly)
		}
		return nil
	}
	if isShockLocation(sub.OutputDestination) || model.JobHasShockLocation(task.Job) {
		return errors.New(model.ServiceShockStagingRefused)
	}
	if sub.StorageToken == "" {
		if hasShockArtifacts(task) {
			return errors.New(model.ServiceShockImageRefused)
		}
		return nil
	}
	if !hasShockArtifacts(task) {
		return errors.New(model.ServiceStorageCredentialRefused)
	}
	if off := serviceArtifactOffHost(task, sub.StorageHost); off != "" {
		return fmt.Errorf("%s (%s, storage_host is %q)", model.ServiceStorageCredentialRefused, off, sub.StorageHost)
	}
	return nil
}

// storageCredentialRefusal returns why a task must fail before dispatch
// because of the storage credential, or nil. dispatchStep,
// dispatchScatterStep, the retry re-attach and the web UI's requeue all pass
// through attachCredentialsFor, which calls it:
//   - a gowe:Service task: serviceStorageCredentialRefusal (a service gets
//     the credential only for its Shock artifacts, all on the storage host);
//   - a worker task of a service identity's submission that stages through
//     Shock (a shock:// location or destination, any letter case, or a Shock
//     container image or a fetch dataset) while the
//     submission carries no storage token, never sent or purged
//     (model.StorageCredentialMissing): it could only fail on the worker;
//   - a task that gets the credential (taskNeedsStorageCredential) while a
//     shock:// location of its job, the shock:// destination or its Shock
//     container image or a fetch dataset names no host or another host than the submission's
//     storage host: the credential is bound to that one host.
func storageCredentialRefusal(task *model.Task, sub *model.Submission) error {
	if sub == nil {
		return nil
	}
	if isServiceTask(task) {
		return serviceStorageCredentialRefusal(task, sub)
	}
	if task.ExecutorType == model.ExecutorTypeWorker && model.IsServiceUsername(sub.SubmittedBy) &&
		sub.StorageToken == "" && taskUsesShock(task, sub) {
		return errors.New(model.StorageCredentialMissing)
	}
	if !taskNeedsStorageCredential(task, sub) {
		return nil
	}
	return storageHostMismatch(task, sub)
}

// storageHostMismatch returns an error naming the first shock:// location of
// the task's job (any letter case), shock:// output destination, Shock
// container image (RuntimeHints.Image) or fetch dataset that does not name
// the submission's storage host, or nil when all of them do.
func storageHostMismatch(task *model.Task, sub *model.Submission) error {
	const rule = "a task gets the storage credential only when every shock:// location of its job, the shock:// output destination, a Shock container image and every fetch dataset name that host"
	if hasShockImage(task) && !staging.SameShockHost(task.RuntimeHints.Image.Host, sub.StorageHost) {
		return fmt.Errorf("the tool's container image is on Shock host %q, but the submission's storage credential is bound to %q (storage_host): %s", task.RuntimeHints.Image.Host, sub.StorageHost, rule)
	}
	for _, ds := range task.RuntimeHints.FetchDatasets() {
		if !staging.SameShockHost(ds.Host, sub.StorageHost) {
			return fmt.Errorf("fetch dataset %q is on Shock host %q, but the submission's storage credential is bound to %q (storage_host): %s", ds.ID, ds.Host, sub.StorageHost, rule)
		}
	}
	if isShockLocation(sub.OutputDestination) {
		host, err := staging.ShockDestinationHost(sub.OutputDestination)
		if err != nil {
			return fmt.Errorf("output_destination: %w; the storage credential is bound to Shock host %q (storage_host): %s", err, sub.StorageHost, rule)
		}
		if !staging.SameShockHost(host, sub.StorageHost) {
			return fmt.Errorf("output_destination names Shock host %q, but the submission's storage credential is bound to %q (storage_host): %s", host, sub.StorageHost, rule)
		}
	}
	var refusal error
	walkLocations(task.Job, func(loc string) {
		if refusal != nil || !isShockLocation(loc) {
			return
		}
		shown := loc // never a query in a message
		if i := strings.IndexAny(shown, "?#"); i >= 0 {
			shown = shown[:i]
		}
		host, _, err := staging.ParseShockLocation(loc, "")
		if err != nil {
			refusal = fmt.Errorf("input %s does not name the storage host %q (%v): %s", shown, sub.StorageHost, err, rule)
			return
		}
		if !staging.SameShockHost(host, sub.StorageHost) {
			refusal = fmt.Errorf("input %s names Shock host %q, but the submission's storage credential is bound to %q (storage_host): %s", shown, host, sub.StorageHost, rule)
		}
	})
	return refusal
}

// addStorageCredential sets (or clears) StagerOverrides.StorageCredential
// and its host (StorageCredentialHost, the submission's storage host), the
// only writer of those fields besides the scrubbers (single-writer
// meta-test, credentials_assign_test.go). A retry or UI requeue decides
// afresh.
func addStorageCredential(task *model.Task, sub *model.Submission) {
	if task.RuntimeHints == nil {
		task.RuntimeHints = &model.RuntimeHints{}
	}
	if !taskNeedsStorageCredential(task, sub) {
		if task.RuntimeHints.StagerOverrides != nil {
			task.RuntimeHints.StagerOverrides.StorageCredential = ""
			task.RuntimeHints.StagerOverrides.StorageCredentialHost = ""
		}
		return
	}
	if task.RuntimeHints.StagerOverrides == nil {
		task.RuntimeHints.StagerOverrides = &model.StagerOverrides{}
	}
	task.RuntimeHints.StagerOverrides.StorageCredential = sub.StorageToken
	task.RuntimeHints.StagerOverrides.StorageCredentialHost = sub.StorageHost
}
