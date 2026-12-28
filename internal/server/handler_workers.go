package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/me/gowe/internal/loadcontents"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// handleRegisterWorker creates a new worker record.
// POST /api/v1/workers
func (s *Server) handleRegisterWorker(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())

	// Get worker auth context.
	workerAuth := WorkerAuthFromContext(r.Context())
	if workerAuth == nil && s.workerKeyConfig != nil && s.workerKeyConfig.IsEnabled() {
		respondError(w, reqID, http.StatusUnauthorized, &model.APIError{
			Code:    model.ErrUnauthorized,
			Message: "worker authentication required",
		})
		return
	}

	var req struct {
		Name       string            `json:"name"`
		Hostname   string            `json:"hostname"`
		Group      string            `json:"group"`
		Runtime    string            `json:"runtime"`
		Version    string            `json:"version"`
		Labels     map[string]string `json:"labels"`
		GPUEnabled bool              `json:"gpu_enabled"`
		GPUDevice  string            `json:"gpu_device"`
		Datasets   map[string]string `json:"datasets"`
		MaxCPUs    *int              `json:"max_cpus"`
		MaxMemMB   *int64            `json:"max_mem_mb"`
		// Host identity and inventory (#323); all optional.
		HostID       string          `json:"host_id"`
		HostCPUs     *int            `json:"host_cpus"`
		HostMemMB    *int64          `json:"host_mem_mb"`
		Slots        *int            `json:"slots"`
		CgroupCPU    *bool           `json:"cgroup_cpu"`
		CgroupMemory *bool           `json:"cgroup_memory"`
		GPUs         []model.GPUInfo `json:"gpus"`
		// Charge for a task that requests no cores / no RAM; optional.
		DefaultTaskCores *int   `json:"default_task_cores"`
		DefaultTaskRamMB *int64 `json:"default_task_ram_mb"`
		// The worker runs services (gowe:Service) and takes only those;
		// optional (the Go worker does not send it yet).
		ServiceMode bool `json:"service_mode"`
		// The id of the service-mode worker row to resume (a worker
		// restarted while its services kept running); optional, absent or
		// empty registers a new row. See checkServiceWorkerResume.
		WorkerID string `json:"worker_id"`
		// A service-mode worker that sends "resumable": true is issued an
		// incarnation (answer field "incarnation") that its requests must
		// carry in X-Worker-Incarnation; a resume requires it. Optional:
		// released workers never send it and get none.
		Resumable bool `json:"resumable"`
		// The worker asks the server to place its GPU services on devices
		// by declared memory (gowe:Execution.gpu_memory); optional. Stored
		// only when gpuShareRefusal finds nothing wrong, else dropped with a
		// WARN (never a registration error).
		GPUShare bool `json:"gpu_share"`
		// Whether the worker runs tools without a container on its host
		// (--allow-host-tools); optional, absent (an older worker) is
		// stored as not reported, which CheckoutTask treats as true.
		HostTools *bool `json:"host_tools"`
		// Whether the worker can fetch a container image stored as a
		// Shock node, and the Shock hosts it may fetch from (its
		// --shock-host list); optional, absent (an older worker) is
		// stored as not reported, which CheckoutTask treats as "cannot".
		// shock_hosts is checked and normalised (validShockHosts); an
		// invalid list is a 400.
		ArtifactFetch *bool    `json:"artifact_fetch"`
		ShockHosts    []string `json:"shock_hosts"`
		// The artifact formats it can fetch from Shock (sif, squashfs,
		// ...); optional, absent (an older worker) is stored as not
		// reported, which counts as [sif] with artifact_fetch true.
		// Checked, deduplicated and sorted (validArtifactFormats); an
		// invalid list is a 400, one without artifact_fetch true is stored
		// as not reported (one WARN when non-empty).
		ArtifactFormats []string `json:"artifact_formats"`
		// Worker labels (--label, --exclusive-label); optional, absent =
		// none. Checked by model.ValidateWorkerLabels (grammar, at most
		// model.MaxLabels, unique keys, exclusive ⊆ route): invalid = 400.
		// Non-empty labels need a key that names the group explicitly
		// (keyMayRunServices), else 403, and no service_mode (400). Echoed
		// in the answer: the worker's sign that the server knows them.
		RouteLabels     []string `json:"route_labels"`
		ExclusiveLabels []string `json:"exclusive_labels"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxWorkerRegisterBody)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: "invalid JSON body: " + err.Error(),
		})
		return
	}

	if req.Name == "" {
		respondError(w, reqID, http.StatusBadRequest,
			model.NewValidationError("missing required field",
				model.FieldError{Field: "name", Message: "name is required"}))
		return
	}

	// Default group to "default".
	group := req.Group
	if group == "" {
		group = "default"
	}

	// Validate the worker can join the requested group.
	if workerAuth != nil && !workerAuth.CanJoinGroup(group) {
		respondError(w, reqID, http.StatusForbidden, &model.APIError{
			Code:    model.ErrForbidden,
			Message: "worker key does not allow joining group: " + group,
		})
		return
	}
	// A service-mode worker runs long-lived services with the group's GPUs:
	// it needs worker authentication (with it off, the middleware gives every
	// caller the anonymous context: 403), and only a key whose group list
	// explicitly names the worker's group may register one (a key with an
	// empty group list joins any group, but may not run services).
	if req.ServiceMode && !keyMayRunServices(workerAuth, group) {
		if workerAuth == nil || workerAuth.Anonymous {
			respondError(w, reqID, http.StatusForbidden, &model.APIError{
				Code:    model.ErrForbidden,
				Message: ServiceModeNeedsWorkerAuth,
			})
			return
		}
		respondError(w, reqID, http.StatusForbidden, &model.APIError{
			Code: model.ErrForbidden,
			Message: fmt.Sprintf("a service-mode worker needs a worker key whose groups explicitly name group %q; "+
				"this key's group list is empty (any group), which does not allow service_mode", group),
		})
		return
	}

	// Worker labels: valid lists, never on a service-mode worker, and only
	// with a key that names the group explicitly (a label attracts the
	// group's labelled tasks, with their staging tokens; a key with an empty
	// group list may not claim one).
	routeLabels, exclusiveLabels, err := model.ValidateWorkerLabels(req.RouteLabels, req.ExclusiveLabels)
	if err != nil {
		respondError(w, reqID, http.StatusBadRequest,
			model.NewValidationError(err.Error(),
				model.FieldError{Field: "route_labels", Message: err.Error()}))
		return
	}
	if len(routeLabels) > 0 {
		if req.ServiceMode {
			msg := "a service-mode worker takes no labels (route_labels, exclusive_labels)"
			respondError(w, reqID, http.StatusBadRequest,
				model.NewValidationError(msg, model.FieldError{Field: "route_labels", Message: msg}))
			return
		}
		if !keyMayRunServices(workerAuth, group) {
			msg := fmt.Sprintf("worker labels need worker authentication and a worker key whose groups explicitly name group %q", group)
			respondError(w, reqID, http.StatusForbidden, &model.APIError{Code: model.ErrForbidden, Message: msg})
			return
		}
	}

	runtimeStr := req.Runtime
	if runtimeStr == "" {
		runtimeStr = string(model.RuntimeNone)
	}
	if err := model.ValidateRuntimes(runtimeStr); err != nil {
		respondError(w, reqID, http.StatusBadRequest,
			model.NewValidationError(err.Error(),
				model.FieldError{Field: "runtime", Message: err.Error()}))
		return
	}
	runtime := model.ContainerRuntime(runtimeStr)

	// A service-mode worker must report a valid host id: the protection of
	// its services' GPUs and charges across restarts is keyed by it. An
	// absent one is stored as "" (a legacy worker, which the server groups as
	// model.LegacyHostIDPrefix+hostname in host listings) and does not count;
	// a sent one can never carry that prefix (ValidateHostID refuses ':').
	if req.ServiceMode {
		if err := model.ValidateHostID(req.HostID); err != nil {
			respondError(w, reqID, http.StatusBadRequest,
				model.NewValidationError(ServiceModeNeedsHostID,
					model.FieldError{Field: "host_id", Message: err.Error()}))
			return
		}
	}
	// host_id is optional ("" = not reported) but must be well-formed if sent.
	if req.HostID != "" {
		if err := model.ValidateHostID(req.HostID); err != nil {
			respondError(w, reqID, http.StatusBadRequest,
				model.NewValidationError(err.Error(),
					model.FieldError{Field: "host_id", Message: err.Error()}))
			return
		}
	}

	shockHosts, err := validShockHosts(req.ShockHosts)
	if err != nil {
		respondError(w, reqID, http.StatusBadRequest,
			model.NewValidationError(err.Error(),
				model.FieldError{Field: "shock_hosts", Message: err.Error()}))
		return
	}
	artifactFormats, err := validArtifactFormats(req.ArtifactFormats)
	if err != nil {
		respondError(w, reqID, http.StatusBadRequest,
			model.NewValidationError(err.Error(),
				model.FieldError{Field: "artifact_formats", Message: err.Error()}))
		return
	}
	if artifactFormats != nil && (req.ArtifactFetch == nil || !*req.ArtifactFetch) {
		// Formats mean nothing without artifact_fetch: stored as not reported.
		if len(artifactFormats) > 0 {
			s.logger.Warn("worker registration: artifact_formats without artifact_fetch true ignored",
				"name", req.Name, "artifact_formats", artifactFormats)
		}
		artifactFormats = nil
	}

	now := time.Now().UTC()
	worker := &model.Worker{
		ID:            "wrk_" + uuid.New().String(),
		Name:          req.Name,
		Hostname:      req.Hostname,
		Group:         group,
		State:         model.WorkerStateOnline,
		Runtime:       runtime,
		Version:       req.Version,
		GPUEnabled:    req.GPUEnabled,
		GPUDevice:     req.GPUDevice,
		Datasets:      req.Datasets,
		Labels:        req.Labels,
		LastSeen:      now,
		RegisteredAt:  now,
		PeerAddr:      peerAddr(r),
		ServiceMode:   req.ServiceMode,
		HostTools:     req.HostTools,
		ArtifactFetch: req.ArtifactFetch,
		ShockHosts:    shockHosts,
	}
	worker.ArtifactFormats = artifactFormats
	worker.RouteLabels, worker.ExclusiveLabels = routeLabels, exclusiveLabels
	// Self-reported capacity; non-positive or above the sane range means "not
	// reported" (legacy), so per-host claimed sums cannot overflow.
	if req.MaxCPUs != nil && *req.MaxCPUs > 0 && *req.MaxCPUs <= maxWorkerHostCPUs {
		worker.MaxCPUs = req.MaxCPUs
	}
	if req.MaxMemMB != nil && *req.MaxMemMB > 0 && *req.MaxMemMB <= maxWorkerHostMemMB {
		worker.MaxMemMB = req.MaxMemMB
	}
	// Host identity and inventory (#323); non-positive numbers mean "not
	// reported", like the capacity above.
	worker.HostID = req.HostID
	// Values outside a sane range are treated as not reported too, so one
	// buggy worker cannot poison per-host sums built on them later.
	if req.HostCPUs != nil && *req.HostCPUs > 0 && *req.HostCPUs <= maxWorkerHostCPUs {
		worker.HostCPUs = req.HostCPUs
	}
	if req.HostMemMB != nil && *req.HostMemMB > 0 && *req.HostMemMB <= maxWorkerHostMemMB {
		worker.HostMemMB = req.HostMemMB
	}
	if req.Slots != nil && *req.Slots > 0 && *req.Slots <= maxWorkerSlots {
		worker.Slots = req.Slots
	}
	// Default task share, charged at checkout to a task that requests no
	// cores / no RAM. Same range rule as the capacity above; a share larger
	// than the worker's effective capacity (its own max bounded by its
	// host's) can never be honoured and is rejected.
	if req.DefaultTaskCores != nil && *req.DefaultTaskCores > 0 && *req.DefaultTaskCores <= maxWorkerHostCPUs {
		if eff := worker.EffectiveMaxCPUs(); eff != nil && *req.DefaultTaskCores > *eff {
			msg := fmt.Sprintf("default_task_cores (%d) exceeds the worker's capacity (%d)", *req.DefaultTaskCores, *eff)
			respondError(w, reqID, http.StatusBadRequest,
				model.NewValidationError(msg,
					model.FieldError{Field: "default_task_cores", Message: msg}))
			return
		}
		worker.DefaultTaskCores = req.DefaultTaskCores
	}
	if req.DefaultTaskRamMB != nil && *req.DefaultTaskRamMB > 0 && *req.DefaultTaskRamMB <= maxWorkerHostMemMB {
		if eff := worker.EffectiveMaxMemMB(); eff != nil && *req.DefaultTaskRamMB > *eff {
			msg := fmt.Sprintf("default_task_ram_mb (%d) exceeds the worker's capacity (%d)", *req.DefaultTaskRamMB, *eff)
			respondError(w, reqID, http.StatusBadRequest,
				model.NewValidationError(msg,
					model.FieldError{Field: "default_task_ram_mb", Message: msg}))
			return
		}
		worker.DefaultTaskRamMB = req.DefaultTaskRamMB
	}
	worker.CgroupCPU = req.CgroupCPU
	worker.CgroupMemory = req.CgroupMemory
	if req.GPUs != nil {
		gpus, invalid, overflow := sanitizeWorkerGPUs(req.GPUs)
		if invalid > 0 || overflow > 0 {
			s.logger.Warn("worker registration: dropped GPU entries",
				"name", req.Name, "invalid", invalid, "over_limit", overflow, "limit", maxWorkerGPUs)
		}
		worker.GPUs = gpus
	}
	if req.GPUShare {
		if reason := gpuShareRefusal(req.ServiceMode, req.GPUEnabled, worker.HostID, worker.GPUs); reason != "" {
			s.logger.Warn("worker registration: gpu_share not accepted; its services get whole GPUs",
				"name", req.Name, "group", group, "reason", reason)
		} else {
			worker.GPUShare = true
		}
	}
	// Bind the worker to the registering key. "none" is the anonymous context
	// used when worker auth is disabled; leave those rows unbound ('') so they
	// are adopted if auth is enabled later.
	if workerAuth != nil && !workerAuth.Anonymous {
		worker.KeyID = workerAuth.KeyID
	}
	if worker.Labels == nil {
		worker.Labels = map[string]string{}
	}
	if worker.Datasets == nil {
		worker.Datasets = map[string]string{}
	}
	// One process per row: a resumable service-mode registration gets a new
	// incarnation, written with the row (new or resumed) and returned once.
	if req.ServiceMode && req.Resumable {
		worker.Incarnation = uuid.New().String()
	}

	// A worker_id asks to resume that service-mode row. When it may not be
	// resumed the registration goes on as a new row (a worker whose row an
	// admin removed must still start); the answer's new id tells the worker.
	var resume *store.ServiceWorkerResume
	var old *model.Worker
	if req.WorkerID != "" {
		var reason string
		var err error
		old, reason, err = s.checkServiceWorkerResume(r.Context(), req.WorkerID, worker, workerAuth, req.Resumable)
		if err != nil {
			s.respondInternal(w, r, reqID,
				model.NewInternalError(err.Error()))
			return
		}
		if reason == "" {
			resumed := *worker
			resumed.ID = old.ID
			resumed.RegisteredAt = old.RegisteredAt
			resumed.CurrentTask = old.CurrentTask
			// The key the check found on the row: a row whose key changed
			// since is not resumed.
			res, err := s.store.ResumeServiceWorker(r.Context(), &resumed, old.KeyID)
			if err != nil {
				s.respondInternal(w, r, reqID,
					model.NewInternalError(err.Error()))
				return
			}
			switch {
			case res != nil && res.Outcome == store.ResumeOutcomeResumed:
				resume = res
				worker = &resumed
			case res != nil && res.Outcome == store.ResumeOutcomeRefusedGPUs:
				reason = "the registration's GPU inventory does not contain the GPUs of the worker's running services"
			default:
				reason = "the worker row was removed or changed meanwhile"
			}
		}
		if reason != "" {
			s.logger.Warn("worker registration: not resumed under the requested worker id; registering a new worker",
				"requested_worker_id", truncateUTF8(printableASCII(req.WorkerID), maxLoggedTaskID),
				"name", worker.Name, "group", worker.Group, "reason", reason, "new_worker_id", worker.ID)
		}
	}

	if resume == nil {
		if err := s.store.CreateWorker(r.Context(), worker); err != nil {
			s.respondInternal(w, r, reqID,
				model.NewInternalError(err.Error()))
			return
		}

		s.logger.Info("worker registered", "id", worker.ID, "name", worker.Name, "group", worker.Group, "runtime", worker.Runtime, "gpu", worker.GPUEnabled, "gpu_device", worker.GPUDevice, "datasets", len(worker.Datasets),
			"max_cpus", capLog(worker.MaxCPUs), "max_mem_mb", capLog(worker.MaxMemMB),
			"default_task_cores", capLog(worker.DefaultTaskCores), "default_task_ram_mb", capLog(worker.DefaultTaskRamMB),
			"host_id", worker.HostID, "host_cpus", capLog(worker.HostCPUs), "host_mem_mb", capLog(worker.HostMemMB), "gpus", len(worker.GPUs),
			"peer_addr", worker.PeerAddr, "service_mode", worker.ServiceMode, "gpu_share", worker.GPUShare,
			"artifact_fetch", worker.ArtifactFetch != nil && *worker.ArtifactFetch, "shock_hosts", worker.ShockHosts,
			"artifact_formats", worker.ArtifactFormats, "route_labels", worker.RouteLabels, "exclusive_labels", worker.ExclusiveLabels)
	} else {
		// Key ids only, never key material or the incarnation.
		s.logger.Info("service-mode worker resumed under its worker id",
			"id", worker.ID, "name", worker.Name, "group", worker.Group, "running_services", resume.RunningServices,
			"previous_key_id", old.KeyID, "key_id", worker.KeyID, "was_online", resume.WasOnline,
			"peer_addr", worker.PeerAddr, "gpu_share", worker.GPUShare)
	}
	s.warnGPUOverlap(r.Context(), worker)
	// The caller is a worker, never a server admin or group manager: the
	// peer address is not shown to it.
	resp := *worker
	resp.PeerAddr = ""
	// Not echoed: the answer is no confirmation that the server will hand
	// out Shock image or dataset tasks (the worker routes still show the
	// columns).
	resp.ArtifactFetch, resp.ShockHosts, resp.ArtifactFormats = nil, nil, nil
	// The labels stay in the answer (resp.RouteLabels, ExclusiveLabels): the
	// worker's sign that this server knows them (an exclusive worker refuses
	// to start without the echo).
	if resume != nil || worker.Incarnation != "" {
		respondCreated(w, reqID, &registeredWorkerResponse{
			Worker: resp, Resumed: resume != nil, IssuedIncarnation: worker.Incarnation,
		})
		return
	}
	respondCreated(w, reqID, &resp)
}

// registeredWorkerResponse is the registration answer of a resumed or a
// resumable service-mode worker: the usual worker record plus "resumed":
// true when the row was resumed and "incarnation" when one was issued. No
// other registration answer carries either field.
type registeredWorkerResponse struct {
	model.Worker
	Resumed           bool   `json:"resumed,omitempty"`
	IssuedIncarnation string `json:"incarnation,omitempty"`
}

// keyMayRunServices reports whether the calling worker key may register a
// service-mode worker of group (or resume one): worker authentication is on
// (not the anonymous context) and the key's group list explicitly names
// group.
func keyMayRunServices(wa *WorkerAuthContext, group string) bool {
	return wa != nil && !wa.Anonymous && wa.NamesGroup(group)
}

// validWorkerID reports whether id has the form of the worker ids
// handleRegisterWorker generates: "wrk_" and a UUID in its canonical
// lower-case form.
func validWorkerID(id string) bool {
	rest, ok := strings.CutPrefix(id, "wrk_")
	if !ok || len(rest) != 36 {
		return false
	}
	u, err := uuid.Parse(rest)
	return err == nil && u.String() == rest
}

// checkServiceWorkerResume decides whether the registration of worker (built
// from the request: service mode, name, group, host id; its id not yet
// chosen), made with worker key wa, may resume the worker row id. It returns
// the stored row and "" when it may, else why not (logged by the caller;
// never the key). The conditions: the registration is in service mode and
// carries "resumable": true (resumable); the key may run services in the
// group (keyMayRunServices: a service-mode registration without it has
// already been refused); id has the form of a worker id (checked before any
// lookup); the row exists, is a service-mode row and has the registration's
// name, group and host id, both non-empty; the row's key is the caller's,
// or none, or one that can no longer authenticate (KeyIDAuthenticates:
// deleted, disabled, expired, unknown or no longer naming the group), so a
// second key of the group
// cannot take over a row whose key still works. ResumeServiceWorker repeats
// the row conditions (the key: the returned row's) in its write and checks
// the GPU inventory. An error is a failed lookup.
func (s *Server) checkServiceWorkerResume(ctx context.Context, id string, worker *model.Worker, wa *WorkerAuthContext, resumable bool) (*model.Worker, string, error) {
	switch {
	case !worker.ServiceMode:
		return nil, "the registration is not in service mode", nil
	case !resumable:
		return nil, `the registration does not carry "resumable": true`, nil
	case !keyMayRunServices(wa, worker.Group):
		return nil, "worker authentication is off or the worker key does not name the group", nil
	case !validWorkerID(id):
		return nil, "worker_id is not a worker id", nil
	}
	old, err := s.store.GetWorker(ctx, id)
	if err != nil {
		return nil, "", fmt.Errorf("read worker %s: %w", id, err)
	}
	switch {
	case old == nil:
		return nil, "no worker with this id", nil
	case !old.ServiceMode:
		return nil, "the worker is not a service-mode worker", nil
	case old.Name != worker.Name:
		return nil, "the worker has another name", nil
	case old.Group != worker.Group:
		return nil, "the worker is in another group", nil
	case old.HostID == "" || worker.HostID == "":
		return nil, "the worker or the registration has no host id", nil
	case old.HostID != worker.HostID:
		return nil, "the worker has another host id", nil
	}
	if old.KeyID != "" && old.KeyID != wa.KeyID {
		live, err := s.workerAuth.KeyIDAuthenticates(ctx, old.KeyID, old.Group)
		if err != nil {
			return nil, "", fmt.Errorf("check the key of worker %s: %w", id, err)
		}
		if live {
			return nil, "the worker row is bound to another worker key that is still valid", nil
		}
	}
	return old, "", nil
}

// warnGPUOverlap logs a WARN for every online worker on the registering GPU
// worker's host that reports some of the same GPU UUIDs: the two would hand
// out the same devices. It never rejects: a restarted worker's previous row
// stays online until the reaper removes it.
func (s *Server) warnGPUOverlap(ctx context.Context, worker *model.Worker) {
	if !worker.GPUEnabled || worker.HostID == "" || len(worker.GPUs) == 0 {
		return
	}
	others, err := s.store.ListWorkers(ctx)
	if err != nil {
		s.logger.Debug("worker registration: list workers for GPU overlap check", "error", err)
		return
	}
	for _, o := range findGPUOverlaps(worker, others) {
		s.logger.Warn("worker registration: GPUs also reported by another online worker on the same host; both may hand out the same devices (give each worker disjoint GPUs with --gpu-id; ignore if the other worker is this worker's previous registration, which stays online until it times out)",
			"worker_id", worker.ID, "worker_name", worker.Name,
			"other_worker_id", o.worker.ID, "other_worker_name", o.worker.Name,
			"host_id", worker.HostID, "gpu_uuids", strings.Join(o.uuids, ","))
	}
}

// gpuOverlap is another worker that reports some of the same GPUs.
type gpuOverlap struct {
	worker *model.Worker
	uuids  []string // in common, in the registering worker's inventory order
}

// findGPUOverlaps returns the workers among others, other than w, that are
// online, share w's non-empty host_id and report a GPU UUID w also reports,
// with the UUIDs in common. Nothing is returned when w is not GPU-enabled or
// reports no host id or no GPUs.
func findGPUOverlaps(w *model.Worker, others []*model.Worker) []gpuOverlap {
	if !w.GPUEnabled || w.HostID == "" || len(w.GPUs) == 0 {
		return nil
	}
	var out []gpuOverlap
	for _, o := range others {
		if o == nil || o.ID == w.ID || o.State != model.WorkerStateOnline || o.HostID != w.HostID || len(o.GPUs) == 0 {
			continue
		}
		theirs := make(map[string]bool, len(o.GPUs))
		for _, g := range o.GPUs {
			if g.UUID != "" {
				theirs[g.UUID] = true
			}
		}
		var common []string
		for _, g := range w.GPUs {
			if g.UUID != "" && theirs[g.UUID] {
				common = append(common, g.UUID)
			}
		}
		if len(common) > 0 {
			out = append(out, gpuOverlap{worker: o, uuids: common})
		}
	}
	return out
}

// Limits on worker-reported GPU metadata (#323). Oversized input is trimmed,
// never rejected: GPU metadata must not fail a registration.
const (
	maxWorkerGPUs     = 64
	maxWorkerGPUIndex = 1023
	// Upper bounds for self-reported host capacity; anything above is treated
	// as not reported.
	maxWorkerHostCPUs  = 16384
	maxWorkerHostMemMB = 1 << 30 // 1 PiB
	maxWorkerSlots     = 1024
	// maxWorkerRegisterBody caps the registration request body.
	maxWorkerRegisterBody = 1 << 20
	maxGPUFieldLength     = 128
	// maxWorkerHeartbeatBody caps the heartbeat request body (#323).
	maxWorkerHeartbeatBody = 64 << 10
	// maxLoggedTaskID caps a worker-sent task id in a log line.
	maxLoggedTaskID = 128
	// maxServiceTaskIDLen is the longest task_id a services entry may have.
	maxServiceTaskIDLen = 128
	// maxLoggedErrorLen caps the text of an error about worker-sent data in
	// a log line (it may quote the data).
	maxLoggedErrorLen = 256
)

// Limits on a registration's shock_hosts.
const (
	maxWorkerShockHosts      = 32
	maxWorkerShockHostLength = 255
)

// validShockHosts checks a registration's shock_hosts and returns them
// normalised (staging.NormalizeShockHost: ASCII host names or [IPv6], an
// optional port, lower case, :443 dropped), without duplicates, in the
// order sent. nil (not sent) stays nil; an empty list stays empty. More
// than maxWorkerShockHosts entries, an entry longer than
// maxWorkerShockHostLength or an invalid entry is an error naming it.
func validShockHosts(hosts []string) ([]string, error) {
	if hosts == nil {
		return nil, nil
	}
	if len(hosts) > maxWorkerShockHosts {
		return nil, fmt.Errorf("shock_hosts: at most %d hosts, got %d", maxWorkerShockHosts, len(hosts))
	}
	out := make([]string, 0, len(hosts))
	for i, h := range hosts {
		if len(h) > maxWorkerShockHostLength {
			return nil, fmt.Errorf("shock_hosts[%d]: longer than %d bytes", i, maxWorkerShockHostLength)
		}
		n, err := staging.NormalizeShockHost(h)
		if err != nil {
			return nil, fmt.Errorf("shock_hosts[%d]: %w", i, err)
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out, nil
}

// Limits on a registration's artifact_formats.
const maxWorkerArtifactFormats = 16

// artifactFormatPattern is one artifact format name: 1 to 32 characters,
// lower-case letters, digits, '.', '_' and '-', starting with a letter or
// digit.
var artifactFormatPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// validArtifactFormats checks a registration's artifact_formats and returns
// them without duplicates, sorted. nil (not sent) stays nil; an empty list
// stays empty. More than maxWorkerArtifactFormats entries or an invalid
// name is an error. Well-formed names the server does not know are kept: it
// only ever matches the formats it knows.
func validArtifactFormats(formats []string) ([]string, error) {
	if formats == nil {
		return nil, nil
	}
	if len(formats) > maxWorkerArtifactFormats {
		return nil, fmt.Errorf("artifact_formats: at most %d formats, got %d", maxWorkerArtifactFormats, len(formats))
	}
	out := make([]string, 0, len(formats))
	for i, f := range formats {
		if !artifactFormatPattern.MatchString(f) {
			return nil, fmt.Errorf("artifact_formats[%d]: %q is not a format name (1 to 32 characters of [a-z0-9._-], starting with a letter or digit)", i, f)
		}
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	slices.Sort(out)
	return out, nil
}

// gpuShareRefusal is why a registration's gpu_share is not accepted, "" when
// it is: the worker must be a service-mode GPU worker with a host id and a
// non-empty (sanitised) GPU inventory whose every entry reports its total
// memory and has a UUID no other entry has. CheckoutTask's share-row test
// repeats the parts it can see on the stored row.
func gpuShareRefusal(serviceMode, gpuEnabled bool, hostID string, gpus []model.GPUInfo) string {
	switch {
	case !serviceMode:
		return "gpu_share requires service_mode"
	case !gpuEnabled:
		return "gpu_share requires gpu_enabled"
	case hostID == "":
		return "gpu_share requires a host id"
	case len(gpus) == 0:
		return "gpu_share requires a GPU inventory"
	}
	seen := make(map[string]bool, len(gpus))
	for _, g := range gpus {
		if g.MemTotalMB <= 0 {
			return fmt.Sprintf("GPU %d (%s) reports no total memory", g.Index, g.UUID)
		}
		if seen[g.UUID] {
			return fmt.Sprintf("GPU uuid %s appears more than once in the inventory", g.UUID)
		}
		seen[g.UUID] = true
	}
	return ""
}

// sanitizeWorkerGPUs drops entries with a negative index or an empty uuid,
// keeps at most maxWorkerGPUs of the rest and truncates their strings to
// maxGPUFieldLength bytes. It returns the kept entries (never nil) and the
// number dropped as invalid and as over the limit.
func sanitizeWorkerGPUs(in []model.GPUInfo) (out []model.GPUInfo, invalid, overflow int) {
	out = make([]model.GPUInfo, 0, min(len(in), maxWorkerGPUs))
	for _, g := range in {
		g.UUID = printableASCII(g.UUID)
		g.Name = printableASCII(g.Name)
		if g.Index < 0 || g.Index > maxWorkerGPUIndex || g.UUID == "" ||
			g.MemTotalMB < 0 || g.MemTotalMB > maxWorkerHostMemMB {
			invalid++
			continue
		}
		if len(out) == maxWorkerGPUs {
			overflow++
			continue
		}
		g.UUID = truncateUTF8(g.UUID, maxGPUFieldLength)
		g.Name = truncateUTF8(g.Name, maxGPUFieldLength)
		out = append(out, g)
	}
	return out, invalid, overflow
}

// printableASCII drops every byte of s outside printable ASCII, so worker-
// supplied GPU strings are safe to show in logs, the UI and metric labels.
func printableASCII(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return -1
		}
		return r
	}, s)
}

// truncateUTF8 cuts s to at most n bytes without splitting a UTF-8 sequence.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// handleWorkerHeartbeat updates a worker's last_seen timestamp and, when the
// body carries it, its live usage (#323). Order: touch (last_seen, usage),
// reconcile of running_tasks, service statuses (service-mode worker only),
// cancelled-task lookup for the answer.
// PUT /api/v1/workers/{id}/heartbeat
func (s *Server) handleWorkerHeartbeat(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	id := chi.URLParam(r, "id")

	worker, ok := s.authorizeWorker(w, r, id)
	if !ok {
		return
	}

	// If worker was marked offline (e.g., by heartbeat timeout), bring it back online.
	if worker.State == model.WorkerStateOffline {
		worker.State = model.WorkerStateOnline
		s.logger.Info("worker back online after heartbeat", "id", worker.ID, "name", worker.Name)
	}

	// Parse the optional heartbeat body. An empty/missing body is valid and means
	// the worker is reporting no in-flight tasks (backward compatible; service
	// tasks are then not reconciled at all, see running below). An
	// oversized or malformed body still counts as a heartbeat (last_seen is
	// updated, as before) and is answered with 400 after the update.
	var req heartbeatBody
	var bodyErr error
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxWorkerHeartbeatBody)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
			bodyErr = err
		}
	}
	// Service statuses: only from a service-mode worker; a list that is too
	// long or not a list is ignored (never fails the heartbeat).
	now := time.Now().UTC()
	var services []model.ServiceReport
	if bodyErr == nil {
		services = s.heartbeatServices(worker, req.Services, now)
	}
	var usage *model.WorkerUsage
	if bodyErr == nil {
		usage = s.heartbeatUsage(worker, req)
	}

	// One targeted UPDATE of state, last_seen, peer_addr and (when sent)
	// usage: a full-row UpdateWorker here races with CheckoutTask's
	// current_task write.
	worker.LastSeen = now
	if err := s.store.TouchWorker(r.Context(), worker.ID, worker.State, worker.LastSeen, peerAddr(r), usage); err != nil {
		s.respondInternal(w, r, reqID,
			model.NewInternalError(err.Error()))
		return
	}

	if bodyErr != nil {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: "invalid heartbeat body: " + bodyErr.Error(),
		})
		return
	}

	// running is nil when the body had no running_tasks field (an older
	// worker, or an empty body) and a non-nil slice when it had one, empty
	// included: the reconcile looks at service tasks only in the second case.
	var running []string
	if req.RunningTasks != nil {
		running = *req.RunningTasks
		if running == nil {
			running = []string{}
		}
	}

	// Reconcile orphaned tasks: any task the DB still attributes to this worker
	// (RUNNING) that the worker no longer reports — and that is past the grace
	// window — is requeued. This recovers tasks orphaned by a server restart.
	// Services follow the two-strike rule instead (see ReconcileWorkerTasks).
	if requeued, err := s.store.ReconcileWorkerTasks(r.Context(), worker.ID, running, defaultWorkerTimeout); err != nil {
		s.logger.Error("heartbeat: reconcile worker tasks", "worker_id", worker.ID, "error", err)
	} else if len(requeued) > 0 {
		s.logger.Warn("requeued orphaned tasks from heartbeat reconcile",
			"worker_id", worker.ID, "tasks", requeued)
	}

	// Store the reported service statuses after the reconcile, so a service
	// the reconcile has just ended is not written (the store writes only
	// RUNNING services of this worker). A store error never fails the
	// heartbeat.
	if len(services) > 0 {
		if ignored, err := s.store.UpdateServiceStatuses(r.Context(), worker.ID, services, now); err != nil {
			s.logger.Error("heartbeat: store service statuses", "worker_id", worker.ID, "error", err)
		} else if len(ignored) > 0 {
			logged := make([]string, len(ignored))
			for i, id := range ignored {
				logged[i] = truncateUTF8(id, maxLoggedTaskID)
			}
			s.logger.Debug("heartbeat: service statuses ignored (not a RUNNING service of this worker)",
				"worker_id", worker.ID, "tasks", logged)
		}
	}
	s.heartbeatGPUShare(r.Context(), worker, req.GPUShare)

	// Tell the worker which of its running tasks have been cancelled so it can
	// kill the underlying process and free resources; this includes every
	// listed service task the server has already ended (terminal in the
	// database) and, whether listed or not (running_tasks absent included),
	// every RUNNING service of this worker with a stop request or whose
	// submission is cancelled or gone.
	cancelTasks, err := s.store.CancelledTasksForWorker(r.Context(), worker.ID, running)
	if err != nil {
		s.logger.Error("heartbeat: cancelled tasks lookup", "worker_id", worker.ID, "error", err)
	}

	respondOK(w, reqID, model.HeartbeatResponse{
		WorkerID:    worker.ID,
		State:       worker.State,
		CancelTasks: cancelTasks,
	})
}

// heartbeatBody is the server-side decode target for model.HeartbeatRequest.
// The usage fields stay raw so that a malformed usage value is dropped by
// heartbeatUsage instead of failing the heartbeat (#323); running_tasks is
// decoded strictly, as before, into a pointer so that an absent (or null)
// field (nil) is told apart from an empty list. services stays raw too: it
// is looked at only for a service-mode worker (heartbeatServices), and a bad
// entry is skipped rather than failing the heartbeat.
type heartbeatBody struct {
	RunningTasks *[]string       `json:"running_tasks"`
	Host         json.RawMessage `json:"host"`
	GPUs         json.RawMessage `json:"gpu_usage"`
	Services     json.RawMessage `json:"services"`
	// GPUShare is a service-mode worker's actual GPU-sharing state (nil:
	// field absent, an older worker). Only false is acted on: it clears a
	// stored gpu_share (heartbeatGPUShare); a heartbeat never sets it.
	GPUShare *bool `json:"gpu_share"`
}

// heartbeatGPUShare clears the stored gpu_share of a service-mode worker
// whose heartbeat says it does not share GPUs (gpu_share present and
// false), with one WARN when it changed the row. An absent field and true
// change nothing: only registration and resume set gpu_share, after their
// checks. A store error is logged and never fails the heartbeat.
func (s *Server) heartbeatGPUShare(ctx context.Context, worker *model.Worker, gpuShare *bool) {
	if !worker.ServiceMode || gpuShare == nil || *gpuShare || !worker.GPUShare {
		return
	}
	cleared, err := s.store.ClearWorkerGPUShare(ctx, worker.ID)
	if err != nil {
		s.logger.Error("heartbeat: clear gpu_share", "worker_id", worker.ID, "error", err)
		return
	}
	if cleared {
		s.logger.Warn("heartbeat: worker reports it does not share GPUs; gpu_share cleared, its GPU services are placed by count again",
			"worker_id", worker.ID, "name", worker.Name)
	}
}

// heartbeatServices decodes, normalises and validates the services list of
// a heartbeat body. It returns nothing for a worker that is not in service
// mode (one DEBUG when the field was sent) and for an absent or null field.
// For a service-mode worker, a list of more than model.MaxHeartbeatServices
// entries is ignored as a whole with one WARN (worker id, count), and so is a
// value that is not a list; the rest of the heartbeat is unaffected. An entry
// that cannot be decoded, has no task_id, a task_id longer than
// maxServiceTaskIDLen bytes or holding a byte outside 0x21..0x7e, or fails
// model.ServiceStatus.Validate is skipped with one WARN naming the task id
// (cut to maxLoggedTaskID bytes) and the reason (a decode error cut to
// maxLoggedErrorLen bytes). When a task id appears more than once the last
// entry wins (in its own position of the result).
func (s *Server) heartbeatServices(worker *model.Worker, raw json.RawMessage, now time.Time) []model.ServiceReport {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if !worker.ServiceMode {
		s.logger.Debug("heartbeat: ignoring services from a worker not in service mode", "worker_id", worker.ID)
		return nil
	}
	var entries []json.RawMessage
	if !isJSONKind(trimmed, '[') || json.Unmarshal(trimmed, &entries) != nil {
		s.logger.Warn("heartbeat: ignoring services: not a list", "worker_id", worker.ID)
		return nil
	}
	if len(entries) > model.MaxHeartbeatServices {
		s.logger.Warn("heartbeat: ignoring services: too many entries",
			"worker_id", worker.ID, "count", len(entries), "limit", model.MaxHeartbeatServices)
		return nil
	}
	var out []model.ServiceReport
	pos := make(map[string]int, len(entries))
	for _, e := range entries {
		var rep model.ServiceReport
		if err := json.Unmarshal(e, &rep); err != nil {
			// Name the task when at least task_id decodes.
			var id struct {
				TaskID string `json:"task_id"`
			}
			_ = json.Unmarshal(e, &id)
			s.logger.Warn("heartbeat: skipping a service status that cannot be decoded",
				"worker_id", worker.ID, "task_id", truncateUTF8(id.TaskID, maxLoggedTaskID),
				"error", truncateUTF8(err.Error(), maxLoggedErrorLen))
			continue
		}
		if rep.TaskID == "" {
			s.logger.Warn("heartbeat: skipping a service status without task_id", "worker_id", worker.ID)
			continue
		}
		if reason := checkServiceTaskID(rep.TaskID); reason != "" {
			s.logger.Warn("heartbeat: skipping a service status with an invalid task_id",
				"worker_id", worker.ID, "task_id", truncateUTF8(rep.TaskID, maxLoggedTaskID), "error", reason)
			continue
		}
		rep.Normalize()
		if err := rep.Validate(now); err != nil {
			s.logger.Warn("heartbeat: skipping an invalid service status",
				"worker_id", worker.ID, "task_id", truncateUTF8(rep.TaskID, maxLoggedTaskID), "error", err)
			continue
		}
		if i, dup := pos[rep.TaskID]; dup {
			out[i] = rep
			continue
		}
		pos[rep.TaskID] = len(out)
		out = append(out, rep)
	}
	return out
}

// checkServiceTaskID returns why id may not be the task_id of a services
// entry ("" when it may): longer than maxServiceTaskIDLen bytes, or a byte
// outside printable ASCII without the space (0x21..0x7e).
func checkServiceTaskID(id string) string {
	if len(id) > maxServiceTaskIDLen {
		return fmt.Sprintf("task_id is longer than %d bytes", maxServiceTaskIDLen)
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; c < 0x21 || c > 0x7e {
			return "task_id must contain only printable ASCII characters (0x21-0x7e)"
		}
	}
	return ""
}

// hostUsageWire and gpuUsageWire mirror model.HostUsage and model.GPUUsage
// with numbers as json.Number, so a value out of float64 range (1e999) is
// dropped by the sanitiser rather than failing the decode.
type hostUsageWire struct {
	Load1           json.Number `json:"load1"`
	Load5           json.Number `json:"load5"`
	MemTotalMB      json.Number `json:"mem_total_mb"`
	MemAvailableMB  json.Number `json:"mem_available_mb"`
	PSICPUSomeAvg10 json.Number `json:"psi_cpu_some_avg10"`
	PSIMemSomeAvg10 json.Number `json:"psi_mem_some_avg10"`
	SampledAt       string      `json:"sampled_at"`
}

type gpuUsageWire struct {
	UUID      string      `json:"uuid"`
	MemUsedMB json.Number `json:"mem_used_mb"`
	UtilPct   json.Number `json:"util_pct"`
}

// heartbeatUsage decodes and sanitises the usage in a heartbeat body. It
// returns nil when the body carries no usable usage, which leaves the stored
// usage untouched. Usage is telemetry, so bad values never fail the
// heartbeat: wrongly typed fields are ignored and sanitizeHostUsage /
// sanitizeGPUUsage drop the rest. Details are logged at DEBUG only.
func (s *Server) heartbeatUsage(worker *model.Worker, req heartbeatBody) *model.WorkerUsage {
	var usage model.WorkerUsage
	if isJSONKind(req.Host, '{') {
		var hw hostUsageWire
		if err := json.Unmarshal(req.Host, &hw); err != nil {
			s.logger.Debug("heartbeat: ignoring undecodable host usage fields", "worker_id", worker.ID, "error", err)
		}
		usage.Host = sanitizeHostUsage(hw)
	}
	if isJSONKind(req.GPUs, '[') {
		var gw []gpuUsageWire
		if err := json.Unmarshal(req.GPUs, &gw); err != nil {
			s.logger.Debug("heartbeat: ignoring undecodable GPU usage fields", "worker_id", worker.ID, "error", err)
		}
		gpus, dropped := sanitizeGPUUsage(gw, worker.GPUs)
		if dropped > 0 {
			s.logger.Debug("heartbeat: dropped GPU usage entries", "worker_id", worker.ID, "dropped", dropped)
		}
		usage.GPUs = gpus
	}
	if usage.Host == nil && len(usage.GPUs) == 0 {
		return nil
	}
	return &usage
}

// isJSONKind reports whether raw is a JSON value starting with open ('{' for
// an object, '[' for an array).
func isJSONKind(raw json.RawMessage, open byte) bool {
	raw = bytes.TrimLeft(raw, " \t\r\n")
	return len(raw) > 0 && raw[0] == open
}

// sanitizeHostUsage converts a decoded host sample, leaving every absent,
// non-finite, negative or out-of-range number at zero (nil for the optional
// PSI values). It returns nil when sampled_at is missing or unparsable or when
// no number could be parsed, so a malformed host object never replaces a good
// stored sample.
func sanitizeHostUsage(in hostUsageWire) *model.HostUsage {
	sampledAt, err := time.Parse(time.RFC3339Nano, in.SampledAt)
	if err != nil {
		return nil
	}
	h := &model.HostUsage{SampledAt: sampledAt.UTC()}
	var ok, parsed bool
	h.Load1, ok = usageFloat(in.Load1)
	parsed = parsed || ok
	h.Load5, ok = usageFloat(in.Load5)
	parsed = parsed || ok
	h.MemTotalMB, ok = usageInt(in.MemTotalMB, maxWorkerHostMemMB)
	parsed = parsed || ok
	h.MemAvailableMB, ok = usageInt(in.MemAvailableMB, maxWorkerHostMemMB)
	parsed = parsed || ok
	if v, ok := usageFloat(in.PSICPUSomeAvg10); ok {
		h.PSICPUSomeAvg10 = &v
		parsed = true
	}
	if v, ok := usageFloat(in.PSIMemSomeAvg10); ok {
		h.PSIMemSomeAvg10 = &v
		parsed = true
	}
	if !parsed {
		return nil
	}
	return h
}

// sanitizeGPUUsage keeps the entries whose uuid (reduced to printable ASCII)
// is in the worker's registered inventory, once per uuid and at most
// len(inventory) entries. Invalid numbers make that field absent and
// util_pct is clamped to 100. It returns the kept entries (nil if none) and
// the number dropped.
func sanitizeGPUUsage(in []gpuUsageWire, inventory []model.GPUInfo) (out []model.GPUUsage, dropped int) {
	known := make(map[string]bool, len(inventory))
	for _, g := range inventory {
		known[g.UUID] = true
	}
	seen := make(map[string]bool, len(inventory))
	for _, g := range in {
		uuid := truncateUTF8(printableASCII(g.UUID), maxGPUFieldLength)
		if !known[uuid] || seen[uuid] || len(out) >= len(inventory) {
			dropped++
			continue
		}
		seen[uuid] = true
		u := model.GPUUsage{UUID: uuid}
		if v, ok := usageInt(g.MemUsedMB, maxWorkerHostMemMB); ok {
			u.MemUsedMB = &v
		}
		if v, ok := usageFloat(g.UtilPct); ok {
			v = min(v, 100)
			u.UtilPct = &v
		}
		out = append(out, u)
	}
	return out, dropped
}

// usageFloat parses a usage number, reporting false for an absent,
// non-finite or negative value.
func usageFloat(n json.Number) (float64, bool) {
	if n == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(string(n), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	return v, true
}

// usageInt parses a usage integer in 0..limit, reporting false otherwise.
func usageInt(n json.Number, limit int64) (int64, bool) {
	v, err := strconv.ParseInt(string(n), 10, 64)
	if err != nil || v < 0 || v > limit {
		return 0, false
	}
	return v, true
}

// ServicesNeedServiceMode is the 403 message of GET
// /api/v1/workers/{id}/services for a worker row not in service mode.
const ServicesNeedServiceMode = "only a service-mode worker has services"

// handleWorkerServices answers which services the server holds the worker
// responsible for: its RUNNING service tasks (at most
// model.MaxHeartbeatServices), each as checkout hands a task out but without
// any credential or secret, with whether a stop was requested and whether
// its submission is live. Authorized like the heartbeat (authorizeWorker),
// and like checkout a key that may no longer join the worker's group gets
// 403; only a service-mode worker row may ask (403 otherwise).
// GET /api/v1/workers/{id}/services
func (s *Server) handleWorkerServices(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	id := chi.URLParam(r, "id")

	worker, ok := s.authorizeWorker(w, r, id)
	if !ok {
		return
	}
	if !s.keyStillJoinsGroup(w, r, worker, "services") {
		return
	}
	if !worker.ServiceMode {
		respondError(w, reqID, http.StatusForbidden, &model.APIError{
			Code:    model.ErrForbidden,
			Message: ServicesNeedServiceMode,
		})
		return
	}

	// One more than the limit tells a cut list from a full one.
	services, err := s.store.RunningServicesForWorker(r.Context(), worker.ID, model.MaxHeartbeatServices+1)
	if err != nil {
		s.respondInternal(w, r, reqID,
			model.NewInternalError(err.Error()))
		return
	}
	if len(services) > model.MaxHeartbeatServices {
		s.logger.Warn("worker services: more running services than one answer holds; answering the oldest",
			"worker_id", worker.ID, "limit", model.MaxHeartbeatServices)
		services = services[:model.MaxHeartbeatServices]
	}
	if services == nil {
		services = []model.AssignedService{}
	}
	respondOK(w, reqID, services)
}

// keyStillJoinsGroup reports whether the calling worker key may still join
// worker's group (a key whose groups were narrowed after registration may
// not). When it may not, it logs a WARN naming route and answers 403.
func (s *Server) keyStillJoinsGroup(w http.ResponseWriter, r *http.Request, worker *model.Worker, route string) bool {
	wa := WorkerAuthFromContext(r.Context())
	if wa == nil || wa.CanJoinGroup(worker.Group) {
		return true
	}
	s.logger.Warn("worker "+route+" denied: key no longer allows group",
		"worker_id", worker.ID, "key_id", wa.KeyID, "group", worker.Group)
	respondError(w, RequestIDFromContext(r.Context()), http.StatusForbidden, &model.APIError{
		Code:    model.ErrForbidden,
		Message: "worker key does not allow group: " + worker.Group,
	})
	return false
}

// handleWorkerCheckout finds and assigns a QUEUED worker task to the worker.
// GET /api/v1/workers/{id}/work
// Returns 200 with task or 204 No Content if no work available.
func (s *Server) handleWorkerCheckout(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	id := chi.URLParam(r, "id")

	worker, ok := s.authorizeWorker(w, r, id)
	if !ok {
		return
	}

	// A key whose groups were narrowed after registration must stop receiving
	// tasks for the group it can no longer join.
	if !s.keyStillJoinsGroup(w, r, worker, "checkout") {
		return
	}

	task, err := s.store.CheckoutTask(r.Context(), id, worker.Group, worker.Runtime)
	if err != nil {
		s.respondInternal(w, r, reqID,
			model.NewInternalError(err.Error()))
		return
	}

	if task == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	s.logger.Debug("task checked out", "worker_id", id, "task_id", task.ID, "group", worker.Group)
	respondOK(w, reqID, task)
}

// handleWorkerTaskStatus allows a worker to report task state updates.
// PUT /api/v1/workers/{id}/tasks/{tid}/status
//
// Guards: the task must not already be terminal, the target state must be
// non-terminal (terminal results go through /complete, which stamps
// completed_at and outputs — this endpoint could otherwise terminalize with
// neither, F-L), and the reporting worker must own the task (external_id).
// The calling key must be the one bound to the worker id (authorizeWorker);
// the task checks defend against stale or duplicate workers.
func (s *Server) handleWorkerTaskStatus(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	workerID := chi.URLParam(r, "id")
	tid := chi.URLParam(r, "tid")

	if _, ok := s.authorizeWorker(w, r, workerID); !ok {
		return
	}

	var req struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: "invalid JSON body: " + err.Error(),
		})
		return
	}

	task, err := s.store.GetTask(r.Context(), tid)
	if err != nil {
		s.respondInternal(w, r, reqID,
			model.NewInternalError(err.Error()))
		return
	}
	if task == nil {
		respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("task", tid))
		return
	}

	newState := model.TaskState(req.State)
	if task.State.IsTerminal() {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrConflict,
			Message: "task " + tid + " is already terminal (" + string(task.State) + ")",
		})
		return
	}
	if newState.IsTerminal() {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrConflict,
			Message: "terminal state " + req.State + " must be reported via the complete endpoint",
		})
		return
	}
	// Ownership: external_id = the assigned worker id after checkout, '' after
	// a requeue, and the new worker's id after re-checkout — a late report
	// from a previous owner is always distinguishable (F-K).
	if task.ExternalID != workerID {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrConflict,
			Message: "task " + tid + " is not assigned to worker " + workerID,
		})
		return
	}
	if !task.State.CanTransitionTo(newState) {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrConflict,
			Message: "cannot transition task from " + string(task.State) + " to " + req.State,
		})
		return
	}

	// State-column-only CAS: a full-row write here could clobber concurrent
	// checkout/requeue writes (external_id, started_at — the F-J clobber class).
	applied, err := s.store.CASTaskState(r.Context(), tid, task.State, newState)
	if err != nil {
		s.respondInternal(w, r, reqID,
			model.NewInternalError(err.Error()))
		return
	}
	if !applied {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrConflict,
			Message: "task " + tid + " changed state concurrently",
		})
		return
	}

	respondOK(w, reqID, map[string]any{"task_id": task.ID, "state": newState})
}

// ServiceSuccessRefused is the 400 message of a SUCCESS report for a service
// task (handleWorkerTaskComplete).
const ServiceSuccessRefused = "a service does not complete; report FAILED, or SKIPPED after a cancel"

// ServiceStoppedWithoutCancel is the line appended to the stderr of a
// service task whose worker reported SKIPPED while its submission was not
// cancelled; the report is stored as FAILED (handleWorkerTaskComplete).
const ServiceStoppedWithoutCancel = "service stopped by its worker without a cancel"

// ServiceModeNeedsHostID is the 400 message of a service-mode registration
// without a valid host id.
const ServiceModeNeedsHostID = "a service-mode worker must report a host id"

// ServiceModeNeedsWorkerAuth is the 403 message of a service-mode
// registration while worker authentication is not required.
const ServiceModeNeedsWorkerAuth = "service mode requires worker authentication (register with a worker key that names the group)"

// handleWorkerTaskComplete allows a worker to report task completion.
// PUT /api/v1/workers/{id}/tasks/{tid}/complete
//
// state must be terminal (SUCCESS, FAILED, SKIPPED) or omitted (decided from
// the exit code); anything else is 400. For a service task it must be given
// and must not be SUCCESS (400); SKIPPED is accepted only when the task's
// submission is CANCELLED or the task has a stop request (a cancel kept it
// RUNNING until this report, which frees its charges), otherwise it is stored
// as FAILED (stderr gets ServiceStoppedWithoutCancel), so a service
// submission never completes through a SKIPPED step.
func (s *Server) handleWorkerTaskComplete(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	workerID := chi.URLParam(r, "id")
	tid := chi.URLParam(r, "tid")

	if _, ok := s.authorizeWorker(w, r, workerID); !ok {
		return
	}

	var req struct {
		State      string         `json:"state"`
		ExitCode   *int           `json:"exit_code"`
		Stdout     string         `json:"stdout"`
		Stderr     string         `json:"stderr"`
		Outputs    map[string]any `json:"outputs"`
		StageInMs  *int64         `json:"stage_in_ms"`
		StageOutMs *int64         `json:"stage_out_ms"`
		// Permanent (#273): the worker's execution error wrapped
		// validate.ErrInputValidation. Absent (an older worker, or a normal
		// failure) leaves retry behavior unchanged.
		Permanent bool `json:"permanent"`
		// RetryCount is the task's retry_count when the worker checked it
		// out. Absent from an older worker: not compared.
		RetryCount *int `json:"retry_count"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, reqID, http.StatusBadRequest, &model.APIError{
			Code:    model.ErrValidation,
			Message: "invalid JSON body: " + err.Error(),
		})
		return
	}
	// Completion ends a task: only a terminal state (or none, decided from
	// the exit code below) is accepted. Anything else, e.g. QUEUED, would put
	// the task back in the queue while its worker may still run it.
	if req.State != "" && !model.TaskState(req.State).IsTerminal() {
		respondError(w, reqID, http.StatusBadRequest, model.NewValidationError(
			fmt.Sprintf("state must be SUCCESS, FAILED or SKIPPED (or omitted), got %q", req.State),
			model.FieldError{Field: "state", Message: "not a terminal task state"}))
		return
	}

	task, err := s.store.GetTask(r.Context(), tid)
	if err != nil {
		s.respondInternal(w, r, reqID,
			model.NewInternalError(err.Error()))
		return
	}
	if task == nil {
		respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("task", tid))
		return
	}

	// The guards below defend against stale or duplicate workers — a requeued
	// task re-reported by its former owner, or a double report after a retry.
	// Key-to-worker binding is enforced by authorizeWorker above.
	if task.State.IsTerminal() {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrConflict,
			Message: "task " + tid + " is already terminal (" + string(task.State) + ")",
		})
		return
	}
	// Ownership: external_id = the assigned worker id after checkout, '' after
	// a requeue, and the new worker's id after re-checkout — a late report
	// from a previous owner is always distinguishable (F-K).
	if task.ExternalID != workerID {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrConflict,
			Message: "task " + tid + " is not assigned to worker " + workerID,
		})
		return
	}

	// A report the worker repeats because the answer was lost may arrive after
	// the scheduler retried the task under the same id and the same worker
	// checked it out again: it is the result of the earlier attempt.
	if req.RetryCount != nil && *req.RetryCount != task.RetryCount {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrConflict,
			Message: fmt.Sprintf("result is of another attempt of task %s (retry_count %d, now %d)", tid, *req.RetryCount, task.RetryCount),
		})
		return
	}

	newState := model.TaskState(req.State)
	// A service does not complete: a model server that exits has failed. Its
	// worker reports FAILED or SKIPPED (cancelled) explicitly, never SUCCESS,
	// and never leaves the state to the exit code. SKIPPED stands only after
	// a cancel of the submission; otherwise it is stored as FAILED.
	stoppedWithoutCancel := false
	if task.IsService {
		if newState == "" {
			respondError(w, reqID, http.StatusBadRequest, model.NewValidationError(
				"a service task must report its state explicitly; report FAILED or SKIPPED",
				model.FieldError{Field: "state", Message: "required for a service task"}))
			return
		}
		if newState == model.TaskStateSuccess {
			respondError(w, reqID, http.StatusBadRequest, model.NewValidationError(
				ServiceSuccessRefused,
				model.FieldError{Field: "state", Message: "SUCCESS is not accepted for a service task"}))
			return
		}
		// A stop request (set by the cancel that kept the service RUNNING)
		// is a cancel too.
		if newState == model.TaskStateSkipped && task.ServiceStopRequestedAt == nil {
			sub, err := s.store.GetSubmission(r.Context(), task.SubmissionID)
			if err != nil {
				s.respondInternal(w, r, reqID,
					model.NewInternalError(err.Error()))
				return
			}
			if sub == nil || sub.State != model.SubmissionStateCancelled {
				newState = model.TaskStateFailed
				stoppedWithoutCancel = true
			}
		}
	}
	if newState == "" {
		// Default to SUCCESS if exit code is 0, FAILED otherwise.
		if req.ExitCode != nil && *req.ExitCode == 0 {
			newState = model.TaskStateSuccess
		} else {
			newState = model.TaskStateFailed
		}
	}

	now := time.Now().UTC()
	task.State = newState
	task.ExitCode = req.ExitCode
	task.Stdout = req.Stdout
	task.Stderr = req.Stderr
	if stoppedWithoutCancel {
		if task.Stderr != "" && !strings.HasSuffix(task.Stderr, "\n") {
			task.Stderr += "\n"
		}
		task.Stderr += ServiceStoppedWithoutCancel
	}
	task.CompletedAt = &now
	// #273: the worker identified this failure as non-retryable (a bad
	// input value fails identically on every retry) — apply the same
	// MaxRetries=RetryCount idiom used by the synchronous executor path
	// (scheduler/loop.go) to make the task terminal instead of consuming
	// its retry budget.
	if req.Permanent && newState == model.TaskStateFailed {
		task.MaxRetries = task.RetryCount
	}
	if req.Outputs != nil {
		task.Outputs = loadcontents.StripUnavailableMap(req.Outputs) // never recorded with a mark
	}
	// nil on an old worker (version skew: the field is simply absent from its
	// JSON body) leaves the columns NULL, same as a worker attempt that never
	// staged anything.
	task.StageInMs = req.StageInMs
	task.StageOutMs = req.StageOutMs

	// The task has reached a terminal state via the worker report path (the only
	// path a worker task terminalizes on). The injected provider token and any
	// delivered submission-time secrets are no longer needed, so scrub both
	// before persisting rather than retaining them at rest — the scheduler's
	// scrubTaskToken (loop.go) only fires for the local/docker/bvbrc dispatch
	// paths, never for worker completions (#260 H2).
	// (SPECIFICATION.md §13.5: the token is needed only while the task is in flight.)
	if task.RuntimeHints != nil {
		task.RuntimeHints.ScrubSecrets()
	}

	// CAS write: refuse to overwrite a terminal state written between the read
	// above and this write (e.g. a cancel fan-out that SKIPPED the task), so a
	// double report is applied exactly once. A requeue + re-checkout landing in
	// that same statements-wide window would still be accepted (the ownership
	// check above covers the practical, tick-wide races — F-K).
	// With a retry_count the write also requires the attempt to be unchanged.
	terminalize := s.store.TerminalizeTask
	if req.RetryCount != nil {
		terminalize = s.store.TerminalizeTaskAttempt
	}
	applied, err := terminalize(r.Context(), task)
	if err != nil {
		s.respondInternal(w, r, reqID,
			model.NewInternalError(err.Error()))
		return
	}
	if !applied {
		respondError(w, reqID, http.StatusConflict, &model.APIError{
			Code:    model.ErrConflict,
			Message: "task " + tid + " reached a terminal state concurrently",
		})
		return
	}

	// This is the single observation point for a worker-reported terminal
	// task: gated on the CAS write above actually applying, so a duplicate
	// report (refused with 409 above) can never double-observe. reason
	// "worker" only matters for a FAILED outcome (ObserveTaskTerminal
	// ignores it for SUCCESS).
	workflowName := s.workflowNameFor(r.Context(), task.SubmissionID)
	s.metrics.ObserveTaskTerminal(task, workflowName, "worker")
	// A cancelled RUNNING service is not in the cancel's SKIP count (it stayed
	// RUNNING until this report): count it here, once, behind the CAS.
	if task.IsService && task.State == model.TaskStateSkipped {
		s.metrics.AddTasksSkipped(1)
	}

	// Move the worker's current_task off this task (onto another of its
	// RUNNING tasks, if any) in one targeted UPDATE: a full-row UpdateWorker
	// here races concurrent completes and checkouts on the same worker.
	if err := s.store.ReleaseWorkerTask(r.Context(), workerID, task.ID); err != nil {
		s.logger.Error("task complete: release worker task",
			"worker_id", workerID, "task_id", task.ID, "error", err)
	}

	// task.ExitCode is *int: log the value (or "<nil>") rather than the
	// pointer address.
	exitCode := "<nil>"
	if task.ExitCode != nil {
		exitCode = strconv.Itoa(*task.ExitCode)
	}
	s.logger.Info("task completed by worker",
		"task_id", task.ID,
		"worker_id", workerID,
		"state", task.State,
		"exit_code", exitCode,
	)

	respondOK(w, reqID, map[string]any{"task_id": task.ID, "state": task.State})
}

// handleDeregisterWorker removes a worker record.
// DELETE /api/v1/workers/{id}
func (s *Server) handleDeregisterWorker(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	id := chi.URLParam(r, "id")

	if _, ok := s.authorizeWorker(w, r, id); !ok {
		return
	}

	if err := s.store.DeleteWorker(r.Context(), id); err != nil {
		var svcErr *store.WorkerServicesError
		if errors.As(err, &svcErr) {
			respondError(w, reqID, http.StatusConflict, &model.APIError{
				Code:    model.ErrConflict,
				Message: svcErr.Error(),
			})
			return
		}
		respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("worker", id))
		return
	}

	s.logger.Info("worker deregistered", "id", id)
	respondOK(w, reqID, map[string]any{"id": id, "deleted": true})
}

// handleListWorkers returns registered workers with optional filtering and pagination.
// GET /api/v1/workers
func (s *Server) handleListWorkers(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())

	// Worker-key callers see only the workers bound to their key. With worker
	// auth disabled (anonymous context) the full list is returned.
	var workers []*model.Worker
	var err error
	if wa := WorkerAuthFromContext(r.Context()); wa != nil && !wa.Anonymous {
		workers, err = s.store.ListWorkersByKey(r.Context(), wa.KeyID)
	} else {
		workers, err = s.store.ListWorkers(r.Context())
	}
	if err != nil {
		s.respondInternal(w, r, reqID,
			model.NewInternalError(err.Error()))
		return
	}

	opts := parseListOptions(r)

	// In-memory filtering. The callers of this route are workers (worker
	// key, or none when worker auth is off), never server admins or group
	// managers: the peer address is blanked, on copies (never on the objects
	// the store returned).
	searchLower := strings.ToLower(opts.Search)
	filtered := workers[:0:0]
	for _, w := range workers {
		if opts.State != "" && !strings.EqualFold(string(w.State), opts.State) {
			continue
		}
		if searchLower != "" {
			if !strings.Contains(strings.ToLower(w.Name), searchLower) &&
				!strings.Contains(strings.ToLower(w.Hostname), searchLower) {
				continue
			}
		}
		cp := *w
		cp.PeerAddr = ""
		filtered = append(filtered, &cp)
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

// authorizeWorker loads worker id and verifies the calling worker key is the
// one bound to it. On failure it writes the response and returns ok=false.
//
//   - worker auth disabled (anonymous context): allowed, as before;
//   - worker.KeyID == caller key id: allowed;
//   - legacy row (KeyID == ""): the caller adopts it, but only if its key may
//     join the worker's group and, for a service-mode row, explicitly names
//     it (the rule registration applies) (CAS, so exactly one adopter wins);
//   - anything else: 403 (404 is returned for unknown ids, as before).
//
// A request allowed so far on a row with an incarnation must also carry it
// in the X-Worker-Incarnation header (checkIncarnation), else 409.
func (s *Server) authorizeWorker(w http.ResponseWriter, r *http.Request, id string) (*model.Worker, bool) {
	reqID := RequestIDFromContext(r.Context())

	worker, err := s.store.GetWorker(r.Context(), id)
	if err != nil {
		s.respondInternal(w, r, reqID,
			model.NewInternalError(err.Error()))
		return nil, false
	}
	if worker == nil {
		respondError(w, reqID, http.StatusNotFound, model.NewNotFoundError("worker", id))
		return nil, false
	}

	wa := WorkerAuthFromContext(r.Context())
	if wa == nil {
		// Worker routes always sit behind workerAuthMiddleware; a missing
		// context means a wiring bug, so fail closed.
		respondError(w, reqID, http.StatusUnauthorized, &model.APIError{
			Code:    model.ErrUnauthorized,
			Message: "worker authentication required",
		})
		return nil, false
	}
	if wa.Anonymous {
		return s.checkIncarnation(w, r, worker)
	}
	if worker.KeyID == wa.KeyID {
		return s.checkIncarnation(w, r, worker)
	}

	if worker.KeyID == "" && wa.CanJoinGroup(worker.Group) && (!worker.ServiceMode || wa.NamesGroup(worker.Group)) {
		adopted, err := s.store.AdoptWorkerKey(r.Context(), id, wa.KeyID)
		if err != nil {
			s.respondInternal(w, r, reqID,
				model.NewInternalError(err.Error()))
			return nil, false
		}
		if adopted {
			worker.KeyID = wa.KeyID
			s.logger.Info("legacy worker adopted by key",
				"worker_id", id, "key_id", wa.KeyID, "group", worker.Group)
			return s.checkIncarnation(w, r, worker)
		}
		// Lost the race: re-read and compare against the winner.
		if cur, err := s.store.GetWorker(r.Context(), id); err == nil && cur != nil && cur.KeyID == wa.KeyID {
			return s.checkIncarnation(w, r, cur)
		}
	}

	s.logger.Warn("worker access denied: key not bound to worker",
		"worker_id", id, "key_id", wa.KeyID, "bound_key_id", worker.KeyID, "group", worker.Group)
	respondError(w, reqID, http.StatusForbidden, &model.APIError{
		Code:    model.ErrForbidden,
		Message: "worker key is not authorized for worker " + id,
	})
	return nil, false
}

// WorkerIncarnationHeader carries the incarnation the registration answer
// issued (field "incarnation") on every /workers/{id}/* request.
const WorkerIncarnationHeader = "X-Worker-Incarnation"

// WorkerRowTakenOver is the 409 message of a worker request whose
// X-Worker-Incarnation is missing or not the row's.
const WorkerRowTakenOver = "this worker row was taken up by a newer registration"

// checkIncarnation passes worker through when it has no incarnation or the
// request's X-Worker-Incarnation header is exactly it (constant-time
// compare); otherwise it answers 409 WorkerRowTakenOver and returns
// ok=false. Neither the stored nor the sent value is ever logged or
// answered.
func (s *Server) checkIncarnation(w http.ResponseWriter, r *http.Request, worker *model.Worker) (*model.Worker, bool) {
	if worker.Incarnation == "" {
		return worker, true
	}
	sent := r.Header.Get(WorkerIncarnationHeader)
	if subtle.ConstantTimeCompare([]byte(sent), []byte(worker.Incarnation)) == 1 {
		return worker, true
	}
	s.logger.Warn("worker request refused: the worker row has another incarnation",
		"worker_id", worker.ID, "header_sent", sent != "", "method", r.Method, "path", r.URL.Path)
	respondError(w, RequestIDFromContext(r.Context()), http.StatusConflict, &model.APIError{
		Code:    model.ErrConflict,
		Message: WorkerRowTakenOver,
	})
	return nil, false
}

// capLog renders an optional capacity for logging ("unreported" when nil).
func capLog[T int | int64](p *T) any {
	if p == nil {
		return "unreported"
	}
	return *p
}
