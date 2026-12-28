package model

import (
	"fmt"
	"strings"
	"time"
)

// Worker represents a remote worker process that pulls and executes tasks.
type Worker struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Hostname     string            `json:"hostname"`
	Group        string            `json:"group"` // Worker group for task scheduling
	State        WorkerState       `json:"state"`
	Runtime      ContainerRuntime  `json:"runtime"`
	GPUEnabled   bool              `json:"gpu_enabled"`
	GPUDevice    string            `json:"gpu_device,omitempty"`
	Version      string            `json:"version,omitempty"`  // Build version (git commit hash)
	Datasets     map[string]string `json:"datasets,omitempty"` // Dataset ID → host path
	Labels       map[string]string `json:"labels,omitempty"`
	LastSeen     time.Time         `json:"last_seen"`
	CurrentTask  string            `json:"current_task,omitempty"`
	RegisteredAt time.Time         `json:"registered_at"`
	// MaxCPUs and MaxMemMB are the worker's self-reported capacity (its
	// effective --max-cpus / --max-mem). nil means a legacy worker or an
	// undetected value: CheckoutTask and the preflight apply no fit check
	// for that dimension (#324).
	MaxCPUs  *int   `json:"max_cpus,omitempty"`
	MaxMemMB *int64 `json:"max_mem_mb,omitempty"`
	// DefaultTaskCores and DefaultTaskRamMB are the charge CheckoutTask
	// applies to a task that requests no cores / no RAM. nil means such
	// tasks are not charged in that dimension.
	DefaultTaskCores *int   `json:"default_task_cores,omitempty"`
	DefaultTaskRamMB *int64 `json:"default_task_ram_mb,omitempty"`
	// HostID is a stable, opaque identity of the physical host (a hash of
	// its machine-id, or the worker's --host-id). Empty means not reported
	// (#323).
	HostID string `json:"host_id,omitempty"`
	// HostCPUs and HostMemMB are the host's physical totals, reported even
	// when --max-cpus / --max-mem cap the worker lower. nil means a legacy
	// worker or an undetected value (#323).
	HostCPUs  *int   `json:"host_cpus,omitempty"`
	HostMemMB *int64 `json:"host_mem_mb,omitempty"`
	// Slots is the number of tasks the worker runs concurrently
	// (--concurrency). nil means not reported (#323).
	Slots *int `json:"slots,omitempty"`
	// CgroupCPU and CgroupMemory report whether the cpu / memory cgroup
	// controllers are usable by the worker. nil means not reported (#323).
	CgroupCPU    *bool `json:"cgroup_cpu,omitempty"`
	CgroupMemory *bool `json:"cgroup_memory,omitempty"`
	// GPUs is the GPU inventory reported by a --gpu worker. nil means not
	// reported; an empty list means a GPU worker with no usable GPU
	// metadata (#323).
	GPUs []GPUInfo `json:"gpus,omitempty"`
	// Usage is the latest sanitised usage the worker sent in a heartbeat and
	// UsageAt the server time it was received. nil means never reported (#323).
	Usage   *WorkerUsage `json:"usage,omitempty"`
	UsageAt *time.Time   `json:"usage_at,omitempty"`
	// KeyID is the id of the worker key that registered this worker. All
	// /workers/{id}/* routes require the caller's key id to match. Empty on
	// legacy rows (adopted on first authorized touch) and when worker auth is
	// disabled.
	KeyID string `json:"key_id,omitempty"`
	// PeerAddr is the host part of the network address the worker's last
	// registration or heartbeat came from, as the server's connection saw it
	// (never taken from forwarding headers; behind a reverse proxy it is the
	// proxy's address). Shown only to server admins and to managers of the
	// worker's group; every other answer blanks it.
	PeerAddr string `json:"peer_addr,omitempty"`
	// ServiceMode is declared at registration: the worker runs services
	// (gowe:Service). CheckoutTask offers it service tasks only, and service
	// tasks only to such workers.
	ServiceMode bool `json:"service_mode,omitempty"`
	// GPUShare: the server assigns this service-mode worker's GPU devices to services by declared memory (gowe:Execution.gpu_memory).
	GPUShare bool `json:"gpu_share,omitempty"`
	// HostTools is declared at registration: whether the worker runs tools
	// without a container directly on its host (--allow-host-tools). nil
	// means not reported (a worker older than the field), treated as true.
	// CheckoutTask offers a worker with false only tasks that name a
	// container image.
	HostTools *bool `json:"host_tools,omitempty"`
	// ArtifactFetch is declared at registration: whether the worker can
	// fetch a container image stored as a Shock node. nil means not
	// reported (an older worker): it cannot. See CanFetchImageFrom.
	ArtifactFetch *bool `json:"artifact_fetch,omitempty"`
	// ShockHosts are the Shock hosts (normalised, staging.NormalizeShockHost)
	// the worker may fetch from, as it registered them (its --shock-host
	// list); nil = not reported.
	ShockHosts []string `json:"shock_hosts,omitempty"`
	// ArtifactFormats are the artifact formats the worker can fetch from
	// Shock (ArtifactFormatSIF, ArtifactFormatSquashFS, ...), sorted, as it
	// registered them; nil = not reported. See EffectiveArtifactFormats.
	ArtifactFormats []string `json:"artifact_formats,omitempty"`
	// RouteLabels are the worker labels it registered (--label and
	// --exclusive-label, ValidateWorkerLabels), sorted; nil = none.
	// ExclusiveLabels are those of them it registered as exclusive
	// (--exclusive-label): it then takes only tasks that require every one
	// of them (AcceptedSets). Not the degraded-mode Labels map.
	RouteLabels     []string `json:"route_labels,omitempty"`
	ExclusiveLabels []string `json:"exclusive_labels,omitempty"`
	// Paused: a server admin paused this worker (SetWorkerPaused), so
	// CheckoutTask hands it nothing; its running tasks are not touched. Kept
	// until resumed or until the row is removed. PausedBy and PausedAt say
	// who and when; only the admin queue status and the admin fleet page
	// show them.
	Paused   bool       `json:"paused,omitempty"`
	PausedBy string     `json:"-"`
	PausedAt *time.Time `json:"-"`
	// Incarnation is the value the server issued to the process that last
	// registered this service-mode row with "resumable": true (empty: none,
	// every row of a worker that does not send the field). While it is set,
	// every /workers/{id}/* request must carry it in the X-Worker-Incarnation
	// header. Never serialized: only the registration answer returns it.
	Incarnation string `json:"-"`
}

// IsBatchCapacity reports whether the worker is online capacity for ordinary
// tasks: not a service-mode worker (it takes services only) and not an
// exclusive one (it takes only tasks with its labels). The scheduler promotes
// a container step to the worker executor only while there is such a worker,
// and a queue resume asks for one (server.SetQueuePause). A paused worker
// counts: it is online.
func (w *Worker) IsBatchCapacity() bool {
	return w.State == WorkerStateOnline && !w.ServiceMode && len(w.ExclusiveLabels) == 0
}

// FleetView returns a new Worker holding only the fields of the fleet roster
// that every signed-in user may see (GET /api/v1/fleet, and the UI workers
// page for non-admins): id, name, state, group, runtime, version, GPU
// enabled, last seen, current task and the degraded-mode labels. Hostname,
// GPU device, datasets, host and capacity details, key id and peer address
// are left out. w is not modified.
func (w *Worker) FleetView() *Worker {
	return &Worker{
		ID:          w.ID,
		Name:        w.Name,
		State:       w.State,
		Group:       w.Group,
		Runtime:     w.Runtime,
		Version:     w.Version,
		GPUEnabled:  w.GPUEnabled,
		LastSeen:    w.LastSeen,
		CurrentTask: w.CurrentTask,
		Labels:      fleetDegradedLabels(w.Labels),
	}
}

// fleetDegradedLabels filters a worker's labels down to the degraded-mode
// flags exposed in the fleet roster.
func fleetDegradedLabels(labels map[string]string) map[string]string {
	var out map[string]string
	for _, k := range []string{"inherit_host_env", "apptainer_containall", "host_tools"} {
		if v, ok := labels[k]; ok {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = v
		}
	}
	return out
}

// WorkerRemovalSilence is how long a worker must have sent no heartbeat
// before it may be removed (the server's removal routes, the UI delete and
// purge), given the server reaper's heartbeat timeout: 3 x timeout. The
// reaper marks a worker offline after one timeout; the margin keeps a worker
// with a short heartbeat gap from being removable the moment it is marked
// offline.
func WorkerRemovalSilence(workerTimeout time.Duration) time.Duration {
	return 3 * workerTimeout
}

// EffectiveMaxCPUs is the most cores one task can ever get on this worker:
// MaxCPUs bounded by HostCPUs when the worker reports a host (non-empty
// HostID and HostCPUs set). nil means no bound is known. CheckoutTask
// computes the same value from the stored columns.
func (w *Worker) EffectiveMaxCPUs() *int {
	if w.HostID == "" {
		return w.MaxCPUs
	}
	return minSetPtr(w.MaxCPUs, w.HostCPUs)
}

// EffectiveMaxMemMB is the memory counterpart of EffectiveMaxCPUs.
func (w *Worker) EffectiveMaxMemMB() *int64 {
	if w.HostID == "" {
		return w.MaxMemMB
	}
	return minSetPtr(w.MaxMemMB, w.HostMemMB)
}

// GPUCapacity is the number of GPUs CheckoutTask may charge on this worker:
// the number of entries of its registered inventory, when the worker is
// GPU-enabled and reported a non-empty inventory. nil means no known
// capacity: either the worker is not GPU-enabled (it takes no GPU task) or it
// is a GPU worker that reported no inventory (legacy) or an empty one
// (nvidia-smi failed), which is offered tasks needing at most one GPU with no
// free-GPU gate. Callers tell the two nil cases apart with GPUEnabled.
// CheckoutTask computes the same value from the stored columns.
func (w *Worker) GPUCapacity() *int {
	if !w.GPUEnabled || len(w.GPUs) == 0 {
		return nil
	}
	n := len(w.GPUs)
	return &n
}

// minSetPtr returns the smaller of the non-nil values, or nil when both are
// nil.
func minSetPtr[T int | int64](a, b *T) *T {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case *b < *a:
		return b
	default:
		return a
	}
}

// GPUInfo describes one GPU of a worker's host, as reported by nvidia-smi.
type GPUInfo struct {
	Index      int    `json:"index"`        // nvidia-smi device index
	UUID       string `json:"uuid"`         // e.g. GPU-1a2b3c4d-...
	Name       string `json:"name"`         // e.g. NVIDIA H200 NVL
	MemTotalMB int64  `json:"mem_total_mb"` // Total device memory in MiB
}

// WorkerUsage is a worker's live usage sample as stored and exposed by the
// server (#323).
type WorkerUsage struct {
	Host *HostUsage `json:"host,omitempty"`
	GPUs []GPUUsage `json:"gpus,omitempty"`
}

// HostUsage is a sample of the load and memory of a worker's host (#323).
// Memory is in MiB.
type HostUsage struct {
	Load1          float64 `json:"load1"`
	Load5          float64 `json:"load5"`
	MemTotalMB     int64   `json:"mem_total_mb"`
	MemAvailableMB int64   `json:"mem_available_mb"`
	// PSI "some" avg10 percentages from /proc/pressure; nil when unavailable.
	PSICPUSomeAvg10 *float64 `json:"psi_cpu_some_avg10,omitempty"`
	PSIMemSomeAvg10 *float64 `json:"psi_mem_some_avg10,omitempty"`
	// SampledAt is the worker's (UTC) sampling time.
	SampledAt time.Time `json:"sampled_at"`
}

// GPUUsage is a sample of one GPU's usage, identified by its UUID (#323). A
// nil field means the value was not available.
type GPUUsage struct {
	UUID      string   `json:"uuid"`
	MemUsedMB *int64   `json:"mem_used_mb,omitempty"`
	UtilPct   *float64 `json:"util_pct,omitempty"`
}

// MaxHostIDLen is the maximum length of a worker host id (#323).
const MaxHostIDLen = 64

// ValidateHostID checks that a worker host id is 1-MaxHostIDLen characters
// of [A-Za-z0-9._-].
func ValidateHostID(id string) error {
	if id == "" || len(id) > MaxHostIDLen {
		return fmt.Errorf("host id must be 1-%d characters, got %d", MaxHostIDLen, len(id))
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return fmt.Errorf("host id contains invalid character %q (allowed: A-Z a-z 0-9 . _ -)", c)
		}
	}
	return nil
}

// HeartbeatRequest is the body a worker sends on each heartbeat. RunningTasks is
// the set of task IDs the worker is currently executing; the server uses it to
// reconcile orphaned tasks and to decide which tasks to cancel. An empty body
// (no running tasks) is valid and backward-compatible. The server reconciles
// service tasks only when the body carries the running_tasks field (an empty
// list included): a worker that runs services must send it even when it runs
// nothing (this struct omits an empty list).
type HeartbeatRequest struct {
	RunningTasks []string `json:"running_tasks,omitempty"`
	// Host and GPUs carry the worker's latest usage sample (#323). Both are
	// optional: an older worker omits them and an older server ignores them.
	Host *HostUsage `json:"host,omitempty"`
	GPUs []GPUUsage `json:"gpu_usage,omitempty"`
	// Services is a service-mode worker's status of each service it runs,
	// at most MaxHeartbeatServices entries. The server ignores it from a
	// worker that is not in service mode.
	Services []ServiceReport `json:"services,omitempty"`
}

// MaxHeartbeatServices is the most entries a heartbeat's services list may
// have (a longer list is ignored as a whole, with a WARN; the rest of the
// heartbeat is processed).
const MaxHeartbeatServices = 64

// AssignedService is one entry of the answer of GET
// /api/v1/workers/{id}/services: a RUNNING service task the server holds the
// worker responsible for. Task is the task as checkout hands it out, without
// any credential or secret (RuntimeHints.ScrubSecrets, HTTP headers
// dropped): a service the worker takes up again after a restart is never
// given a staging token again.
type AssignedService struct {
	Task *Task `json:"task"`
	// StopRequested is true when the task has a stop request
	// (Task.ServiceStopRequestedAt): the worker should stop it.
	StopRequested bool `json:"stop_requested"`
	// SubmissionLive is false when the task's submission row is missing or
	// in a terminal state (COMPLETED, FAILED, CANCELLED).
	SubmissionLive bool `json:"submission_live"`
}

// HeartbeatResponse is the server's reply to a heartbeat. CancelTasks lists task
// IDs the worker is running whose submission has been cancelled — the worker
// should kill those and report them CANCELLED.
type HeartbeatResponse struct {
	WorkerID    string      `json:"worker_id"`
	State       WorkerState `json:"state"`
	CancelTasks []string    `json:"cancel_tasks,omitempty"`
}

// WorkerState represents the lifecycle state of a Worker.
type WorkerState string

const (
	WorkerStateOnline   WorkerState = "online"
	WorkerStateOffline  WorkerState = "offline"
	WorkerStateDraining WorkerState = "draining"
)

// ValidWorkerTransitions defines the allowed state transitions for Workers.
var ValidWorkerTransitions = map[WorkerState][]WorkerState{
	WorkerStateOnline:   {WorkerStateOffline, WorkerStateDraining},
	WorkerStateOffline:  {WorkerStateOnline}, // Worker comes back after heartbeat timeout
	WorkerStateDraining: {WorkerStateOffline},
}

// CanTransitionTo returns true if moving from the current state to next is valid.
func (s WorkerState) CanTransitionTo(next WorkerState) bool {
	for _, allowed := range ValidWorkerTransitions[s] {
		if allowed == next {
			return true
		}
	}
	return false
}

// ContainerRuntime identifies which container runtime(s) a worker supports.
// A worker may advertise multiple runtimes as a comma-separated string
// (e.g., "none,apptainer"), meaning it can run both bare and containerized tasks.
type ContainerRuntime string

const (
	RuntimeDocker    ContainerRuntime = "docker"
	RuntimeApptainer ContainerRuntime = "apptainer"
	RuntimeNone      ContainerRuntime = "none"
)

// ParseRuntimes splits a comma-separated runtime string into individual values.
func ParseRuntimes(rt ContainerRuntime) []ContainerRuntime {
	var result []ContainerRuntime
	for _, part := range strings.Split(string(rt), ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			result = append(result, ContainerRuntime(part))
		}
	}
	if len(result) == 0 {
		return []ContainerRuntime{RuntimeNone}
	}
	return result
}

// HasContainerRuntime returns true if the runtime set includes docker or apptainer.
func HasContainerRuntime(rt ContainerRuntime) bool {
	for _, r := range ParseRuntimes(rt) {
		if r == RuntimeDocker || r == RuntimeApptainer {
			return true
		}
	}
	return false
}

// PreferredContainerRuntime returns the first container runtime (docker/apptainer)
// from the set, or "none" if no container runtime is available.
func PreferredContainerRuntime(rt ContainerRuntime) string {
	for _, r := range ParseRuntimes(rt) {
		if r == RuntimeDocker || r == RuntimeApptainer {
			return string(r)
		}
	}
	return "none"
}

// ValidateRuntimes checks that all values in a comma-separated runtime string are valid.
func ValidateRuntimes(rt string) error {
	for _, part := range strings.Split(rt, ",") {
		part = strings.TrimSpace(part)
		switch ContainerRuntime(part) {
		case RuntimeDocker, RuntimeApptainer, RuntimeNone:
			// valid
		default:
			return fmt.Errorf("invalid runtime %q: must be docker, apptainer, or none", part)
		}
	}
	return nil
}
