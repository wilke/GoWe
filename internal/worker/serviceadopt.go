package worker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/model"
)

var _ toolexec.ServiceHandle = (*adoptedHandle)(nil)

// Keeping services across a worker restart (--keep-services, service mode).
//
// Registration: the worker sends "resumable": true and, from worker.json
// (serviceworkerid.go), the "worker_id" of its row; the server answers with an
// incarnation (sent on every later request, X-Worker-Incarnation) and
// "resumed": true when it took the row up again with its RUNNING services.
//
// Shutdown: a running service is detached (superviseService,
// detachOnShutdown): not stopped, not reported, its state file kept, its
// registry entry kept (marked detached) so that every heartbeat until the
// last lists it. The worker then does not deregister. Only a worker that was
// issued an incarnation and could write worker.json detaches: otherwise
// nobody could take the services up again.
//
// Start-up (takeUpServices, before the first heartbeat and checkout): when
// the row was resumed, the services the server still holds this worker
// responsible for (GET /workers/{id}/services) are matched with the state
// files of the work directory. A match whose process still runs is adopted:
// registry entry with its recorded port, its recorded GPU devices taken from
// the ledger, a slot, an entry in w.active, and superviseService on its own
// goroutine with an adoptedHandle. A server entry without a usable state file
// or whose process is gone is reported FAILED; a state file of no server
// entry is swept (stopped, removed). When the row was not resumed although
// worker.json named it and a kept service still runs, the worker refuses to
// start (refuseUnresumed): the server goes on holding those services RUNNING
// under the old row. Otherwise the ordinary sweep stops what is left.
//
// Superseded: when any request is answered 409 WorkerRowTakenOver, a newer
// process of this worker owns the row: this one detaches every service and
// shuts down without deregistering (noteSuperseded).

// assignedServicesTimeout bounds each start-up request for the services the
// server holds the worker responsible for. A variable so tests can shrink it.
var assignedServicesTimeout = 10 * time.Second

// Retries of that request (assignedServices): the first after
// assignedServicesRetryBackoff, each further wait doubled up to
// assignedServicesRetryMaxBackoff, none once assignedServicesRetryWindow has
// passed since the first attempt. Variables so tests can shrink them.
var (
	assignedServicesRetryWindow  = 2 * time.Minute
	assignedServicesRetryBackoff = time.Second
)

// assignedServicesRetryMaxBackoff caps the wait between two attempts of the
// start-up request for the assigned services.
const assignedServicesRetryMaxBackoff = 15 * time.Second

// adoptedPollInterval is how often an adoptedHandle checks that its process
// is still there. A variable so tests can shrink it.
var adoptedPollInterval = 500 * time.Millisecond

// adoptedKillWait bounds how long adoptedHandle.Stop waits for the process to
// be gone after SIGKILL.
const adoptedKillWait = 10 * time.Second

// adoptedExitNote starts the FAILED report of an adopted service whose
// process exited: this worker is not its parent, so it cannot know the exit
// code (reported as -1).
const adoptedExitNote = "exit code unknown: the service was adopted after a worker restart"

// errWorkerSuperseded is Run's error when a newer process of this worker took
// up its row on the server (409 WorkerRowTakenOver).
var errWorkerSuperseded = errors.New("a newer process of this worker took up its row on the server (" + WorkerRowTakenOver +
	"): this process stopped without stopping, reporting or deregistering its services, which the newer process owns")

// errStartInterrupted is takeUpServices' error when the worker was told to
// shut down before it knew which services to take up: nothing was stopped,
// reported or deregistered (Run returns nil).
var errStartInterrupted = errors.New("shut down during the start-up")

// keepsServices reports whether the worker leaves its services running at
// shutdown: --keep-services, an incarnation issued at registration, and
// worker.json written (saveWorkerID).
func (w *Worker) keepsServices() bool {
	return w.keepServices && !w.workerIDUnsaved.Load() && w.client != nil && w.client.Incarnation() != ""
}

// detachOnShutdown reports whether the service of taskID is left running now
// that its context is done: always when this process was superseded,
// otherwise when the worker keeps its services and the server did not ask to
// stop this one (a server stop request is carried out as without the flag).
func (w *Worker) detachOnShutdown(taskID string) bool {
	return w.superseded.Load() || (w.keepsServices() && !w.active.wasCancelled(taskID))
}

// detachService marks the service of taskID detached (its registry entry
// stays and is listed by every heartbeat until the last; KillServices leaves
// it alone) and records the outcome that writes no kept-dir marker.
func (w *Worker) detachService(taskID string, pid, port int) {
	w.services.update(taskID, func(e *serviceEntry) { e.detached = true })
	w.active.setOutcome(taskID, runOutcomeDetached)
	if w.superseded.Load() {
		w.logger.Info("service left running for the newer process of this worker", "task_id", taskID, "pid", pid, "port", port)
		return
	}
	w.logger.Info("service left running: the worker shuts down and its next start takes the service up again",
		"task_id", taskID, "pid", pid, "port", port)
}

// noteSuperseded reports whether err is the server's 409 WorkerRowTakenOver.
// The first time, it logs one ERROR (never the incarnation), marks this
// process superseded (its services are detached, nothing is reported or
// deregistered) and cancels Run's context, which shuts the worker down.
func (w *Worker) noteSuperseded(err error) bool {
	if !IsWorkerRowTakenOver(err) {
		return false
	}
	if w.superseded.CompareAndSwap(false, true) {
		w.logger.Error("a newer process of this worker took up its row on the server: leaving every service running for it, reporting nothing, not deregistering, shutting down",
			"worker_id", w.client.WorkerID())
		if w.stopRun != nil {
			w.stopRun()
		}
	}
	return true
}

// checkNoLiveStateWriter is the start-up safety net of --keep-services, before
// registering: a state file of this host and boot whose writing worker process
// still runs means another worker process manages services from this work
// directory (the work directory lock should make that impossible). Taking
// them up would make two workers manage the same services: an ERROR and a
// refusal to start.
func (w *Worker) checkNoLiveStateWriter() error {
	names, err := serviceStateFileNames(w.svcStateDir)
	if err != nil {
		return fmt.Errorf("--keep-services: read the state directory %s: %w", w.svcStateDir, err)
	}
	for _, name := range names {
		st, err := readServiceState(filepath.Join(w.svcStateDir, name))
		if err != nil || name != st.TaskID+serviceStateSuffix {
			continue // the adoption pass or the sweep warns about it
		}
		if err := w.refuseLiveWriter(st); err != nil {
			return err
		}
	}
	return nil
}

// refuseLiveWriter returns the start-up refusal (logged at ERROR) when the
// writing worker process of st still runs on this host, nil otherwise.
func (w *Worker) refuseLiveWriter(st serviceState) error {
	if w.stateWriterOf(st) != stateWriterRunning {
		return nil
	}
	w.logger.Error("another worker process still runs a service of this work directory: not starting (two workers must never manage the same services)",
		"task_id", st.TaskID, "worker_pid", st.WorkerPID, "workdir", w.workDir)
	return fmt.Errorf("--keep-services: worker process %d still runs service %s from the work directory %s; stop it or use another --workdir",
		st.WorkerPID, st.TaskID, w.workDir)
}

// takeUpServices runs at start-up of a --keep-services worker, right after a
// registration that confirmed service mode and before the first heartbeat and
// checkout (so the server sees a silent worker while it runs). name and group
// are the registration's; savedID is the worker id it sent from worker.json
// ("" when none).
//
//   - Not resumed, no saved id (first start, no usable worker.json): the
//     ordinary sweep (sweepLeftoverServices); an older server (no
//     incarnation) gets one WARN.
//   - Not resumed although a saved id was sent (row gone, key, GPU inventory,
//     an older server, ...): when a kept service still runs, the start is
//     refused (refuseUnresumed); otherwise the sweep, and one WARN that the
//     old row's services stay RUNNING on the server until force-released.
//   - Resumed: it asks the server which services it holds this worker
//     responsible for (assignedServices, retried for a while) and adopts
//     them (adoptServices). A shutdown meanwhile leaves everything as it is
//     (errStartInterrupted); a request that keeps failing stops the start
//     with every process and state file left alone, nothing deregistered.
//
// worker.json gets the registered id unless the start is refused. An error
// stops the start: refused, superseded, the server could not be asked, or
// another worker process manages services here.
func (w *Worker) takeUpServices(ctx context.Context, ts *taskSlots, name, group, savedID string) error {
	if !w.client.Resumed() {
		if savedID != "" {
			if err := w.refuseUnresumed(savedID); err != nil {
				return err
			}
			w.removeServiceWorkerFile()
		}
		w.saveWorkerID(w.client.WorkerID(), name, group)
		if w.client.Incarnation() == "" {
			w.logger.Warn("this server cannot keep services across a worker restart (its registration answer has neither resumed nor incarnation): --keep-services needs a server with #400 (GoWe 0.35.0 or later); running as a plain service-mode worker that stops its services at shutdown")
		} else {
			w.logger.Info("the server registered this worker as a new worker", "worker_id", w.client.WorkerID())
		}
		if savedID != "" {
			w.logger.Warn("the server did not take up this worker's earlier row: the services it holds under that row stay RUNNING and charged on the server until force-released (gowe admin force-release-service)",
				"old_worker_id", savedID, "worker_id", w.client.WorkerID())
		}
		w.sweepLeftoverServices()
		return nil
	}
	w.saveWorkerID(w.client.WorkerID(), name, group)
	assigned, err := w.assignedServices(ctx)
	if err != nil {
		if w.noteSuperseded(err) {
			return errWorkerSuperseded
		}
		if ctx.Err() != nil {
			w.logger.Info("shutting down during the start-up: the services an earlier process of this worker left keep running with their state files for the next start; nothing stopped, reported or deregistered")
			return errStartInterrupted
		}
		files, _ := serviceStateFileNames(w.svcStateDir)
		w.logger.Error("cannot ask the server which services it holds this worker responsible for: not starting; every service and state file is left as it is for the next start (meanwhile the server marks the services lost)",
			"worker_id", w.client.WorkerID(), "state_files", len(files), "error", err)
		return fmt.Errorf("--keep-services: cannot ask the server which services it holds worker %s responsible for: %w", w.client.WorkerID(), err)
	}
	w.logger.Info("the server resumed this worker's row; taking up its services", "worker_id", w.client.WorkerID(), "services", len(assigned))
	return w.adoptServices(ctx, ts, assigned)
}

// assignedServices asks the server which services it holds this worker
// responsible for (GET /workers/{id}/services), each attempt bounded by
// assignedServicesTimeout. A failure is retried with backoff
// (assignedServicesRetryBackoff doubling up to
// assignedServicesRetryMaxBackoff) until assignedServicesRetryWindow has
// passed; never after a 4xx answer other than 408 and 429 (the 409 of a newer
// process included) or once ctx is done. It returns the last error.
func (w *Worker) assignedServices(ctx context.Context) ([]model.AssignedService, error) {
	deadline := time.Now().Add(assignedServicesRetryWindow)
	backoff := assignedServicesRetryBackoff
	for attempt := 1; ; attempt++ {
		actx, cancel := context.WithTimeout(ctx, assignedServicesTimeout)
		assigned, err := w.client.AssignedServices(actx)
		cancel()
		if err == nil || ctx.Err() != nil || !retryableRequestError(err) {
			return assigned, err
		}
		wait := min(backoff, time.Until(deadline))
		if wait <= 0 {
			return nil, err
		}
		w.logger.Warn("cannot ask the server which services it holds this worker responsible for; retrying",
			"attempt", attempt, "retry_in", wait, "error", err)
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(wait):
		}
		backoff = min(2*backoff, assignedServicesRetryMaxBackoff)
	}
}

// retryableRequestError reports whether a failed worker request may succeed
// when sent again: no HTTP answer, or a 5xx, 408 or 429 answer (as
// reportComplete decides).
func retryableRequestError(err error) bool {
	var se *StatusError
	if !errors.As(err, &se) {
		return true
	}
	return se.StatusCode >= 500 || se.StatusCode == http.StatusTooManyRequests || se.StatusCode == http.StatusRequestTimeout
}

// refuseUnresumed is the start-up refusal when the server did not take up
// the row savedID (sent from worker.json) although a service kept for it
// still runs: a state file of this host and boot whose process runs
// (serviceProcessRuns). The server goes on holding such a service RUNNING
// and charged under the old row, so it is not stopped: the row just
// registered is deregistered, one ERROR names the old row, the services and
// the remedies, worker.json is kept, and the error makes the worker exit
// non-zero. nil when no kept service runs.
func (w *Worker) refuseUnresumed(savedID string) error {
	names, _ := serviceStateFileNames(w.svcStateDir) // unreadable: the sweep warns, and stops nothing
	var live []string
	for _, name := range names {
		st, err := readServiceState(filepath.Join(w.svcStateDir, name))
		if err != nil || name != st.TaskID+serviceStateSuffix || w.stateWriterOf(st) == stateWriterElsewhere {
			continue
		}
		if serviceProcessRuns(st) {
			live = append(live, st.TaskID)
		}
	}
	if len(live) == 0 {
		return nil
	}
	dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	derr := w.client.Deregister(dctx)
	cancel()
	if derr != nil {
		w.logger.Warn("the worker row just registered was not deregistered", "worker_id", w.client.WorkerID(), "error", derr)
	}
	w.logger.Error("the server did not take up this worker's earlier row, and services kept for it still run: not starting, so that they are not stopped while the server holds them RUNNING under that row",
		"old_worker_id", savedID,
		"task_ids", live,
		"remedy", "fix the cause and start again: the same worker key (or the old key revoked), a GPU inventory that contains the old one, a server that supports resuming",
		"to_give_up_the_services", "start once without --keep-services (it stops them), then force-release them on the server (gowe admin force-release-service)")
	return fmt.Errorf("--keep-services: the server did not take up worker row %s and its services %s still run; fix the cause and start again, or start once without --keep-services and then force-release them on the server",
		savedID, strings.Join(live, ", "))
}

// stateOfEarlierBoot reports whether st was written on this host in another
// boot: its processes ended with that boot.
func (w *Worker) stateOfEarlierBoot(st serviceState) bool {
	return w.svcIdent.hostID != "" && w.svcIdent.bootID != "" && st.HostID == w.svcIdent.hostID && st.BootID != w.svcIdent.bootID
}

// startupEnd is what adoptServices does about a service it does not take up:
// stop, run before it returns (with the other stops, concurrently), then
// report, in the background.
type startupEnd struct {
	stop   func()
	report func()
}

// adoptServices matches the services the server holds this worker
// responsible for (assigned, at most model.MaxHeartbeatServices) with the
// state files of the work directory, under the sweep lock:
//
//   - a server entry with a state file of this host and boot whose process
//     still runs (serviceProcessRuns) is adopted (adoptService); when that
//     fails, the process is stopped and the service reported FAILED;
//   - a server entry without a usable state file is reported FAILED, with a
//     WARN (a process may still run that this worker cannot find); one whose
//     process is gone is reported FAILED once what is left of its process
//     group is killed (killGroupLeftovers) and its state file removed; one
//     whose state file is of this host and an earlier boot likewise, nothing
//     signalled;
//   - a state file of no server entry is swept (sweepServiceState: its
//     process stopped if it is the recorded one, the file removed); one of
//     this host and an earlier boot is just removed.
//
// The adopted services are registered first (adoption only reads /proc and
// writes state files); then every stop runs, concurrently, and all of them
// have ended when it returns, so no GPU or port such a process still holds
// is handed out by the first checkout; the reports run afterwards in the
// background (tracked by ts.wg, so a shutdown waits for them). It returns an
// error only when a state file's writing worker still runs
// (refuseLiveWriter), before anything was changed.
func (w *Worker) adoptServices(ctx context.Context, ts *taskSlots, assigned []model.AssignedService) error {
	if lock, err := w.lockServiceSweep(); err != nil {
		// This worker holds the work directory alone (checkSoleWorkDirUser).
		w.logger.Warn("taking up services without the state directory's lock", "error", err)
	} else {
		defer func() { _ = unlockFile(lock) }()
	}
	if len(assigned) > model.MaxHeartbeatServices {
		w.logger.Warn("the server listed more services than a heartbeat can report; taking up the first ones", "listed", len(assigned), "limit", model.MaxHeartbeatServices)
		assigned = assigned[:model.MaxHeartbeatServices]
	}

	files := map[string]serviceState{}
	names, err := serviceStateFileNames(w.svcStateDir)
	if err != nil {
		w.logger.Warn("cannot read the service state directory: no service can be taken up", "dir", w.svcStateDir, "error", err)
	}
	for _, name := range names {
		path := filepath.Join(w.svcStateDir, name)
		st, err := readServiceState(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			w.logger.Warn("ignoring an unreadable service state file", "path", path, "error", err)
			continue
		}
		if name != st.TaskID+serviceStateSuffix {
			w.logger.Warn("ignoring a service state file whose name does not match its task id", "path", path, "task_id", st.TaskID)
			continue
		}
		if err := w.refuseLiveWriter(st); err != nil {
			return err
		}
		files[st.TaskID] = st
	}

	removeState := func(taskID string) {
		if err := removeServiceState(w.svcStateDir, taskID); err != nil {
			w.logger.Warn("service state file not removed", "task_id", taskID, "error", err)
		}
	}
	var ends []startupEnd // for the services not taken up
	listed := map[string]bool{}
	adopted := 0
	for _, as := range assigned {
		task := as.Task
		if task == nil || task.ID == "" {
			w.logger.Warn("the server listed a service without a task; ignored")
			continue
		}
		if listed[task.ID] {
			continue
		}
		listed[task.ID] = true
		st, ok := files[task.ID]
		if ok && w.stateOfEarlierBoot(st) {
			w.logger.Warn("a service kept across the worker restart ended with an earlier boot of this host; reporting it FAILED", "task_id", task.ID, "pid", st.PID)
			ends = append(ends, startupEnd{
				stop:   func() { removeState(task.ID) },
				report: w.failTakenUpService(ctx, task.ID, "process gone while the worker was down"),
			})
			continue
		}
		if !ok || w.stateWriterOf(st) == stateWriterElsewhere {
			w.logger.Warn("the server holds a running service of this worker that has no state file in this work directory: a process may still run that this worker cannot find; reporting it FAILED",
				"task_id", task.ID)
			ends = append(ends, startupEnd{report: w.failTakenUpService(ctx, task.ID, "no state file: this worker cannot manage it")})
			continue
		}
		if !serviceProcessRuns(st) {
			w.logger.Warn("a service kept across the worker restart has ended; reporting it FAILED", "task_id", task.ID, "pid", st.PID)
			ends = append(ends, startupEnd{
				stop: func() {
					// Helpers its leader left in its group must not hold its
					// GPUs and port once it is reported.
					killed, left := killGroupLeftovers(st.PGID, st.StartTime)
					logGroupLeftovers(w.logger.With("task_id", task.ID), st.PGID, killed, left)
					removeState(task.ID)
				},
				report: w.failTakenUpService(ctx, task.ID, "process gone while the worker was down"),
			})
			continue
		}
		if err := w.adoptService(ctx, ts, as, st); err != nil {
			w.logger.Warn("service not taken up: stopping it and reporting it FAILED", "task_id", task.ID, "pid", st.PID, "error", err)
			name := task.ID + serviceStateSuffix
			ends = append(ends, startupEnd{
				stop:   func() { w.sweepServiceState(name) },
				report: w.failTakenUpService(ctx, task.ID, "not taken up after the worker restart: "+err.Error()+"; the service was stopped"),
			})
			continue
		}
		adopted++
	}
	for id, st := range files {
		switch {
		case listed[id]:
		case w.stateOfEarlierBoot(st):
			// Its process ended with that boot: nothing to stop.
			w.logger.Debug("service state file of an earlier boot removed", "task_id", id, "pid", st.PID)
			ends = append(ends, startupEnd{stop: func() { removeState(id) }})
		default:
			name := id + serviceStateSuffix
			ends = append(ends, startupEnd{stop: func() { w.sweepServiceState(name) }})
		}
	}
	if adopted > 0 || len(assigned) > 0 {
		w.logger.Info("services taken up after the worker restart", "adopted", adopted, "listed_by_server", len(assigned))
	}
	// All stops before the first checkout: a process being stopped holds GPUs
	// and a port that neither the ledger nor the registry knows of. Each is
	// bounded (leftoverServiceStopWait, groupLeftoverWait).
	var stops sync.WaitGroup
	for _, e := range ends {
		if e.stop != nil {
			stops.Add(1)
			go func() {
				defer stops.Done()
				e.stop()
			}()
		}
	}
	stops.Wait()
	for _, e := range ends {
		if e.report != nil {
			ts.wg.Add(1)
			go func() {
				defer ts.wg.Done()
				e.report()
			}()
		}
	}
	return nil
}

// failTakenUpService returns a func that reports the service of taskID
// FAILED with msg (exit code -1) after a worker restart.
func (w *Worker) failTakenUpService(ctx context.Context, taskID, msg string) func() {
	return func() {
		code := -1
		err := w.reportComplete(ctx, taskID, TaskResult{State: model.TaskStateFailed, ExitCode: &code, Stderr: msg})
		if err != nil && !errors.Is(err, errReportDeclined) {
			w.logger.Error("service FAILED report not sent", "task_id", taskID, "error", err)
		}
	}
}

// logGroupLeftovers logs what killGroupLeftovers did about process group
// pgid of a service (logger carries its task id).
func logGroupLeftovers(logger *slog.Logger, pgid int, killed, left bool) {
	if killed {
		logger.Warn("SIGKILL sent to what was left of a service's process group after its leader ended", "pgid", pgid)
	}
	if left {
		logger.Error("processes of a service's process group are still there after SIGKILL", "pgid", pgid)
	}
}

// sameServiceGPUs reports whether the ledger device ids devices and the GPUs
// gpus of a state file name the same devices (gpuDeviceID), in any order.
func sameServiceGPUs(devices []string, gpus []model.ServiceGPU) bool {
	if len(devices) != len(gpus) {
		return false
	}
	want := make(map[string]int, len(devices))
	for _, d := range devices {
		want[d]++
	}
	for _, g := range gpus {
		id := gpuDeviceID(model.GPUInfo{UUID: g.UUID, Index: g.Index})
		if want[id] == 0 {
			return false
		}
		want[id]--
	}
	return true
}

// serviceStateClaims returns the ledger claims of the GPU devices a state
// file records: one per gpu_devices entry, with the memory budget of the
// matching gpus entry (0, a whole device, when it records none). Call it
// after sameServiceGPUs.
func serviceStateClaims(st serviceState) []gpuClaim {
	if len(st.GPUDevices) == 0 {
		return nil
	}
	budget := make(map[string]int64, len(st.GPUs))
	for _, g := range st.GPUs {
		budget[gpuDeviceID(model.GPUInfo{UUID: g.UUID, Index: g.Index})] = g.MemBudgetMB
	}
	claims := make([]gpuClaim, len(st.GPUDevices))
	for i, d := range st.GPUDevices {
		claims[i] = gpuClaim{Device: d, MemMB: budget[d]}
	}
	return claims
}

// sameGPUClaims reports whether claims name the same devices with the same
// memory as the server's assignment asg, in any order.
func sameGPUClaims(claims []gpuClaim, asg []model.GPUAssignment) bool {
	if len(claims) != len(asg) {
		return false
	}
	want := make(map[gpuClaim]int, len(asg))
	for _, a := range asg {
		want[gpuClaim{Device: a.UUID, MemMB: a.MemMB}]++
	}
	for _, c := range claims {
		if want[c] == 0 {
			return false
		}
		want[c]--
	}
	return true
}

// adoptService takes up the running service of as, recorded by st (a state
// file of this host and boot whose process runs): it takes the recorded GPU
// devices from the ledger, a slot and the recorded port (registry), names
// this worker process as the state file's writer, registers the task in
// w.active (a server cancel stops it) and supervises it on its own goroutine
// (tracked by ts.wg) with an adoptedHandle, which releases all of it when it
// ends, as a launched service's goroutine does. On error nothing was taken
// and the state file is unchanged.
func (w *Worker) adoptService(ctx context.Context, ts *taskSlots, as model.AssignedService, st serviceState) error {
	task := as.Task
	if task.RuntimeHints == nil || task.RuntimeHints.Service == nil {
		return errors.New("the server's task has no gowe:Service spec")
	}
	spec := *task.RuntimeHints.Service
	spec.ApplyDefaults()
	if err := spec.Validate(); err != nil {
		return fmt.Errorf("invalid gowe:Service hint: %w", err)
	}
	if !filepath.IsAbs(st.TaskDir) {
		return errors.New("its state file records no task directory (written by an older worker)")
	}
	if st.Port < 1 || st.Port > maxServicePort {
		return fmt.Errorf("its state file records no valid port (%d)", st.Port)
	}
	dirInfo, err := os.Lstat(st.TaskDir)
	if err != nil {
		return fmt.Errorf("task directory: %w", err)
	}
	if !dirInfo.IsDir() {
		return fmt.Errorf("task directory %s is not a directory (%s)", st.TaskDir, dirInfo.Mode().Type())
	}
	// The scheme and stop grace it was launched with, checked as the hint's
	// are: a value the hint could not have leaves the spec's.
	if st.Scheme != "" && st.Scheme != spec.Scheme {
		c := spec
		c.Scheme = st.Scheme
		if err := c.Validate(); err != nil {
			w.logger.Warn("ignoring the scheme its state file records; using the task's", "task_id", task.ID, "error", err)
		} else {
			spec.Scheme = st.Scheme
		}
	}
	if st.StopGraceSeconds != 0 && st.StopGraceSeconds != spec.StopGraceSeconds {
		c := spec
		c.StopGraceSeconds = st.StopGraceSeconds
		if err := c.Validate(); err != nil {
			w.logger.Warn("ignoring the stop grace its state file records; using the task's", "task_id", task.ID, "error", err)
		} else {
			spec.StopGraceSeconds = st.StopGraceSeconds
		}
	}
	stopGrace := time.Duration(spec.StopGraceSeconds) * serviceTimeUnit
	if !sameServiceGPUs(st.GPUDevices, st.GPUs) {
		return errors.New("its state file's GPU devices and GPUs name different devices")
	}

	// GPUs: exactly the recorded devices, each whole or with the share
	// recorded as its memory budget (a state file written before GPU sharing
	// records none: whole devices, as then).
	claims := serviceStateClaims(st)
	if len(task.GPUAssignment) > 0 && !sameGPUClaims(claims, task.GPUAssignment) {
		return errors.New("its state file's GPU devices differ from the server's assignment")
	}
	hold := &gpuHold{}
	if len(claims) > 0 {
		if w.gpuLedger == nil {
			return fmt.Errorf("it holds GPU devices %s and this worker hands out none (start it with the same --gpu settings)", strings.Join(st.GPUDevices, ","))
		}
		if err := w.gpuLedger.hold(claims); err != nil {
			return err
		}
		hold.claims = claims
	}
	// A slot of --concurrency, as a launched service holds.
	select {
	case ts.slots <- struct{}{}:
	default:
		w.releaseTaskGPUs(task.ID, hold)
		return fmt.Errorf("no free slot: all %d (--concurrency) are taken", cap(ts.slots))
	}

	h, logErr := newAdoptedHandle(st, filepath.Join(st.TaskDir, serviceStderrFile), stopGrace, w.logger.With("task_id", task.ID))
	if logErr != nil {
		w.logger.Warn("the adopted service's stderr log is not verified as the file its process writes to", "task_id", task.ID, "error", logErr)
	}
	entry := &serviceEntry{
		port:        st.Port,
		scheme:      spec.Scheme,
		stopGrace:   stopGrace,
		gpus:        append([]model.ServiceGPU(nil), st.GPUs...),
		imageSHA256: st.ImageSHA256,
		pid:         st.PID,
		done:        h.Done(),
		stateFile:   true,
		stillOurs:   h.verified,
	}
	if st.ReadyAt != nil {
		// Ready before the restart: reported in its last recorded health
		// state (ready, or unhealthy) from the first heartbeat, with its
		// recorded ready_at (superviseService's tracker agrees).
		at := st.ReadyAt.UTC()
		entry.readyAt = &at
		entry.state = adoptedHealthState(st.HealthState)
	}
	if err := w.services.adopt(task.ID, entry); err != nil {
		_ = h.Close()
		<-ts.slots
		w.releaseTaskGPUs(task.ID, hold)
		return err
	}

	// From now on this process is the service's writer: another worker
	// process's sweep leaves the file alone while this one runs. Without that
	// it would stop a service this one supervises: no adoption then.
	w.setStateWriter(&st)
	if err := writeServiceState(w.svcStateDir, st); err != nil {
		w.services.remove(task.ID)
		_ = h.Close()
		<-ts.slots
		w.releaseTaskGPUs(task.ID, hold)
		return fmt.Errorf("its state file cannot be rewritten for this worker process: %w", err)
	}

	// A Shock image's and the fetch datasets' cached files: their uses again
	// (no Shock request, no fetch), held until the service ends; their pins
	// keep them meanwhile anyway.
	image := w.adoptServiceArtifacts(ctx, task.ID, st.ImagePath, st.ArtifactPaths)

	runCtx, cancel := context.WithCancel(ctx)
	w.active.add(task.ID, cancel)
	if fi, err := os.Stat(filepath.Join(w.workDir, task.ID)); err == nil && os.SameFile(fi, dirInfo) {
		// Its kept-dir marker is written when it ends (markUnsuccessfulRun).
		w.active.setTaskDir(task.ID, fi)
	}
	w.logger.Info("service taken up again after a worker restart",
		"task_id", task.ID,
		"port", st.Port,
		"pid", st.PID,
		"devices", serviceGPUList(st.GPUs),
		"ready_before", st.ReadyAt != nil,
		"stop_requested", as.StopRequested,
		"submission_live", as.SubmissionLive,
	)
	ts.wg.Add(1)
	go func() {
		// Released on every exit path, panic included, as fillSlots does for
		// a launched task: GPU devices, then the slot. A process that could
		// not be killed keeps its devices held for the rest of this worker
		// process, so no other task of this worker gets them.
		defer image.release()
		defer func() {
			if h.stuck.Load() && len(hold.claims) > 0 {
				w.logger.Warn("GPU devices of a service that could not be killed stay held", "task_id", task.ID, "devices", claimsString(hold.claims))
			} else {
				w.releaseTaskGPUs(task.ID, hold)
			}
			<-ts.slots
			select {
			case ts.freed <- struct{}{}:
			default:
			}
			ts.wg.Done()
		}()
		defer func() {
			if r := recover(); r != nil {
				w.logger.Error("task panicked", "task_id", task.ID, "panic", r, "stack", string(debug.Stack()))
				w.logTaskError(task, w.reportFailure(context.WithoutCancel(ctx), task, fmt.Errorf("worker panic: %v", r)))
			}
		}()
		w.logTaskError(task, w.superviseAdopted(runCtx, cancel, task, spec, st, h))
	}()
	return nil
}

// adoptedHealthState is the first state of an adopted service with a
// recorded ready_at: unhealthy when its state file says so, else ready (also
// a file of an older worker, without health_state).
func adoptedHealthState(recorded string) string {
	if recorded == model.ServiceStateUnhealthy {
		return model.ServiceStateUnhealthy
	}
	return model.ServiceStateReady
}

// superviseAdopted supervises an adopted service until it ends, like
// executeService after the launch: every path stops it (unless it is left
// running at the shutdown), removes its state file (kept when its process
// could not be killed, so a later start finds it) and registry entry, and
// writes its kept-dir marker; it removes the task from w.active and cancels
// its context on return.
func (w *Worker) superviseAdopted(ctx context.Context, cancel context.CancelFunc, task *model.Task, spec model.ServiceSpec, st serviceState, h *adoptedHandle) error {
	defer func() {
		w.active.remove(task.ID)
		cancel()
	}()
	// Runs before the removal above, while the outcome is in w.active.
	defer w.markUnsuccessfulRun(task.ID)
	defer w.services.removeUnlessDetached(task.ID)
	abandoned := false
	defer func() {
		if !abandoned {
			h.Stop()
			if !h.stuck.Load() {
				w.unpinServiceArtifacts(task.ID, append([]string{st.ImagePath}, st.ArtifactPaths...)...)
				if err := removeServiceState(w.svcStateDir, task.ID); err != nil {
					w.logger.Warn("service state file not removed", "task_id", task.ID, "error", err)
				}
			}
		}
		_ = h.Close()
	}()
	// The submission's secret values are not known any more (the server
	// scrubs the task), so no log tail is ever sent for it (serviceLogSection);
	// the worker's own --secret values mask the health check details.
	err := w.superviseService(ctx, task, spec, st.Port, h, w.secrets, superviseOpts{
		readyAt:     st.ReadyAt,
		healthState: st.HealthState,
		launchedAt:  st.LaunchedAt,
		canDetach:   true,
		onHealth:    func(state string, at time.Time) { w.persistServiceHealth(&st, state, at) },
	})
	if errors.Is(err, errServiceAbandoned) {
		abandoned = true
		return nil
	}
	return err
}

// adoptedHandle implements toolexec.ServiceHandle for a service process this
// worker did not start (taken up after a restart): it is not the process's
// parent, so it learns of the exit by polling /proc and never knows the exit
// code. Signals go only to the recorded process group, and only after
// re-verifying right before each signal that its leader is still the
// recorded process (verified). Once the leader is gone, what is left of its
// group is killed (killGroupLeftovers), as toolexec does for a launched one.
type adoptedHandle struct {
	pid       int
	startTime uint64
	grace     time.Duration
	logPath   string                          // its stderr log, named in its reports (never read for them)
	logger    *slog.Logger                    // with its task id
	stat      func(pid int) (procStat, error) // readProcStat; tests inject another

	interval time.Duration // adoptedPollInterval when the handle was made

	done chan struct{} // closed by poll once the process is gone
	quit chan struct{} // closed by Close: stops poll

	stopOnce sync.Once
	killed   atomic.Bool
	stuck    atomic.Bool // still there after SIGKILL and adoptedKillWait (Stop)
	warnOnce sync.Once   // the one WARN about an unreadable /proc entry

	stderrLog *os.File
	closeOnce sync.Once
	closeErr  error
}

// newAdoptedHandle returns the handle of the process st records, with grace
// between SIGTERM and SIGKILL on Stop, and starts its polling. logger carries
// the task id. logErr is why the stderr log at logPath could not be opened
// as the process's stderr (the handle is valid, its StderrLog nil).
func newAdoptedHandle(st serviceState, logPath string, grace time.Duration, logger *slog.Logger) (h *adoptedHandle, logErr error) {
	h = &adoptedHandle{
		pid:       st.PID,
		startTime: st.StartTime,
		grace:     grace,
		logPath:   logPath,
		logger:    logger,
		stat:      readProcStat,
		interval:  adoptedPollInterval,
		done:      make(chan struct{}),
		quit:      make(chan struct{}),
	}
	h.stderrLog, logErr = openAdoptedStderrLog(logPath, st.PID)
	go h.poll()
	return h, logErr
}

// openAdoptedStderrLog opens the stderr log of an adopted service read-only:
// never through a symlink, never blocking on a FIFO, a regular file only,
// and the very file the process's stderr (descriptor 2) is. The task dir is
// the container's writable home, so the name may have been replaced by
// anything.
func openAdoptedStderrLog(path string, pid int) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%s is not a regular file (%s)", path, fi.Mode().Type())
	}
	pfi, err := procFDStat(pid, 2)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("cannot check that %s is the service's stderr: %w", path, err)
	}
	if !os.SameFile(fi, pfi) {
		_ = f.Close()
		return nil, fmt.Errorf("%s is not the file the service writes its stderr to", path)
	}
	return f, nil
}

// verified reports whether the recorded process is certainly still there:
// its /proc entry read, the same start time, leading its process group (pid
// = pgid), neither a zombie nor dead. Required right before every signal.
func (h *adoptedHandle) verified() bool {
	ps, err := h.stat(h.pid)
	return err == nil && ps.startTime == h.startTime && ps.pgrp == h.pid && ps.state != "Z" && ps.state != "X"
}

// alive reports whether the recorded process may still be there. It is gone
// only when its /proc entry does not exist (procGone), names another process
// (start time) or one that left its process group, or a zombie or dead
// process. Any other read error counts as alive, with one WARN per handle: a
// transient error must not end a running service FAILED with its GPUs freed.
func (h *adoptedHandle) alive() bool {
	ps, err := h.stat(h.pid)
	if err != nil {
		if procGone(err) {
			return false
		}
		h.warnOnce.Do(func() {
			h.logger.Warn("cannot read the adopted service's process entry: counting it as still running", "pid", h.pid, "error", err)
		})
		return true
	}
	return ps.startTime == h.startTime && ps.pgrp == h.pid && ps.state != "Z" && ps.state != "X"
}

// endGroup kills what is left of the process group once its leader is gone
// (killGroupLeftovers), and logs it.
func (h *adoptedHandle) endGroup() {
	killed, left := killGroupLeftovers(h.pid, h.startTime)
	logGroupLeftovers(h.logger, h.pid, killed, left)
}

// poll closes done once the process is gone (alive false) and what was left
// of its group has been killed, checking every adoptedPollInterval, until
// Close.
func (h *adoptedHandle) poll() {
	t := time.NewTicker(h.interval)
	defer t.Stop()
	for {
		if !h.alive() {
			h.endGroup()
			close(h.done)
			return
		}
		select {
		case <-h.quit:
			return
		case <-t.C:
		}
	}
}

func (h *adoptedHandle) PID() int { return h.pid }

func (h *adoptedHandle) Done() <-chan struct{} { return h.done }

// ExitCode is always -1: the exit code of a process this worker is not the
// parent of is unknown (reported with adoptedExitNote).
func (h *adoptedHandle) ExitCode() int { return -1 }

func (h *adoptedHandle) Err() error { return nil }

// waitDone waits up to d for poll to find the process gone (or the handle to
// be closed) and reports whether it did.
func (h *adoptedHandle) waitDone(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-h.done:
		return true
	case <-h.quit:
		return true
	case <-timer.C:
		return false
	}
}

// Stop stops the process, deciding by a fresh check (alive): SIGTERM to the
// process group, up to the stop grace for it to be gone, then SIGKILL, each
// signal only when the process is verified right before it. After SIGKILL it
// waits at most adoptedKillWait: a process still there then is left with one
// ERROR (stuck: its GPU devices stay held, its state file is kept). Once the
// leader is gone, what is left of its group is killed (endGroup). It reports
// whether SIGKILL was sent. Once only: every call returns the first call's
// answer.
func (h *adoptedHandle) Stop() bool {
	h.stopOnce.Do(func() {
		if h.alive() {
			if h.verified() {
				_ = syscall.Kill(-h.pid, syscall.SIGTERM)
			}
			if !h.waitDone(h.grace) {
				if h.verified() && syscall.Kill(-h.pid, syscall.SIGKILL) == nil {
					h.killed.Store(true)
				}
				if !h.waitDone(adoptedKillWait) && h.alive() {
					h.stuck.Store(true)
					h.logger.Error("the adopted service's process is still there after SIGKILL: leaving it; its GPU devices stay held by this worker and its state file is kept",
						"pid", h.pid, "waited", adoptedKillWait)
					return
				}
			}
		}
		h.endGroup()
	})
	return h.killed.Load()
}

func (h *adoptedHandle) StderrLog() *os.File { return h.stderrLog }

// Close stops the polling and closes the stderr log descriptor. It does not
// stop the process. Safe to call more than once.
func (h *adoptedHandle) Close() error {
	h.closeOnce.Do(func() {
		close(h.quit)
		if h.stderrLog != nil {
			h.closeErr = h.stderrLog.Close()
		}
	})
	return h.closeErr
}
