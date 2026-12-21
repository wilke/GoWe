package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/me/gowe/internal/cwltool"
	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// Service mode (gowe-worker --service-mode).
//
// A service-mode worker runs gowe:Service tasks only, each as a long-lived
// process: the task's goroutine holds its slot, its GPU devices and its entry
// in w.active from checkout until the service has ended and been reported,
// so --concurrency is the most services it runs at once. A service gets the
// lowest free port of --service-port-range in its port input, runs through
// the ordinary Apptainer launch (toolexec.ServiceLaunch: host network, log
// files in the task dir, own process group, no time limit) and is checked
// over HTTP on 127.0.0.1 (servicehealth.go), counted as passed only while
// the listener on its port belongs to its own process tree. It ends FAILED
// when the process exits or never becomes ready, SKIPPED when the server asks
// to stop it (heartbeat cancel_tasks), and FAILED when the worker shuts down
// (the state file and start-up sweep of servicestate.go stop what a dead
// worker left running). With --keep-services a shutdown leaves the service
// running instead (detached: not stopped, not reported) and the next start of
// the worker takes it up again (serviceadopt.go). Its task dir (mode 0700) is
// always kept, with a kept-dir marker once the service has ended.

// Port range of services (--service-port-range).
const (
	DefaultServicePortRange = "20000-20999"
	DefaultServicePortLo    = 20000
	DefaultServicePortHi    = 20999
	minServicePort          = 1024
	maxServicePort          = 65535
)

// Log files of a service, in its task dir.
const (
	serviceStdoutFile = "gowe-service.stdout.log"
	serviceStderrFile = "gowe-service.stderr.log"
)

// serviceLogMaskMargin is read before the reported tail of a service log so
// that a secret straddling the cut is masked before cutting.
const serviceLogMaskMargin = 64 * 1024

// serviceForeignPortChecks is the number of consecutive checks, before the
// service was ever ready, in which the HTTP check passed but the port's
// listener was not the service's that end the service FAILED: another
// process holds its port, so it can never become ready.
const serviceForeignPortChecks = 3

// Durations of service supervision. Variables so tests can shrink them.
var (
	// serviceTimeUnit is one second of a gowe:Service spec (start timeout,
	// check interval, stop grace).
	serviceTimeUnit = time.Second
	// serviceShutdownWait bounds the shutdown wait of a service-mode worker:
	// the largest stop grace a service can have (600 s) plus 30 s. Fixed, not
	// computed from the services running at the time.
	serviceShutdownWait = 630 * time.Second
)

// serviceModeGOOS is the system service mode checks for (Linux only). A
// variable so tests can pretend another one.
var serviceModeGOOS = runtime.GOOS

// Test hooks; nil in production.
var (
	// testHookBeforeServiceLaunch runs right before the last cancellation
	// check before a service is launched.
	testHookBeforeServiceLaunch func(taskID string)
	// testHookAfterServiceLaunch runs right after the handle of a launched
	// service is obtained (and its stop deferred), with the task.
	testHookAfterServiceLaunch func(task *model.Task)
	// testHookBeforeServicePrepare runs right before prepareCWLJob (the
	// stage-in) of a service, after its image step, with the task.
	testHookBeforeServicePrepare func(task *model.Task)
	// testHookBeforeServiceArtifacts runs right before a service's artifact
	// step (its image, local or from Shock, and its fetch datasets), with the
	// task.
	testHookBeforeServiceArtifacts func(task *model.Task)
	// testHookAfterServiceArtifacts runs right after a service's artifact step
	// and the storage credential scrub, with the task and the step's error.
	testHookAfterServiceArtifacts func(task *model.Task, err error)
	// testHookAbandonService, when it returns true at the worker's shutdown,
	// leaves the service running without stopping or reporting it and keeps
	// its state file, as if the worker had died.
	testHookAbandonService func(taskID string) bool
)

// errServiceAbandoned is returned by superviseService when it leaves the
// service running at the worker's shutdown without stopping or reporting it,
// its state file kept: detached (--keep-services, or a superseded worker
// process; its registry entry stays, marked detached) or abandoned by
// testHookAbandonService (its registry entry goes).
var errServiceAbandoned = errors.New("service left running at the worker's shutdown")

// serviceSettings are the resolved service-mode settings (New).
type serviceSettings struct {
	advertiseHost  string
	portLo, portHi int
}

// ParseServicePortRange parses --service-port-range "LO-HI" and checks it:
// 1024 <= LO <= HI <= 65535 and at least concurrency ports.
func ParseServicePortRange(s string, concurrency int) (lo, hi int, err error) {
	los, his, ok := strings.Cut(strings.TrimSpace(s), "-")
	if !ok {
		return 0, 0, fmt.Errorf("--service-port-range %q: want LO-HI, e.g. %s", s, DefaultServicePortRange)
	}
	lo, err1 := strconv.Atoi(strings.TrimSpace(los))
	hi, err2 := strconv.Atoi(strings.TrimSpace(his))
	if err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("--service-port-range %q: want LO-HI with two port numbers, e.g. %s", s, DefaultServicePortRange)
	}
	if err := validateServicePorts(lo, hi, concurrency); err != nil {
		return 0, 0, err
	}
	return lo, hi, nil
}

// validateServicePorts checks a service port range against the number of
// services the worker may run at once (one port each).
func validateServicePorts(lo, hi, slots int) error {
	if lo < minServicePort || hi > maxServicePort || lo > hi {
		return fmt.Errorf("--service-port-range %d-%d: ports must lie within %d-%d, LO <= HI", lo, hi, minServicePort, maxServicePort)
	}
	if n := hi - lo + 1; n < max(1, slots) {
		return fmt.Errorf("--service-port-range %d-%d has %d ports, fewer than --concurrency %d (each service needs one)", lo, hi, n, slots)
	}
	return nil
}

// ServiceConcurrencyError is the refusal of --service-mode with more than
// model.MaxHeartbeatServices slots, or nil.
func ServiceConcurrencyError(concurrency int) error {
	if concurrency > model.MaxHeartbeatServices {
		return fmt.Errorf("--service-mode allows at most --concurrency %d (got %d): the server reads at most %d service statuses per heartbeat", model.MaxHeartbeatServices, concurrency, model.MaxHeartbeatServices)
	}
	return nil
}

// KeepServicesNeedsServiceMode refuses --keep-services without
// --service-mode (start-up error).
const KeepServicesNeedsServiceMode = "--keep-services requires --service-mode"

// GPUShareNeedsServiceMode and GPUShareNeedsGPU refuse --gpu-share without
// --service-mode or without --gpu (start-up errors).
const (
	GPUShareNeedsServiceMode = "--gpu-share requires --service-mode"
	GPUShareNeedsGPU         = "--gpu-share requires --gpu"
)

// resolveServiceSettings checks the service-mode requirements at start-up
// and resolves the port range and the advertised host. Without ServiceMode it
// only refuses service settings given anyway. hostname is the name sent at
// registration, the default advertised host.
func resolveServiceSettings(cfg Config, hostname, hostID string, inventory []model.GPUInfo, slots int) (serviceSettings, error) {
	if !cfg.ServiceMode {
		if cfg.AdvertiseHost != "" || cfg.ServicePortLo != 0 || cfg.ServicePortHi != 0 {
			return serviceSettings{}, errors.New("--service-port-range and --advertise-host require --service-mode")
		}
		if cfg.KeepServices {
			return serviceSettings{}, errors.New(KeepServicesNeedsServiceMode)
		}
		if cfg.GPUShare {
			return serviceSettings{}, errors.New(GPUShareNeedsServiceMode)
		}
		return serviceSettings{}, nil
	}
	if serviceModeGOOS != "linux" {
		return serviceSettings{}, fmt.Errorf("--service-mode runs on Linux only (this system is %s): the worker verifies through /proc that a service's port is held by the service", serviceModeGOOS)
	}
	if strings.TrimSpace(cfg.Runtime) != string(model.RuntimeApptainer) {
		return serviceSettings{}, fmt.Errorf("--service-mode requires --runtime apptainer and no other runtime (got %q): a service runs only in an Apptainer container", cfg.Runtime)
	}
	if err := ServiceConcurrencyError(slots); err != nil {
		return serviceSettings{}, err
	}
	if cfg.WorkerKey == "" {
		return serviceSettings{}, errors.New("--service-mode requires a worker key (--worker-key-file): the server accepts service mode only from an authenticated worker")
	}
	if hostID == "" {
		return serviceSettings{}, errors.New("--service-mode requires a host id, and none could be derived (no /etc/machine-id, boot id or hostname): set --host-id")
	}
	if cfg.InheritHostEnv {
		return serviceSettings{}, errors.New("--service-mode cannot be combined with --inherit-host-env")
	}
	if cfg.ApptainerNoContainall {
		return serviceSettings{}, errors.New("--service-mode cannot be combined with --apptainer-no-containall")
	}
	if cfg.GPU.Enabled {
		// The server charges a service's GPUs by inventory UUID, also at
		// --concurrency 1, and protects them from other workers of the host.
		if len(inventory) == 0 {
			return serviceSettings{}, errors.New("--service-mode with --gpu needs the GPU inventory (nvidia-smi), and none was found (check nvidia-smi and --gpu-id)")
		}
		for _, g := range inventory {
			if g.UUID == "" {
				return serviceSettings{}, fmt.Errorf("--service-mode with --gpu: GPU %d has no UUID in the nvidia-smi inventory", g.Index)
			}
		}
	}
	if cfg.GPUShare {
		if !cfg.GPU.Enabled {
			return serviceSettings{}, errors.New(GPUShareNeedsGPU)
		}
		// The server places shares by each device's total memory, and the
		// worker's ledger holds them per UUID.
		seen := make(map[string]bool, len(inventory))
		for _, g := range inventory {
			if g.MemTotalMB <= 0 {
				return serviceSettings{}, fmt.Errorf("--gpu-share: GPU %d reports no total memory", g.Index)
			}
			if seen[g.UUID] {
				return serviceSettings{}, fmt.Errorf("--gpu-share: GPU %d repeats UUID %s in the nvidia-smi inventory", g.Index, g.UUID)
			}
			seen[g.UUID] = true
		}
	}
	lo, hi := cfg.ServicePortLo, cfg.ServicePortHi
	if lo == 0 && hi == 0 {
		lo, hi = DefaultServicePortLo, DefaultServicePortHi
	}
	if err := validateServicePorts(lo, hi, slots); err != nil {
		return serviceSettings{}, err
	}
	host := cfg.AdvertiseHost
	if host == "" {
		host = hostname
		if host == "" {
			return serviceSettings{}, errors.New("--service-mode: the hostname is unknown; set --advertise-host")
		}
		if err := model.ValidateServiceHost(host); err != nil {
			return serviceSettings{}, fmt.Errorf("--service-mode: the hostname %q cannot be advertised (%v); set --advertise-host", host, err)
		}
	} else if err := model.ValidateServiceHost(host); err != nil {
		return serviceSettings{}, fmt.Errorf("invalid --advertise-host %q: %w", host, err)
	}
	return serviceSettings{advertiseHost: host, portLo: lo, portHi: hi}, nil
}

// resolveGPUAndServiceSettings checks the GPU concurrency and service-mode
// settings at start-up (New) and returns the service settings and the GPU
// ledger (nil = every task gets the static --gpu configuration).
//
// Batch mode, unchanged: validateGPUConcurrency, a ledger only above one
// slot, then the refusal of service settings without --service-mode.
//
// Service mode: its own checks come first, so that their GPU inventory
// message is the one given (not validateGPUConcurrency's advice to use
// --concurrency 1, which would not help); with --gpu the ledger is built at
// every slot count, so a service gets exactly the devices the server charged
// (taskGPUCount), none when it charged none.
func resolveGPUAndServiceSettings(cfg Config, hostname, hostID string, inventory []model.GPUInfo, slots int) (serviceSettings, *gpuLedger, error) {
	var svc serviceSettings
	if cfg.ServiceMode {
		var err error
		if svc, err = resolveServiceSettings(cfg, hostname, hostID, inventory, slots); err != nil {
			return serviceSettings{}, nil, err
		}
	}
	if err := validateGPUConcurrency(slots, cfg.GPU.Enabled, inventory); err != nil {
		return serviceSettings{}, nil, err
	}
	var ledger *gpuLedger
	if cfg.GPU.Enabled && (slots > 1 || cfg.ServiceMode) {
		ledger = newGPULedger(inventory)
	}
	if !cfg.ServiceMode {
		var err error
		if svc, err = resolveServiceSettings(cfg, hostname, hostID, inventory, slots); err != nil {
			return serviceSettings{}, nil, err
		}
	}
	return svc, ledger, nil
}

// isServiceTask reports whether task is a service (gowe:Service).
func isServiceTask(task *model.Task) bool {
	return task.IsService || (task.RuntimeHints != nil && task.RuntimeHints.Service != nil)
}

// taskModeRefusal is the error a task is reported FAILED with, without
// running, when it does not match the worker's mode; nil when it does.
func (w *Worker) taskModeRefusal(task *model.Task) error {
	svc := isServiceTask(task)
	switch {
	case w.serviceMode && !svc:
		return errors.New("this worker runs services only")
	case !w.serviceMode && svc:
		return errors.New("this worker does not run services")
	}
	return nil
}

// serviceEntry is the registry's state of one service.
type serviceEntry struct {
	port        int
	scheme      string
	stopGrace   time.Duration
	gpus        []model.ServiceGPU
	imageSHA256 string
	pid         int
	done        <-chan struct{} // the handle's Done, set with pid
	state       string
	readyAt     *time.Time
	detail      string

	// detached: left running at the worker's shutdown (--keep-services). The
	// entry stays for the rest of the worker process, so every heartbeat
	// until the last lists the service (running_tasks and services);
	// KillServices never signals it.
	detached bool
	// stateFile: a state file records the service (written after its launch,
	// or taken up after a restart). Only such a service may be left running
	// at the shutdown: the next start needs the file to find it.
	stateFile bool
	// stillOurs, when set (a service taken up after a restart), re-verifies
	// right before a signal that pid is still the service's process.
	stillOurs func() bool
}

// serviceRegistry holds the services of a service-mode worker, by task id:
// their ports (so two services never get the same one) and their status for
// the heartbeat.
type serviceRegistry struct {
	mu      sync.Mutex
	lo, hi  int
	entries map[string]*serviceEntry
	canBind func(port int) bool
}

func newServiceRegistry(lo, hi int) *serviceRegistry {
	return &serviceRegistry{lo: lo, hi: hi, entries: map[string]*serviceEntry{}, canBind: portBindable}
}

// portBindable reports whether a TCP listener can be opened on port (all
// interfaces) right now; the listener is closed at once.
func portBindable(port int) bool {
	l, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// reserve gives taskID the lowest port of the range that no other service
// of this worker holds and that can be bound now, and records e (state
// starting) under it.
func (r *serviceRegistry) reserve(taskID string, e *serviceEntry) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	held := make(map[int]bool, len(r.entries))
	for id, other := range r.entries {
		if id != taskID {
			held[other.port] = true
		}
	}
	for p := r.lo; p <= r.hi; p++ {
		if held[p] || !r.canBind(p) {
			continue
		}
		e.port = p
		e.state = model.ServiceStateStarting
		r.entries[taskID] = e
		return p, nil
	}
	return 0, fmt.Errorf("no free port in the service port range %d-%d", r.lo, r.hi)
}

// update applies fn to the entry of taskID, if there is one.
func (r *serviceRegistry) update(taskID string, fn func(e *serviceEntry)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.entries[taskID]; ok {
		fn(e)
	}
}

// adopt records e (a service taken up after a worker restart) under taskID
// with the port it already holds, without the bind test (the service itself
// holds the port). It refuses a task id already registered and a port another
// entry holds. An empty state becomes starting.
func (r *serviceRegistry) adopt(taskID string, e *serviceEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.entries[taskID]; ok {
		return fmt.Errorf("service %s is already registered", taskID)
	}
	for id, other := range r.entries {
		if other.port == e.port {
			return fmt.Errorf("port %d is held by service %s of this worker", e.port, id)
		}
	}
	if e.state == "" {
		e.state = model.ServiceStateStarting
	}
	r.entries[taskID] = e
	return nil
}

// remove drops taskID's entry, releasing its port.
func (r *serviceRegistry) remove(taskID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, taskID)
}

// removeUnlessDetached drops taskID's entry unless it is detached (a service
// left running at the worker's shutdown stays listed).
func (r *serviceRegistry) removeUnlessDetached(taskID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.entries[taskID]; ok && !e.detached {
		delete(r.entries, taskID)
	}
}

// detachedIDs returns the sorted task ids of the detached services (nil on a
// nil registry or when there is none).
func (r *serviceRegistry) detachedIDs() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []string
	for id, e := range r.entries {
		if e.detached {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// killTarget is a service process KillServices may signal.
type killTarget struct {
	pid       int
	stillOurs func() bool
}

// killTargets returns the services whose process has been launched (or taken
// up) and has not ended, sorted by pid, never a detached one; with spareKept,
// not those with a state file that are not being stopped (state stopping):
// at the shutdown of a worker that keeps its services, such a service is
// being detached, while one without a state file (its launch in progress) is
// stopped as without the flag. Nil on a nil registry.
func (r *serviceRegistry) killTargets(spareKept bool) []killTarget {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []killTarget
	for _, e := range r.entries {
		if e.pid <= 1 || e.done == nil || e.detached || isClosed(e.done) {
			continue
		}
		if spareKept && e.stateFile && e.state != model.ServiceStateStopping {
			continue
		}
		out = append(out, killTarget{pid: e.pid, stillOurs: e.stillOurs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pid < out[j].pid })
	return out
}

// reports is the heartbeat's services list: one entry per registered
// service, sorted by task id, with host as the advertised host. Never nil.
// At most model.MaxHeartbeatServices entries (the server ignores a longer
// list as a whole).
func (r *serviceRegistry) reports(host string) []model.ServiceReport {
	out := []model.ServiceReport{}
	if r == nil {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, e := range r.entries {
		st := model.ServiceStatus{
			State:       e.state,
			Host:        host,
			Port:        e.port,
			Scheme:      e.scheme,
			GPUs:        append([]model.ServiceGPU(nil), e.gpus...),
			ImageSHA256: e.imageSHA256,
			PID:         e.pid,
			Detail:      e.detail,
		}
		if e.readyAt != nil {
			t := *e.readyAt
			st.ReadyAt = &t
		}
		out = append(out, model.ServiceReport{TaskID: id, ServiceStatus: st})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TaskID < out[j].TaskID })
	if len(out) > model.MaxHeartbeatServices {
		out = out[:model.MaxHeartbeatServices]
	}
	return out
}

// KillServices sends SIGKILL to the process group of every running service
// and returns how many groups were signalled. For the second shutdown signal,
// right before the process exits: the services are not reported (their state
// files stay, and the next start of a worker on this work directory finds
// their processes gone). A no-op without service mode. Services kept running
// (detached: --keep-services, or a superseded worker process) are never
// signalled; while the worker keeps its services a service with a state file
// is signalled only when it is being stopped for another reason (state
// stopping), as any other is being detached; one without a state file (its
// launch in progress) is, as without the flag. A service taken up after a
// restart is re-verified right before its signal.
func (w *Worker) KillServices() int {
	if !w.serviceMode || w.services == nil {
		return 0
	}
	keeping := w.keepsServices() || w.superseded.Load()
	n := 0
	for _, t := range w.services.killTargets(keeping) {
		if t.stillOurs != nil && !t.stillOurs() {
			continue
		}
		if syscall.Kill(-t.pid, syscall.SIGKILL) == nil {
			n++
		}
	}
	return n
}

// serviceGPUs lists the GPUs a service was given: its own devices (per-task
// assignment, matched to the inventory by gpuDeviceID), each with the memory
// budget of its share in hold (none for a whole device), or without a ledger
// the worker's whole configured set; none without GPU access.
func (w *Worker) serviceGPUs(gpu GPUConfig, hold *gpuHold) []model.ServiceGPU {
	if !gpu.HasAccess() {
		return nil
	}
	var out []model.ServiceGPU
	if len(gpu.Devices) > 0 {
		budget := map[string]int64{}
		if hold != nil {
			for _, c := range hold.claims {
				budget[c.Device] = c.MemMB
			}
		}
		for _, d := range gpu.Devices {
			for _, g := range w.gpuInventory {
				if gpuDeviceID(g) == d {
					out = append(out, model.ServiceGPU{UUID: g.UUID, Index: g.Index, MemBudgetMB: budget[d]})
					break
				}
			}
		}
		return out
	}
	for _, g := range w.gpuInventory {
		out = append(out, model.ServiceGPU{UUID: g.UUID, Index: g.Index})
	}
	return out
}

// serviceImage resolves a local .sif image of tool and hashes it with the
// worker's digest cache. It returns the digest and the symlink-resolved path
// that was hashed (launched instead of re-resolving, so the reported digest
// is the launched file's); both empty for a registry image or when the file
// cannot be resolved or read (logged; Apptainer then reports the problem).
// An absolute resolved path that does not exist or is not a regular file is
// an error naming the path and --image-dir: the service is not launched.
func (w *Worker) serviceImage(taskID string, tool *cwl.CommandLineTool) (digest, resolved string, err error) {
	ref := cwltool.GetDockerImage(tool)
	if !strings.HasSuffix(ref, ".sif") {
		return "", "", nil
	}
	path, err := toolexec.ResolveApptainerImage(ref, w.imageDir)
	if err != nil {
		return "", "", fmt.Errorf("service image: %w", err)
	}
	// Resolved once: not in the cache (a cached Shock image only through its
	// Shock reference, fetchTaskArtifacts) nor in a directory a task can write;
	// the real path is hashed and launched.
	real, err := toolexec.ResolveLocalImage(path, ref, w.imageDir, w.inputRoots, w.writableDirs, w.imageRootIDs)
	if err != nil {
		return "", "", fmt.Errorf("service image: %w", err)
	}
	d, err := w.imageDigests.digest(real)
	if err != nil {
		w.logger.Warn("service image not hashed; no image digest reported", "task_id", taskID, "image", real, "error", err)
		return "", real, nil
	}
	return d, real, nil
}

// serviceRefusal is the error a service task is refused with before
// anything runs, or nil.
func serviceRefusal(task *model.Task) error {
	hints := task.RuntimeHints
	if hints == nil || hints.Service == nil {
		return errors.New("service task without a gowe:Service spec")
	}
	if len(hints.SecretInputs) > 0 {
		return errors.New("a service does not accept secret inputs (cwltool:Secrets): their values can reach the command line; pass secrets through gowe:Execution secret_env, which sets environment variables only")
	}
	if hints.InjectBVBRCToken {
		return errors.New("a service cannot receive the submitter's token (token injection is not supported for services)")
	}
	// A storage credential (a service identity's storage_token) only fetches
	// the service's Shock artifacts (its container image when that is a Shock
	// node, and its fetch datasets), all on the credential's host;
	// shockRefusal checks that host against --shock-host.
	if taskStorageCredential(hints) != "" {
		credHost := taskStorageCredentialHost(hints)
		fetch := hints.FetchDatasets()
		if hints.Image == nil && len(fetch) == 0 {
			return errors.New("a service accepts a storage credential (storage_token) only to fetch its Shock artifacts (a container image stored in Shock, fetch datasets), and its tool has none")
		}
		if hints.Image != nil && !staging.SameShockHost(hints.Image.Host, credHost) {
			return fmt.Errorf("a service accepts a storage credential (storage_token) only to fetch its Shock artifacts on the credential's host, and the image is on Shock host %q, not %q", hints.Image.Host, credHost)
		}
		for _, ds := range fetch {
			if !staging.SameShockHost(ds.Host, credHost) {
				return fmt.Errorf("a service accepts a storage credential (storage_token) only to fetch its Shock artifacts on the credential's host, and fetch dataset %q is on Shock host %q, not %q", ds.ID, ds.Host, credHost)
			}
		}
		if hasShockDestination(task) || model.JobHasShockLocation(task.Job) {
			return errors.New("a service with a storage credential (storage_token) cannot stage through Shock (shock:// location or output destination): the credential only fetches its Shock artifacts; stage its shock:// data in a batch step instead")
		}
	}
	return nil
}

// makePrivateDirs creates each of dirs with mode 0700, or sets an existing one
// (a directory, never through a symlink) to 0700.
func makePrivateDirs(dirs ...string) error {
	for _, d := range dirs {
		if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create %s: %w", d, err)
		}
		fi, err := os.Lstat(d)
		if err != nil {
			return fmt.Errorf("restrict %s: %w", d, err)
		}
		if !fi.IsDir() {
			return fmt.Errorf("restrict %s: not a directory (%s)", d, fi.Mode().Type())
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return fmt.Errorf("restrict %s: %w", d, err)
		}
	}
	return nil
}

// isClosed reports whether ch is closed.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// executeService runs a service task in its task dir (runTask) until the
// service ends, and reports the end. gpu is the task's GPU configuration
// (taskGPU) and hold the devices and shares behind it, held by the caller
// until this returns.
func (w *Worker) executeService(ctx context.Context, task *model.Task, taskDir string, gpu GPUConfig, hold *gpuHold) error {
	if err := serviceRefusal(task); err != nil {
		return w.reportFailure(ctx, task, err)
	}
	// The task dir is the container's writable home and holds the service's
	// logs: this user only. So are its siblings (_tmp is the container's
	// /tmp, _staging holds staged inputs and file literals, _output a
	// dockerOutputDirectory), created here before anything else does.
	if err := os.Chmod(taskDir, 0o700); err != nil {
		return w.reportFailure(ctx, task, fmt.Errorf("restrict the task dir: %w", err))
	}
	if err := makePrivateDirs(taskDir+"_tmp", taskStagingDir(taskDir), taskDir+"_output"); err != nil {
		return w.reportFailure(ctx, task, err)
	}
	spec := *task.RuntimeHints.Service
	spec.ApplyDefaults()
	if err := spec.Validate(); err != nil {
		return w.reportFailure(ctx, task, fmt.Errorf("invalid gowe:Service hint: %w", err))
	}
	tool, err := w.parser.ParseToolFromMap(task.Tool)
	if err != nil {
		return w.reportFailure(ctx, task, fmt.Errorf("parse tool: %w", err))
	}
	if !cwltool.HasDockerRequirement(tool) || cwltool.GetDockerImage(tool) == "" {
		return w.reportFailure(ctx, task, errors.New("a service must run in a container: the tool has no DockerRequirement image"))
	}
	// The image is checked before the stage-in: prepareCWLJob parses the
	// same task.Tool, so its image ref is this one, and a missing image
	// should not cost staging large inputs first. A container image stored
	// as a Shock node and the fetch datasets are fetched (or found in the
	// artifact cache and authorised) here, with the task's credential,
	// before the credential scrub below and before a port is reserved; the
	// service holds their uses for its whole life (pins keep them past this
	// worker, see below).
	var imageSHA, resolvedImage string
	var cached *artifactSet
	// A storage credential (a service identity's storage_token, accepted by
	// serviceRefusal only for Shock artifacts on its host) serves this
	// artifact step only: dropped right after the whole step (a local image
	// or a Shock one, and the datasets), whatever its outcome, so the
	// stage-in, the tool, the state file and every report never see it. It
	// stays in the redaction mask (storageMask) for the service's life.
	if testHookBeforeServiceArtifacts != nil {
		testHookBeforeServiceArtifacts(task)
	}
	storageMask := taskCredentialMask(task.RuntimeHints)
	if !hasTaskShockImage(task) {
		imageSHA, resolvedImage, err = w.serviceImage(task.ID, tool)
	}
	if err == nil && hasTaskShockArtifacts(task) {
		cached, err = w.fetchTaskArtifacts(ctx, task)
	}
	task.RuntimeHints.ScrubStorageCredential()
	if testHookAfterServiceArtifacts != nil {
		testHookAfterServiceArtifacts(task, err)
	}
	if err != nil {
		if ctx.Err() != nil {
			return w.endServiceBeforeLaunch(ctx, task, err)
		}
		w.logger.Warn("service not started: container image or fetch dataset", "task_id", task.ID, "error", err)
		return w.reportFailure(ctx, task, err)
	}
	defer cached.release()
	if cached != nil && cached.image != nil {
		imageSHA, resolvedImage = cached.image.sha, cached.image.path
	}

	// The batch preparation: file literals, configuration, secrets (env
	// only, secret inputs were refused above), remapping, stage-in.
	if testHookBeforeServicePrepare != nil {
		testHookBeforeServicePrepare(task)
	}
	prep, err := w.prepareCWLJob(ctx, task, taskDir, gpu)
	if err != nil {
		if sie, ok := err.(*stageInError); ok && storageMask != nil {
			err = &stageInError{err: newRedactedError(sie.err, storageMask)}
		} else if storageMask != nil {
			err = newRedactedError(err, storageMask)
		}
		var sie *stageInError
		if errors.As(err, &sie) {
			return w.endServiceBeforeLaunch(ctx, task, err)
		}
		return w.reportFailure(ctx, task, err)
	}
	// The inputs are staged: the service needs the task's credentials no
	// longer, so they are not kept for its whole life. The redaction mask
	// (tokenMask, in prep) still holds the token, so log tails stay masked.
	// runTask's deferred scrub stays for every other path.
	scrubTaskCredentials(task)
	cfg, tokenMask := prep.cfg, mergeSecretsForRedaction(prep.tokenMask, storageMask)
	tool = prep.tool
	// The port goes into a copy: the prepared job may be task.Job itself.
	job := make(map[string]any, len(prep.job)+1)
	for k, v := range prep.job {
		job[k] = v
	}
	prep = nil

	if resolvedImage != "" {
		cfg.ResolvedImage = resolvedImage
		cfg.ResolvedImageCached = cached != nil && cached.image != nil
	}
	cfg.ImageMounts = cached.imageMounts()
	gpus := w.serviceGPUs(gpu, hold)
	// The declared memory of a shared service (0: whole devices or none).
	shareMB := hold.memMB()
	// A shared service's fraction input: the same value for every device,
	// declared / the largest total. One that cannot be expressed is refused.
	var fraction float64
	if spec.GPUMemoryFractionInput != "" && shareMB > 0 {
		if fraction, err = w.serviceMemoryFraction(spec.GPUMemoryFractionInput, shareMB, hold.claims); err != nil {
			w.logger.Warn("shared service not started", "task_id", task.ID, "error", err)
			return w.reportFailure(ctx, task, err)
		}
	}
	stopGrace := time.Duration(spec.StopGraceSeconds) * serviceTimeUnit
	// A service cancelled or shut down meanwhile is never started: checked
	// right before the port is reserved and again right before the launch.
	if ctx.Err() != nil {
		return w.endServiceBeforeLaunch(ctx, task, ctx.Err())
	}
	port, err := w.services.reserve(task.ID, &serviceEntry{
		scheme:      spec.Scheme,
		stopGrace:   stopGrace,
		gpus:        gpus,
		imageSHA256: imageSHA,
	})
	if err != nil {
		return w.reportFailure(ctx, task, err)
	}
	// Removed after the final report (deferred), which releases the port;
	// kept when the service was detached at the worker's shutdown.
	defer w.services.removeUnlessDetached(task.ID)

	job[spec.PortInput] = port
	if fraction > 0 {
		job[spec.GPUMemoryFractionInput] = fraction
	}
	stderrPath := filepath.Join(taskDir, serviceStderrFile)
	// The process is in the registry (KillServices) from the moment it has
	// started, before ExecuteTool even returns.
	registerProcess := func(pid int, done <-chan struct{}) {
		w.services.update(task.ID, func(e *serviceEntry) {
			e.pid = pid
			e.done = done
		})
	}
	cfg.Service = &toolexec.ServiceLaunch{
		StdoutPath: filepath.Join(taskDir, serviceStdoutFile),
		StderrPath: stderrPath,
		StopGrace:  stopGrace,
		OnStart:    registerProcess,
	}
	if testHookBeforeServiceLaunch != nil {
		testHookBeforeServiceLaunch(task.ID)
	}
	if ctx.Err() != nil {
		return w.endServiceBeforeLaunch(ctx, task, ctx.Err())
	}
	// A shared service starts only when its declared memory is free on
	// every assigned device (one reading, right before the launch; fails
	// closed). The deferred registry removal frees the port.
	if shareMB > 0 {
		if err := w.gpuStartCheck(ctx, gpus, shareMB); err != nil {
			if ctx.Err() != nil {
				return w.endServiceBeforeLaunch(ctx, task, ctx.Err())
			}
			w.logger.Warn("shared service not started: GPU memory start check failed", "task_id", task.ID, "error", err)
			return w.reportFailure(ctx, task, err)
		}
	}
	result, err := cwltool.ExecuteTool(ctx, cfg, tool, job, taskDir)
	if result != nil && result.Service != nil {
		// Again from the handle, before any other work (a no-op when OnStart
		// already did it).
		registerProcess(result.Service.PID(), result.Service.Done())
	}

	// Mask for anything reported from here on; then drop the configuration's
	// references to the secret maps (the values stay in the process
	// environment of the service, where they belong).
	maskSet := mergeSecretsForRedaction(mergeSecretsForRedaction(cfg.SecretEnvVars, cfg.SecretValues), tokenMask)
	cfg.SecretEnvVars = nil
	cfg.SecretValues = nil

	if err != nil {
		if ctx.Err() != nil {
			return w.endServiceBeforeLaunch(ctx, task, err)
		}
		return w.reportFailure(ctx, task, fmt.Errorf("start service: %w", newRedactedError(err, maskSet)))
	}
	if result == nil || result.Service == nil {
		return w.reportFailure(ctx, task, errors.New("start service: no process handle"))
	}
	h := result.Service
	stateWritten, abandoned := false, false
	// Every path from here on, a panic or an early return included, stops
	// the process (a no-op once it has exited), then removes its state file
	// (it has ended and been reaped) and releases the stderr log descriptor.
	defer func() {
		if !abandoned {
			h.Stop()
			for _, u := range cached.uses() {
				w.unpinServiceArtifacts(task.ID, u.path)
			}
			if stateWritten {
				if err := removeServiceState(w.svcStateDir, task.ID); err != nil {
					w.logger.Warn("service state file not removed", "task_id", task.ID, "error", err)
				}
			}
		}
		_ = h.Close()
	}()
	if testHookAfterServiceLaunch != nil {
		testHookAfterServiceLaunch(task)
	}
	launched := time.Now()
	info := serviceStateInfo{
		port:             port,
		gpus:             gpus,
		imageSHA256:      imageSHA,
		scheme:           spec.Scheme,
		stopGraceSeconds: spec.StopGraceSeconds,
	}
	if abs, err := filepath.Abs(taskDir); err == nil {
		info.taskDir = abs
	}
	if w.gpuLedger != nil {
		// The ledger devices this service holds (none: no GPU access).
		info.gpuDevices = gpu.Devices
	}
	if cached != nil && cached.image != nil {
		info.imagePath = cached.image.path
	}
	info.artifactPaths = cached.datasetPaths()
	st, err := w.recordServiceState(task.ID, h.PID(), launched, h.Done(), info)
	if err != nil {
		if isClosed(h.Done()) {
			w.logger.Debug("service state file not written: the service has already exited", "task_id", task.ID)
		} else {
			w.logger.Warn("service state file not written: if this worker died, its next start would not stop this service", "task_id", task.ID, "error", err)
		}
	} else {
		stateWritten = true
		w.services.update(task.ID, func(e *serviceEntry) { e.stateFile = true })
		// The cached image and datasets stay while the process lives, also
		// when this worker leaves it running (--keep-services) and their
		// uses end.
		for _, u := range cached.uses() {
			if err := w.artifacts.pin(u.sha, task.ID, st.PID, st.StartTime); err != nil {
				w.logger.Warn("service artifact not pinned in the artifact cache: if this worker leaves the service running, it may be evicted", "task_id", task.ID, "sha256", u.sha, "error", err)
			}
		}
	}
	image := cfg.ResolvedImage
	if image == "" {
		image = cwltool.GetDockerImage(tool)
	}
	w.logger.Info("service launched",
		"task_id", task.ID,
		"port", port,
		"pid", h.PID(),
		"devices", serviceGPUList(gpus),
		"image", image,
		"logs", filepath.Dir(stderrPath),
	)
	opts := superviseOpts{canDetach: stateWritten}
	if stateWritten {
		opts.onHealth = func(state string, at time.Time) { w.persistServiceHealth(&st, state, at) }
	}
	err = w.superviseService(ctx, task, spec, port, h, maskSet, opts)
	if errors.Is(err, errServiceAbandoned) {
		abandoned = true
		return nil
	}
	return err
}

// superviseOpts are the differences in the supervision of a service.
type superviseOpts struct {
	// readyAt, when set, is when the service was first ready (a service
	// taken up after a worker restart that was ready before): it gets no
	// start timeout, and its health tracker starts with this ready time.
	readyAt *time.Time
	// healthState is the last health state recorded with readyAt (ready or
	// unhealthy; "" = ready, a file of an older worker).
	healthState string
	// launchedAt, when set, is when the service was launched (a service
	// taken up after a worker restart): "since_launch" counts from it, and
	// one never ready (no readyAt) gets only what is left of its start
	// timeout, at least one second.
	launchedAt time.Time
	// canDetach: the service may be left running at the worker's shutdown
	// (detachOnShutdown); false without a state file, which the next start
	// needs to find it.
	canDetach bool
	// onHealth, when set, is called when the service becomes ready for the
	// first time and whenever it changes between ready and unhealthy, with
	// the state and the first ready time (persists both in its state file).
	onHealth func(state string, readyAt time.Time)
}

// superviseService checks the service's health until it ends: its process
// exits (FAILED), it does not become ready in time (stopped, FAILED), another
// process turns out to hold its port (stopped, FAILED), the server asks to
// stop it (stopped, SKIPPED) or the worker shuts down (stopped, FAILED; with
// --keep-services detached instead: errServiceAbandoned, nothing stopped or
// reported). It returns the report's error.
func (w *Worker) superviseService(ctx context.Context, task *model.Task, spec model.ServiceSpec, port int, h toolexec.ServiceHandle, mask map[string]string, opts superviseOpts) error {
	checker := newHealthChecker(spec.Scheme, port, spec.Health)
	tracker := newHealthTracker(spec.Health.FailureThreshold)
	if opts.readyAt != nil {
		// Ready before a worker restart: still ready until checks fail.
		tracker.resumeReady(*opts.readyAt, opts.healthState)
	}
	launched := time.Now()
	if !opts.launchedAt.IsZero() {
		launched = opts.launchedAt
	}
	pid := h.PID()

	ticker := time.NewTicker(time.Duration(spec.Health.IntervalSeconds) * serviceTimeUnit)
	defer ticker.Stop()
	// A service that was ready before a worker restart gets no new start
	// timeout: its start timer is never armed (a nil channel never fires).
	// One taken up that was never ready gets what is left of its own.
	var startC <-chan time.Time
	if opts.readyAt == nil {
		timeout := time.Duration(spec.Health.StartTimeoutSeconds) * serviceTimeUnit
		if !opts.launchedAt.IsZero() {
			timeout = max(timeout-time.Since(opts.launchedAt), serviceTimeUnit)
		}
		startTimer := time.NewTimer(timeout)
		defer startTimer.Stop()
		startC = startTimer.C
	}
	// The process exited by itself: no longer advertised as ready while the
	// report (with its retries) is under way.
	exited := func() error {
		w.services.update(task.ID, func(e *serviceEntry) { e.state = model.ServiceStateStopping })
		if w.active.wasCancelled(task.ID) {
			// Exited by itself just as the server asked to stop it.
			return w.reportServiceStopped(ctx, task, h, false)
		}
		return w.reportServiceExited(ctx, task, h, mask)
	}
	// Checks run on their own goroutine, one at a time, so an exit or a stop
	// request is seen at once; the one in flight is abandoned on return.
	checkCtx, cancelChecks := context.WithCancel(context.Background())
	defer cancelChecks()
	results := make(chan healthResult, 1)
	checking := false
	lastDetail := ""
	foreignChecks := 0 // consecutive checks answered by another process, before the first ready

	for {
		select {
		case <-h.Done():
			return exited()

		case <-ctx.Done():
			if testHookAbandonService != nil && testHookAbandonService(task.ID) {
				return errServiceAbandoned
			}
			if opts.canDetach && w.detachOnShutdown(task.ID) {
				if isClosed(h.Done()) {
					// It exited as the worker shuts down: reported as an
					// exit, never left listed as running.
					return exited()
				}
				w.detachService(task.ID, pid, port)
				return errServiceAbandoned
			}
			if w.active.wasCancelled(task.ID) {
				killed := w.stopService(task.ID, h, "stop requested by the server", spec.StopGraceSeconds)
				return w.reportServiceStopped(ctx, task, h, killed)
			}
			killed := w.stopService(task.ID, h, "worker shutting down", spec.StopGraceSeconds)
			if w.active.wasCancelled(task.ID) {
				// The server asked to stop it while the worker was stopping it
				// (heartbeats go on during the shutdown).
				return w.reportServiceStopped(ctx, task, h, killed)
			}
			msg := "worker shut down; service stopped"
			if killed {
				msg += "; SIGKILL was needed after the grace period"
			}
			code := h.ExitCode()
			return w.reportComplete(ctx, task.ID, TaskResult{State: model.TaskStateFailed, ExitCode: &code, Stderr: msg})

		case <-startC:
			if tracker.everReady() {
				continue
			}
			w.logger.Warn("service did not become ready in time", "task_id", task.ID,
				"start_timeout_s", spec.Health.StartTimeoutSeconds, "last_check", lastDetail)
			w.stopService(task.ID, h, "start timeout", spec.StopGraceSeconds)
			msg := fmt.Sprintf("service did not become ready within %d s", spec.Health.StartTimeoutSeconds)
			if lastDetail != "" {
				msg += " (last health check: " + redactSecrets(lastDetail, mask) + ")"
			}
			msg += serviceLogSection(h, mask)
			code := h.ExitCode()
			return w.reportComplete(ctx, task.ID, TaskResult{State: model.TaskStateFailed, ExitCode: &code, Stderr: msg})

		case <-ticker.C:
			if !checking {
				checking = true
				go func() { results <- serviceCheck(checkCtx, checker, listenerOwnedBy, pid, port) }()
			}

		case r := <-results:
			checking = false
			if !r.ok {
				lastDetail = r.detail
			}
			if r.foreign && !tracker.everReady() {
				foreignChecks++
			} else {
				foreignChecks = 0
			}
			prev := tracker.state
			state, changed := tracker.observe(r.ok, time.Now())
			readyAt := tracker.readyAt
			if changed && (state == model.ServiceStateReady || state == model.ServiceStateUnhealthy) && opts.onHealth != nil {
				opts.onHealth(state, *readyAt)
			}
			w.services.update(task.ID, func(e *serviceEntry) {
				if e.state == model.ServiceStateStopping {
					return
				}
				e.state = state
				e.readyAt = readyAt
				if r.ok {
					e.detail = ""
				} else {
					e.detail = serviceDetail(redactSecrets(r.detail, mask))
				}
			})
			switch {
			case !changed:
			case state == model.ServiceStateReady:
				w.logger.Info("service ready", "task_id", task.ID, "port", port, "from", prev,
					"since_launch", time.Since(launched).Round(time.Millisecond))
			default:
				w.logger.Info("service state changed", "task_id", task.ID, "from", prev, "to", state,
					"detail", redactSecrets(r.detail, mask))
			}
			if foreignChecks >= serviceForeignPortChecks {
				w.logger.Warn("another process holds the service's port; it can never become ready", "task_id", task.ID, "port", port,
					"detail", redactSecrets(r.detail, mask))
				w.stopService(task.ID, h, "another process holds its port", spec.StopGraceSeconds)
				msg := fmt.Sprintf("another process holds port %d", port) + serviceLogSection(h, mask)
				code := h.ExitCode()
				return w.reportComplete(ctx, task.ID, TaskResult{State: model.TaskStateFailed, ExitCode: &code, Stderr: msg})
			}
		}
	}
}

// stopService marks the service stopping (reported as such meanwhile), stops
// its process group (SIGTERM, SIGKILL after the stop grace) and waits until
// it has exited. It returns whether SIGKILL was needed.
func (w *Worker) stopService(taskID string, h toolexec.ServiceHandle, reason string, graceSeconds int) bool {
	prev := ""
	w.services.update(taskID, func(e *serviceEntry) {
		prev = e.state
		e.state = model.ServiceStateStopping
	})
	w.logger.Info("service state changed", "task_id", taskID, "from", prev, "to", model.ServiceStateStopping)
	w.logger.Info("stopping service", "task_id", taskID, "pid", h.PID(), "reason", reason, "stop_grace_s", graceSeconds)
	killed := h.Stop()
	if killed {
		w.logger.Warn("service did not exit on SIGTERM within its stop grace: SIGKILL sent", "task_id", taskID, "pid", h.PID())
	}
	w.logger.Info("service stopped", "task_id", taskID, "exit_code", h.ExitCode(), "killed", killed)
	return killed
}

// reportServiceStopped reports a service stopped on the server's request:
// SKIPPED.
func (w *Worker) reportServiceStopped(ctx context.Context, task *model.Task, h toolexec.ServiceHandle, killed bool) error {
	msg := "service stopped on request"
	if killed {
		msg += "; SIGKILL was needed after the grace period"
	}
	code := h.ExitCode()
	return w.reportComplete(ctx, task.ID, TaskResult{State: model.TaskStateSkipped, ExitCode: &code, Stderr: msg})
}

// reportServiceExited reports a service whose process exited on its own:
// FAILED with its exit code and the tail of its stderr log; for a service
// taken up after a restart, adoptedExitNote (exit code -1) and where its log
// is (serviceLogSection).
func (w *Worker) reportServiceExited(ctx context.Context, task *model.Task, h toolexec.ServiceHandle, mask map[string]string) error {
	code := h.ExitCode()
	w.logger.Warn("service exited", "task_id", task.ID, "pid", h.PID(), "exit_code", code)
	if _, adopted := h.(*adoptedHandle); adopted {
		msg := adoptedExitNote + serviceLogSection(h, mask)
		return w.reportComplete(ctx, task.ID, TaskResult{State: model.TaskStateFailed, ExitCode: &code, Stderr: msg})
	}
	tail := readServiceLogTail(h.StderrLog(), mask)
	if tail == "" {
		tail = fmt.Sprintf("service exited with code %d and wrote nothing to stderr", code)
	}
	return w.reportComplete(ctx, task.ID, TaskResult{State: model.TaskStateFailed, ExitCode: &code, Stderr: tail})
}

// serviceLogSection is what a FAILED report says about the service's stderr
// log, to be appended to its message: the tail ("" when the log is empty),
// masked with mask. Never the tail of a service taken up after a restart:
// the worker no longer knows its submission's secret values, so it could not
// mask them; only where the log is on the worker host.
func serviceLogSection(h toolexec.ServiceHandle, mask map[string]string) string {
	if a, adopted := h.(*adoptedHandle); adopted {
		return "\nservice stderr log on the worker host: " + a.logPath
	}
	if tail := readServiceLogTail(h.StderrLog(), mask); tail != "" {
		return "\nservice stderr (tail):\n" + tail
	}
	return ""
}

// endServiceBeforeLaunch reports a service task that ends before its process
// started: SKIPPED on a server cancel, FAILED at worker shutdown (a service
// is never requeued) or for err.
func (w *Worker) endServiceBeforeLaunch(ctx context.Context, task *model.Task, err error) error {
	switch {
	case w.active.wasCancelled(task.ID):
		w.logger.Info("service cancelled by server before it started, reporting SKIPPED", "task_id", task.ID)
		return w.reportCancelled(ctx, task)
	case ctx.Err() != nil:
		w.logger.Info("worker shutting down before the service started, reporting FAILED", "task_id", task.ID)
		exitCode := -1
		return w.reportComplete(ctx, task.ID, TaskResult{
			State:    model.TaskStateFailed,
			ExitCode: &exitCode,
			Stderr:   "worker shut down before the service started",
		})
	default:
		return w.reportFailure(ctx, task, err)
	}
}

// readServiceLogTail returns the last toolexec.ServiceLogTailBytes of a
// service log, read through f (the handle's StderrLog descriptor: the file
// the worker created, whatever its name points at now), with mask applied
// (before cutting, so a secret across the cut is masked), cut on a rune
// boundary and prefixed with the truncation marker of a tool's captured
// output when earlier bytes were dropped. "" when the file is empty; a read
// error is reported in the text.
func readServiceLogTail(f *os.File, mask map[string]string) string {
	limit := int64(toolexec.ServiceLogTailBytes)
	data, start, err := readFileTail(f, limit+serviceLogMaskMargin)
	if err != nil {
		return fmt.Sprintf("(service log could not be read: %v)", err)
	}
	s := redactSecrets(string(data), mask)
	truncated := start > 0
	if int64(len(s)) > limit {
		cut := len(s) - int(limit)
		for cut < len(s) && !utf8.RuneStart(s[cut]) {
			cut++
		}
		s = s[cut:]
		truncated = true
	}
	if truncated {
		return "... [truncated] ...\n" + s
	}
	return s
}

// readFileTail reads the last n bytes of f through ReadAt and returns them
// with the offset they start at.
func readFileTail(f *os.File, n int64) ([]byte, int64, error) {
	if f == nil {
		return nil, 0, errors.New("no log descriptor")
	}
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	size := fi.Size()
	start := max(0, size-n)
	buf := make([]byte, size-start)
	m, err := f.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, 0, err
	}
	return buf[:m], start, nil
}

// serviceDetail makes a health error storable as ServiceStatus.Detail: valid
// UTF-8, control characters as spaces, at most model.MaxServiceDetailLen
// bytes (cut on a rune boundary).
func serviceDetail(s string) string {
	s = strings.ToValidUTF8(s, "?")
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return ' '
		}
		return r
	}, s)
	if len(s) <= model.MaxServiceDetailLen {
		return s
	}
	cut := model.MaxServiceDetailLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// serviceGPUList renders GPUs for a log line: "index:uuid,...", "" for none.
func serviceGPUList(gpus []model.ServiceGPU) string {
	parts := make([]string, len(gpus))
	for i, g := range gpus {
		parts[i] = strconv.Itoa(g.Index) + ":" + g.UUID
	}
	return strings.Join(parts, ",")
}
