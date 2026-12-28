//go:build linux

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// --keep-services: real service processes (the fake model of service_test.go,
// or "sleep" group leaders) survive a worker's shutdown and are taken up by
// the next worker on the same work directory.

const (
	keepIncarnationA = "inc-secret-aaaa-0001"
	keepIncarnationB = "inc-secret-bbbb-0002"
	// A server with #400: an incarnation, the row not resumed (new row).
	regRespKeep = `{"id":"wrk_1","name":"w","default_task_cores":1,"default_task_ram_mb":100,"service_mode":true,"incarnation":"` + keepIncarnationA + `"}`
	// The same server resuming row wrk_1.
	regRespResumed = `{"id":"wrk_1","name":"w","default_task_cores":1,"default_task_ram_mb":100,"service_mode":true,"resumed":true,"incarnation":"` + keepIncarnationB + `"}`
)

// keepTestWorker is a --keep-services service-mode worker on fs, with its
// state directory and identity already set up (initServiceState; Run does it
// again), so that state files can be written before it runs.
func keepTestWorker(t *testing.T, fs *fakeServer, concurrency int, logs *syncBuffer) *Worker {
	t.Helper()
	w := serviceTestWorker(t, fs, concurrency, logs)
	w.keepServices = true
	if err := w.initServiceState(); err != nil {
		t.Fatal(err)
	}
	return w
}

// keptState is the state file of a kept service of taskID whose running
// process is pid (a group leader), written by a worker process that has
// exited, with what adoption needs.
func keptState(t *testing.T, w *Worker, taskID string, pid, port int) serviceState {
	t.Helper()
	st := leftoverState(t, w, taskID, pid)
	st.Port = port
	st.TaskDir = filepath.Join(w.workDir, taskID)
	st.Scheme = "http"
	st.StopGraceSeconds = 40
	if err := os.MkdirAll(st.TaskDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeServiceState(serviceStateDir(w.workDir), st); err != nil {
		t.Fatal(err)
	}
	return st
}

// assignedService is a server entry of GET /workers/{id}/services.
func assignedService(id string) model.AssignedService {
	return model.AssignedService{Task: serviceTask(id, "healthy", nil), SubmissionLive: true}
}

// checkNoIncarnationLogged fails when a log line holds an incarnation.
func checkNoIncarnationLogged(t *testing.T, logs *syncBuffer) {
	t.Helper()
	if strings.Contains(logs.String(), "inc-secret") {
		t.Errorf("an incarnation was logged:\n%s", logs.String())
	}
}

// heartbeatBody decodes running_tasks and services of a heartbeat body.
func heartbeatBody(body []byte) (running []string, services []model.ServiceReport) {
	var hb struct {
		RunningTasks []string              `json:"running_tasks"`
		Services     []model.ServiceReport `json:"services"`
	}
	_ = json.Unmarshal(body, &hb)
	return hb.RunningTasks, hb.Services
}

// keptRun is a --keep-services worker that ran one service until it was
// ready and then shut down, leaving it running.
type keptRun struct {
	w    *Worker
	fs   *fakeServer
	logs *syncBuffer
	stub string
	pid  int

	// omitted counts heartbeats after the first that reported the service
	// ready that did not list it in both running_tasks and services.
	omitted int64
}

// runAndKeep runs a --keep-services worker (writing the identity of an
// exited worker process into its state files, as a dead worker's are) with
// one healthy service until a heartbeat has reported it ready, then shuts it
// down. Its work directory lock is released afterwards, as at its exit.
func runAndKeep(t *testing.T, taskID string) keptRun {
	t.Helper()
	shrinkServiceTimers(t)
	setHook(t, &adoptedPollInterval, 20*time.Millisecond)
	stub := installFakeModelApptainer(t)
	fs := newFakeServer(t, regRespKeep, serviceTask(taskID, "healthy", nil))
	logs := &syncBuffer{}
	w := serviceTestWorker(t, fs, 1, logs)
	w.keepServices = true
	deadPID, deadStart := deadProcess(t)
	setHook(t, &testHookServiceIdentity, func(x *Worker, id *serviceIdentity) {
		if x == w {
			id.pid, id.startTime = deadPID, deadStart
		}
	})
	var readySeen atomic.Bool
	var omitted atomic.Int64
	fs.setOnHeartbeat(func(body []byte) {
		running, services := heartbeatBody(body)
		inServices := false
		for _, s := range services {
			if s.TaskID == taskID {
				inServices = true
				if s.State == model.ServiceStateReady {
					readySeen.Store(true)
				}
			}
		}
		if readySeen.Load() && (!inServices || !slices.Contains(running, taskID)) {
			omitted.Add(1)
		}
	})
	run := startWorker(t, w)
	waitLong(t, "a heartbeat reporting the service ready", readySeen.Load)
	pids := stubPIDs(stub)
	if len(pids) != 1 {
		t.Fatalf("stub pids = %v, want one launch", pids)
	}
	pid := pids[0]
	t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
	waitLong(t, "ready_at in the state file", func() bool {
		st, err := readServiceState(serviceStatePath(serviceStateDir(w.workDir), taskID))
		return err == nil && st.ReadyAt != nil
	})
	if err := run.stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	_ = w.wdLock.close() // its lock goes with its process
	return keptRun{w: w, fs: fs, logs: logs, stub: stub, pid: pid, omitted: omitted.Load()}
}

// A shutdown with --keep-services leaves the service running, unreported,
// with its state file; the worker does not deregister; every heartbeat until
// the last lists the service; KillServices (second signal) spares it.
func TestKeepServices_ShutdownLeavesServiceRunning(t *testing.T) {
	k := runAndKeep(t, "svc_keep")

	if k.omitted != 0 {
		t.Errorf("%d heartbeats after the service was ready omitted it", k.omitted)
	}
	if err := syscall.Kill(-k.pid, 0); err != nil {
		t.Fatalf("the kept service is not running: %v", err)
	}
	if _, ok := k.fs.result("svc_keep"); ok {
		t.Error("the kept service was reported")
	}
	ev := k.fs.eventLog()
	if indexOf(ev, "deregister") >= 0 {
		t.Errorf("events %v: deregistered although a service was kept", ev)
	}
	st, err := readServiceState(serviceStatePath(serviceStateDir(k.w.workDir), "svc_keep"))
	if err != nil {
		t.Fatalf("state file of the kept service: %v", err)
	}
	if st.PID != k.pid || st.ReadyAt == nil || !filepath.IsAbs(st.TaskDir) || st.Scheme != "http" || st.StopGraceSeconds != 40 || st.ImageSHA256 == "" {
		t.Errorf("state file = %+v, want pid %d, ready_at, task dir, scheme, stop grace and image", st, k.pid)
	}
	if _, err := os.Lstat(keptMarkerPath(k.w.workDir, "svc_keep")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("kept-dir marker of a running service: %v, want none", err)
	}
	if !strings.Contains(k.logs.String(), "services left running for the next start of this worker; not deregistering") ||
		!strings.Contains(k.logs.String(), "svc_keep") {
		t.Errorf("no INFO naming the kept service:\n%s", k.logs.String())
	}

	// The second signal's KillServices does not touch it.
	if n := k.w.KillServices(); n != 0 {
		t.Errorf("KillServices = %d, want 0", n)
	}
	if !stillRunning(k.pid, 300*time.Millisecond) {
		t.Error("KillServices killed a kept service")
	}

	// A heartbeat sent after the detach still lists it.
	if _, err := k.w.sendHeartbeat(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	k.fs.mu.Lock()
	running, services := heartbeatBody(k.fs.lastHB)
	k.fs.mu.Unlock()
	if !slices.Contains(running, "svc_keep") || len(services) != 1 || services[0].TaskID != "svc_keep" || services[0].PID != k.pid {
		t.Errorf("heartbeat after the detach: running %v services %+v", running, services)
	}

	// Registration: resumable, no worker id on a first start; worker.json
	// written; the incarnation on every request, in no log line.
	reg := k.fs.registration()
	if reg["resumable"] != true {
		t.Errorf("registration resumable = %v, want true", reg["resumable"])
	}
	if id, ok := reg["worker_id"]; ok {
		t.Errorf("first registration sent worker_id %v", id)
	}
	if f, err := readServiceWorkerFile(serviceStateDir(k.w.workDir)); err != nil || f.WorkerID != "wrk_1" || f.Name != "w" || f.Group != "default" || f.HostID != testServiceHostID {
		t.Errorf("worker.json = %+v, %v", f, err)
	}
	k.fs.mu.Lock()
	incs := append([]string(nil), k.fs.incarnations...)
	k.fs.mu.Unlock()
	if len(incs) == 0 {
		t.Fatal("no worker request recorded")
	}
	for i, h := range incs {
		if h != keepIncarnationA {
			t.Errorf("request %d: %s = %q, want the issued incarnation", i, WorkerIncarnationHeader, h)
		}
	}
	checkNoIncarnationLogged(t, k.logs)
}

// stillRunning reports whether the group led by pid is still there after d.
func stillRunning(pid int, d time.Duration) bool {
	time.Sleep(d)
	return syscall.Kill(-pid, 0) == nil
}

// The next worker on the work directory, resumed by the server, takes the
// kept service up: listed by its first heartbeat, supervised (ready again),
// its state file now naming this worker; a server cancel then stops it
// (SKIPPED).
func TestKeepServices_RestartTakesServiceUp(t *testing.T) {
	k := runAndKeep(t, "svc_keep")

	fsB := newFakeServer(t, regRespResumed)
	fsB.assigned = []model.AssignedService{assignedService("svc_keep")}
	var firstHB atomic.Value // []byte
	var once sync.Once
	fsB.setOnHeartbeat(func(body []byte) { once.Do(func() { firstHB.Store(append([]byte(nil), body...)) }) })
	logsB := &syncBuffer{}
	wB := serviceTestWorker(t, fsB, 1, logsB)
	wB.keepServices = true
	wB.workDir = k.w.workDir
	runB := startWorker(t, wB)

	var rep model.ServiceReport
	waitLong(t, "the taken-up service reported ready", func() bool {
		for _, s := range fsB.lastServices() {
			if s.TaskID == "svc_keep" && s.State == model.ServiceStateReady {
				rep = s
				return true
			}
		}
		return false
	})
	if rep.PID != k.pid || rep.ReadyAt == nil {
		t.Errorf("report = %+v, want pid %d and the earlier ready_at", rep, k.pid)
	}
	first, _ := firstHB.Load().([]byte)
	if running, _ := heartbeatBody(first); !slices.Contains(running, "svc_keep") {
		t.Errorf("first heartbeat %s does not list the taken-up service", first)
	}
	reg := fsB.registration()
	if reg["worker_id"] != "wrk_1" || reg["resumable"] != true {
		t.Errorf("registration worker_id %v resumable %v, want wrk_1 and true", reg["worker_id"], reg["resumable"])
	}
	if indexOf(fsB.eventLog(), "services") < 0 {
		t.Error("the worker did not ask for its services")
	}
	st, err := readServiceState(serviceStatePath(serviceStateDir(wB.workDir), "svc_keep"))
	if err != nil || st.WorkerPID != os.Getpid() {
		t.Errorf("state file after the take-up = %+v, %v; want this process (%d) as its writer", st, err, os.Getpid())
	}
	if !strings.Contains(logsB.String(), "service taken up again after a worker restart") {
		t.Errorf("no INFO for the take-up:\n%s", logsB.String())
	}

	fsB.setCancelTasks("svc_keep")
	waitLong(t, "report", func() bool { _, ok := fsB.result("svc_keep"); return ok })
	res, _ := fsB.result("svc_keep")
	if res.State != model.TaskStateSkipped || !strings.HasPrefix(res.Stderr, "service stopped on request") {
		t.Errorf("result = %s %q, want SKIPPED", res.State, res.Stderr)
	}
	if !groupGone(k.pid) {
		t.Error("the taken-up service's process group is still there after the stop")
	}
	waitFor(t, "task goroutine done", func() bool { return !wB.active.has("svc_keep") })
	if _, err := os.Lstat(serviceStatePath(serviceStateDir(wB.workDir), "svc_keep")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state file after the stop: %v, want it removed", err)
	}
	if m, _, _, err := readKeptMarker(keptMarkerPath(wB.workDir, "svc_keep")); err != nil || m.Reason != keptReasonCancelled {
		t.Errorf("kept marker = %+v, %v; want reason cancelled", m, err)
	}
	if n := len(stubPIDs(k.stub)); n != 1 {
		t.Errorf("%d launches, want the first one only", n)
	}
	if err := runB.stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if indexOf(fsB.eventLog(), "deregister") < 0 {
		t.Error("no deregistration with no service kept")
	}
	if _, err := os.Lstat(filepath.Join(serviceStateDir(wB.workDir), serviceWorkerFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("worker.json after a clean deregistration: %v, want it removed", err)
	}
	checkNoIncarnationLogged(t, logsB)
}

// The cases of adoption, with "sleep" group leaders standing for services.
func TestKeepServices_Adoption(t *testing.T) {
	type env struct {
		w    *Worker
		fs   *fakeServer
		logs *syncBuffer
		lo   int // a free port range of 3 for the state files
	}
	setup := func(t *testing.T) env {
		shrinkServiceTimers(t)
		setHook(t, &adoptedPollInterval, 20*time.Millisecond)
		fs := newFakeServer(t, regRespResumed)
		logs := &syncBuffer{}
		lo, _ := freePortRange(t, 3)
		return env{w: keepTestWorker(t, fs, 2, logs), fs: fs, logs: logs, lo: lo}
	}

	t.Run("process gone: FAILED", func(t *testing.T) {
		e := setup(t)
		cmd, exited := startGroupLeader(t)
		keptState(t, e.w, "svc_gone", cmd.Process.Pid, e.lo)
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-exited
		e.fs.assigned = []model.AssignedService{assignedService("svc_gone")}
		run := startWorker(t, e.w)
		waitLong(t, "report", func() bool { _, ok := e.fs.result("svc_gone"); return ok })
		res, _ := e.fs.result("svc_gone")
		if res.State != model.TaskStateFailed || res.Stderr != "process gone while the worker was down" {
			t.Errorf("result = %s %q", res.State, res.Stderr)
		}
		if _, err := os.Lstat(serviceStatePath(serviceStateDir(e.w.workDir), "svc_gone")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("state file: %v, want it removed", err)
		}
		_ = run.stop()
	})

	t.Run("state file without server entry: stopped and removed", func(t *testing.T) {
		e := setup(t)
		cmd, exited := startGroupLeader(t)
		keptState(t, e.w, "svc_orphan", cmd.Process.Pid, e.lo)
		run := startWorker(t, e.w)
		if !stoppedWithin(exited, 10*time.Second) {
			t.Error("the service of no server entry was not stopped")
		}
		waitFor(t, "state file removed", func() bool {
			_, err := os.Lstat(serviceStatePath(serviceStateDir(e.w.workDir), "svc_orphan"))
			return errors.Is(err, os.ErrNotExist)
		})
		if s, _ := registryState(e.w, "svc_orphan"); s != "" {
			t.Errorf("registry state %q, want nothing adopted", s)
		}
		if _, ok := e.fs.result("svc_orphan"); ok {
			t.Error("a service the server does not know was reported")
		}
		_ = run.stop()
	})

	t.Run("server entry without state file: FAILED and WARN", func(t *testing.T) {
		e := setup(t)
		e.fs.assigned = []model.AssignedService{assignedService("svc_none")}
		run := startWorker(t, e.w)
		waitLong(t, "report", func() bool { _, ok := e.fs.result("svc_none"); return ok })
		res, _ := e.fs.result("svc_none")
		if res.State != model.TaskStateFailed || res.Stderr != "no state file: this worker cannot manage it" {
			t.Errorf("result = %s %q", res.State, res.Stderr)
		}
		warned := false
		for _, line := range strings.Split(e.logs.String(), "\n") {
			if strings.Contains(line, "level=WARN") && strings.Contains(line, "a process may still run") && strings.Contains(line, "svc_none") {
				warned = true
			}
		}
		if !warned {
			t.Errorf("no WARN about a process that may still run:\n%s", e.logs.String())
		}
		_ = run.stop()
	})

	t.Run("port held twice: second refused, stopped, FAILED", func(t *testing.T) {
		e := setup(t)
		cmd1, _ := startGroupLeader(t)
		cmd2, exited2 := startGroupLeader(t)
		keptState(t, e.w, "svc_p1", cmd1.Process.Pid, e.lo)
		keptState(t, e.w, "svc_p2", cmd2.Process.Pid, e.lo)
		e.fs.assigned = []model.AssignedService{assignedService("svc_p1"), assignedService("svc_p2")}
		run := startWorker(t, e.w)
		waitLong(t, "report", func() bool { _, ok := e.fs.result("svc_p2"); return ok })
		res, _ := e.fs.result("svc_p2")
		if want := fmt.Sprintf("port %d is held by service svc_p1", e.lo); res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, want) {
			t.Errorf("result = %s %q, want FAILED naming %q", res.State, res.Stderr, want)
		}
		if !stoppedWithin(exited2, 10*time.Second) {
			t.Error("the refused service was not stopped")
		}
		if _, port := registryState(e.w, "svc_p1"); port != e.lo || !e.w.active.has("svc_p1") {
			t.Errorf("svc_p1: port %d active %v, want it taken up on %d", port, e.w.active.has("svc_p1"), e.lo)
		}
		_ = run.stop()
	})

	t.Run("GPU held twice: second refused, stopped, FAILED", func(t *testing.T) {
		e := setup(t)
		e.w.gpuLedger = newGPULedger(fakeGPUs(2))
		cmd1, _ := startGroupLeader(t)
		cmd2, exited2 := startGroupLeader(t)
		for _, c := range []struct {
			id   string
			pid  int
			port int
		}{{"svc_g1", cmd1.Process.Pid, e.lo}, {"svc_g2", cmd2.Process.Pid, e.lo + 1}} {
			st := keptState(t, e.w, c.id, c.pid, c.port)
			st.GPUDevices = []string{"GPU-0"}
			st.GPUs = []model.ServiceGPU{{UUID: "GPU-0", Index: 0}}
			if err := writeServiceState(serviceStateDir(e.w.workDir), st); err != nil {
				t.Fatal(err)
			}
		}
		e.fs.assigned = []model.AssignedService{assignedService("svc_g1"), assignedService("svc_g2")}
		run := startWorker(t, e.w)
		waitLong(t, "report", func() bool { _, ok := e.fs.result("svc_g2"); return ok })
		res, _ := e.fs.result("svc_g2")
		if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "GPU device GPU-0 is already held") {
			t.Errorf("result = %s %q", res.State, res.Stderr)
		}
		if !stoppedWithin(exited2, 10*time.Second) {
			t.Error("the refused service was not stopped")
		}
		if !e.w.active.has("svc_g1") {
			t.Error("svc_g1 was not taken up")
		}
		if err := e.w.gpuLedger.hold(whole("GPU-0")); err == nil {
			t.Error("GPU-0 is free although svc_g1 holds it")
		}
		_ = run.stop()
	})

	t.Run("exits: FAILED with exit code -1, no log tail, the log's path", func(t *testing.T) {
		e := setup(t)
		cmd, exited := startGroupLeader(t)
		st := keptState(t, e.w, "svc_exit", cmd.Process.Pid, e.lo)
		logPath := filepath.Join(st.TaskDir, serviceStderrFile)
		if err := os.WriteFile(logPath, []byte("token=SECRET-IN-THE-LOG\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		e.fs.assigned = []model.AssignedService{assignedService("svc_exit")}
		run := startWorker(t, e.w)
		waitLong(t, "taken up", func() bool { return e.w.active.has("svc_exit") })
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-exited
		waitLong(t, "report", func() bool { _, ok := e.fs.result("svc_exit"); return ok })
		res, _ := e.fs.result("svc_exit")
		want := adoptedExitNote + "\nservice stderr log on the worker host: " + logPath
		if res.State != model.TaskStateFailed || res.ExitCode == nil || *res.ExitCode != -1 || res.Stderr != want {
			t.Errorf("result = %s exit %v %q, want FAILED, -1, %q", res.State, res.ExitCode, res.Stderr, want)
		}
		_ = run.stop()
	})

	t.Run("state file of an earlier boot: removed, nothing signalled", func(t *testing.T) {
		e := setup(t)
		cmd1, exited1 := startGroupLeader(t)
		cmd2, exited2 := startGroupLeader(t)
		for _, c := range []struct {
			id  string
			pid int
		}{{"svc_boot_listed", cmd1.Process.Pid}, {"svc_boot_unlisted", cmd2.Process.Pid}} {
			st := keptState(t, e.w, c.id, c.pid, e.lo)
			st.BootID = "an-earlier-boot"
			if err := writeServiceState(serviceStateDir(e.w.workDir), st); err != nil {
				t.Fatal(err)
			}
		}
		e.fs.assigned = []model.AssignedService{assignedService("svc_boot_listed")}
		run := startWorker(t, e.w)
		waitLong(t, "report", func() bool { _, ok := e.fs.result("svc_boot_listed"); return ok })
		res, _ := e.fs.result("svc_boot_listed")
		if res.State != model.TaskStateFailed || res.Stderr != "process gone while the worker was down" {
			t.Errorf("result = %s %q", res.State, res.Stderr)
		}
		for _, id := range []string{"svc_boot_listed", "svc_boot_unlisted"} {
			if _, err := os.Lstat(serviceStatePath(serviceStateDir(e.w.workDir), id)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("state file of %s: %v, want it removed", id, err)
			}
		}
		// The recorded pids are live processes of this boot: never signalled.
		if stoppedWithin(exited1, 300*time.Millisecond) || stoppedWithin(exited2, 10*time.Millisecond) {
			t.Error("a process named by a state file of an earlier boot was stopped")
		}
		if strings.Contains(e.logs.String(), "a process may still run") {
			t.Errorf("WARN about a process that may still run after a reboot:\n%s", e.logs.String())
		}
		if _, ok := e.fs.result("svc_boot_unlisted"); ok {
			t.Error("an unlisted service was reported")
		}
		_ = run.stop()
	})

	t.Run("scheme and stop grace of the state file: used only when valid", func(t *testing.T) {
		for _, c := range []struct {
			name       string
			scheme     string
			grace      int
			wantScheme string
			wantGrace  int
		}{
			{"valid", "https", 7, "https", 7},
			{"invalid: the task's", "gopher", 100000, "http", 40},
		} {
			t.Run(c.name, func(t *testing.T) {
				e := setup(t)
				cmd, _ := startGroupLeader(t)
				st := keptState(t, e.w, "svc_vals", cmd.Process.Pid, e.lo)
				st.Scheme, st.StopGraceSeconds = c.scheme, c.grace
				if err := writeServiceState(serviceStateDir(e.w.workDir), st); err != nil {
					t.Fatal(err)
				}
				e.fs.assigned = []model.AssignedService{assignedService("svc_vals")}
				run := startWorker(t, e.w)
				waitLong(t, "taken up", func() bool { return e.w.active.has("svc_vals") })
				var scheme string
				var grace time.Duration
				e.w.services.update("svc_vals", func(en *serviceEntry) { scheme, grace = en.scheme, en.stopGrace })
				if scheme != c.wantScheme || grace != time.Duration(c.wantGrace)*serviceTimeUnit {
					t.Errorf("scheme %q stop grace %s, want %q and %d units", scheme, grace, c.wantScheme, c.wantGrace)
				}
				_ = run.stop()
			})
		}
	})

	t.Run("GPU devices and GPUs differ: stopped, FAILED", func(t *testing.T) {
		e := setup(t)
		e.w.gpuLedger = newGPULedger(fakeGPUs(2))
		cmd, exited := startGroupLeader(t)
		st := keptState(t, e.w, "svc_gpumix", cmd.Process.Pid, e.lo)
		st.GPUDevices = []string{"GPU-0"}
		st.GPUs = []model.ServiceGPU{{UUID: "GPU-1", Index: 1}}
		if err := writeServiceState(serviceStateDir(e.w.workDir), st); err != nil {
			t.Fatal(err)
		}
		e.fs.assigned = []model.AssignedService{assignedService("svc_gpumix")}
		run := startWorker(t, e.w)
		waitLong(t, "report", func() bool { _, ok := e.fs.result("svc_gpumix"); return ok })
		if res, _ := e.fs.result("svc_gpumix"); res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "name different devices") {
			t.Errorf("result = %s %q", res.State, res.Stderr)
		}
		if !stoppedWithin(exited, 10*time.Second) {
			t.Error("the refused service was not stopped")
		}
		_ = run.stop()
	})

	t.Run("state file not rewritable: stopped, FAILED", func(t *testing.T) {
		e := setup(t)
		// The rewrite names this worker with a 20-digit start time instead
		// of a 1-digit one: padded to just under the cap, it no longer fits.
		setHook(t, &testHookServiceIdentity, func(x *Worker, id *serviceIdentity) {
			if x == e.w {
				id.startTime = math.MaxUint64
			}
		})
		cmd, exited := startGroupLeader(t)
		st := keptState(t, e.w, "svc_rw", cmd.Process.Pid, e.lo)
		st.WorkerStartTime = 1
		st.ImageSHA256 = "x"
		base, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		st.ImageSHA256 = strings.Repeat("a", serviceStateMaxBytes-8-len(base)+1)
		if err := writeServiceState(serviceStateDir(e.w.workDir), st); err != nil {
			t.Fatal(err)
		}
		e.fs.assigned = []model.AssignedService{assignedService("svc_rw")}
		run := startWorker(t, e.w)
		waitLong(t, "report", func() bool { _, ok := e.fs.result("svc_rw"); return ok })
		if res, _ := e.fs.result("svc_rw"); res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "cannot be rewritten") {
			t.Errorf("result = %s %q", res.State, res.Stderr)
		}
		if !stoppedWithin(exited, 10*time.Second) {
			t.Error("the service was not stopped")
		}
		if e.w.active.has("svc_rw") {
			t.Error("taken up although its state file could not be rewritten")
		}
		_ = run.stop()
	})

	// A service with ready_at in its state file is reported from the first
	// heartbeat in its recorded health state, with that ready_at: ready
	// (also a file of an older worker, without health_state), or unhealthy;
	// failure_threshold failed checks (nothing listens on its port) turn a
	// ready one unhealthy. One never ready is starting.
	t.Run("first reported state: the recorded health state, starting without ready_at", func(t *testing.T) {
		shrinkServiceTimers(t)
		setHook(t, &adoptedPollInterval, 20*time.Millisecond)
		fs := newFakeServer(t, regRespResumed)
		logs := &syncBuffer{}
		w := keepTestWorker(t, fs, 4, logs)
		lo, _ := freePortRange(t, 4)
		readyAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
		cases := []struct {
			id, health string // health "-": no ready_at
			want       string
		}{
			{"svc_ready", model.ServiceStateReady, model.ServiceStateReady},
			{"svc_unhealthy", model.ServiceStateUnhealthy, model.ServiceStateUnhealthy},
			{"svc_oldfile", "", model.ServiceStateReady},
			{"svc_neverready", "-", model.ServiceStateStarting},
		}
		var assigned []model.AssignedService
		for i, c := range cases {
			cmd, _ := startGroupLeader(t)
			st := keptState(t, w, c.id, cmd.Process.Pid, lo+i)
			if c.health != "-" {
				st.LaunchedAt = readyAt.Add(-time.Minute)
				st.ReadyAt = &readyAt
				st.HealthState = c.health
				if err := writeServiceState(serviceStateDir(w.workDir), st); err != nil {
					t.Fatal(err)
				}
			}
			assigned = append(assigned, assignedService(c.id))
		}
		fs.assigned = assigned
		var first atomic.Value // []byte
		var once sync.Once
		fs.setOnHeartbeat(func(body []byte) { once.Do(func() { first.Store(append([]byte(nil), body...)) }) })
		run := startWorker(t, w)
		defer func() { _ = run.stop() }()
		waitLong(t, "the first heartbeat", func() bool { return first.Load() != nil })
		_, services := heartbeatBody(first.Load().([]byte))
		got := map[string]model.ServiceReport{}
		for _, s := range services {
			got[s.TaskID] = s
		}
		for _, c := range cases {
			r := got[c.id]
			wantReadyAt := c.health != "-"
			if r.State != c.want || (r.ReadyAt != nil) != wantReadyAt || (wantReadyAt && !r.ReadyAt.Equal(readyAt)) {
				t.Errorf("first report of %s = %s ready_at %v, want %s (ready_at recorded: %v)", c.id, r.State, r.ReadyAt, c.want, wantReadyAt)
			}
		}
		waitLong(t, "the ready service reported unhealthy", func() bool {
			for _, s := range fs.lastServices() {
				if s.TaskID == "svc_ready" && s.State == model.ServiceStateUnhealthy {
					return s.ReadyAt != nil && s.ReadyAt.Equal(readyAt)
				}
			}
			return false
		})
		if strings.Contains(logs.String(), "from=starting") {
			t.Errorf("a service with ready_at went through starting:\n%s", logs.String())
		}
		// The change to unhealthy was recorded in its state file.
		waitFor(t, "health_state unhealthy in the state file", func() bool {
			st, err := readServiceState(serviceStatePath(serviceStateDir(w.workDir), "svc_ready"))
			return err == nil && st.HealthState == model.ServiceStateUnhealthy && st.ReadyAt != nil && st.ReadyAt.Equal(readyAt)
		})
	})

	t.Run("no free slot: stopped, FAILED", func(t *testing.T) {
		shrinkServiceTimers(t)
		setHook(t, &adoptedPollInterval, 20*time.Millisecond)
		fs := newFakeServer(t, regRespResumed)
		w := keepTestWorker(t, fs, 1, &syncBuffer{})
		lo, _ := freePortRange(t, 2)
		cmd1, _ := startGroupLeader(t)
		cmd2, exited2 := startGroupLeader(t)
		keptState(t, w, "svc_s1", cmd1.Process.Pid, lo)
		keptState(t, w, "svc_s2", cmd2.Process.Pid, lo+1)
		fs.assigned = []model.AssignedService{assignedService("svc_s1"), assignedService("svc_s2")}
		run := startWorker(t, w)
		waitLong(t, "report", func() bool { _, ok := fs.result("svc_s2"); return ok })
		if res, _ := fs.result("svc_s2"); res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "no free slot") {
			t.Errorf("result = %s %q", res.State, res.Stderr)
		}
		if !stoppedWithin(exited2, 10*time.Second) {
			t.Error("the refused service was not stopped")
		}
		if !w.active.has("svc_s1") {
			t.Error("svc_s1 was not taken up")
		}
		_ = run.stop()
	})

	// The server sends the stop in the first heartbeat's answer (cancel_tasks)
	// for a service with a stop request or whose submission ended; the worker
	// stops it and reports SKIPPED (the server keeps SKIPPED only with a stop
	// request or a cancelled submission, as for any service).
	for _, c := range []struct {
		name string
		mod  func(*model.AssignedService)
	}{
		{"stop requested", func(a *model.AssignedService) { a.StopRequested = true }},
		{"submission not live", func(a *model.AssignedService) { a.SubmissionLive = false }},
	} {
		t.Run(c.name+": stopped, SKIPPED", func(t *testing.T) {
			e := setup(t)
			cmd, exited := startGroupLeader(t)
			keptState(t, e.w, "svc_sr", cmd.Process.Pid, e.lo)
			as := assignedService("svc_sr")
			c.mod(&as)
			e.fs.assigned = []model.AssignedService{as}
			e.fs.setCancelTasks("svc_sr")
			run := startWorker(t, e.w)
			waitLong(t, "report", func() bool { _, ok := e.fs.result("svc_sr"); return ok })
			if res, _ := e.fs.result("svc_sr"); res.State != model.TaskStateSkipped || !strings.HasPrefix(res.Stderr, "service stopped on request") {
				t.Errorf("result = %s %q, want SKIPPED", res.State, res.Stderr)
			}
			if !stoppedWithin(exited, 10*time.Second) {
				t.Error("the service was not stopped")
			}
			_ = run.stop()
		})
	}
}

// Not resumed (a new row): the old services are not this worker's any more;
// the ordinary sweep stops them and nothing is taken up.
func TestKeepServices_NotResumedSweeps(t *testing.T) {
	shrinkServiceTimers(t)
	fs := newFakeServer(t, regRespKeep)
	logs := &syncBuffer{}
	w := keepTestWorker(t, fs, 1, logs)
	cmd, exited := startGroupLeader(t)
	lo, _ := freePortRange(t, 1)
	keptState(t, w, "svc_old", cmd.Process.Pid, lo)
	run := startWorker(t, w)
	if !stoppedWithin(exited, 10*time.Second) {
		t.Error("the old service was not stopped")
	}
	waitLong(t, "registration", func() bool { return fs.registration() != nil })
	// The sweep logs and removes the file after the group is gone.
	waitLong(t, "state file removed", func() bool {
		_, err := os.Lstat(serviceStatePath(serviceStateDir(w.workDir), "svc_old"))
		return errors.Is(err, os.ErrNotExist)
	})
	if indexOf(fs.eventLog(), "services") >= 0 {
		t.Error("asked for services although the row was not resumed")
	}
	if !strings.Contains(logs.String(), "stopped a service left behind by an earlier worker process") {
		t.Errorf("no sweep WARN:\n%s", logs.String())
	}
	_ = run.stop()
}

// An old server (neither resumed nor incarnation): one WARN, the sweep, and a
// plain service-mode worker that stops its services at shutdown.
func TestKeepServices_OldServer(t *testing.T) {
	shrinkServiceTimers(t)
	stub := installFakeModelApptainer(t)
	fs := newFakeServer(t, regRespService, serviceTask("svc_new", "healthy", nil))
	logs := &syncBuffer{}
	w := keepTestWorker(t, fs, 2, logs)
	cmd, exited := startGroupLeader(t)
	lo, _ := freePortRange(t, 1)
	keptState(t, w, "svc_old", cmd.Process.Pid, lo)
	run := startWorker(t, w)
	if !stoppedWithin(exited, 10*time.Second) {
		t.Error("the old service was not stopped")
	}
	waitLong(t, "ready", func() bool { s, _ := registryState(w, "svc_new"); return s == model.ServiceStateReady })
	if n := strings.Count(logs.String(), "needs a server with #400 (GoWe 0.35.0 or later)"); n != 1 {
		t.Errorf("%d WARNs about the old server, want 1:\n%s", n, logs.String())
	}
	if err := run.stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	res, ok := fs.result("svc_new")
	if !ok || res.State != model.TaskStateFailed || !strings.HasPrefix(res.Stderr, "worker shut down; service stopped") {
		t.Errorf("result = %v %s %q, want stopped at shutdown", ok, res.State, res.Stderr)
	}
	if indexOf(fs.eventLog(), "deregister") < 0 {
		t.Error("no deregistration")
	}
	if pids := stubPIDs(stub); len(pids) != 1 || !groupGone(pids[0]) {
		t.Errorf("service left running by a worker that cannot keep it (pids %v)", pids)
	}
}

// writeWorkerFile writes worker.json naming row id for w (the name and group
// startWorker registers with).
func writeWorkerFile(t *testing.T, w *Worker, id string) {
	t.Helper()
	f := serviceWorkerFile{WorkerID: id, Name: "w", Group: "default", HostID: testServiceHostID}
	if err := writeServiceWorkerFile(serviceStateDir(w.workDir), f); err != nil {
		t.Fatal(err)
	}
}

// runUntilReturn runs w until Run returns by itself and returns its error.
func runUntilReturn(t *testing.T, w *Worker) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	err := w.Run(ctx, Config{Name: "w", Group: "default", Runtime: "none"})
	if ctx.Err() != nil {
		t.Fatalf("Run did not return by itself (returned %v at the deadline)", err)
	}
	return err
}

// countEvents counts the events of fs equal to e.
func countEvents(fs *fakeServer, e string) int {
	n := 0
	for _, x := range fs.eventLog() {
		if x == e {
			n++
		}
	}
	return n
}

// noHeartbeat reports whether fs received no heartbeat.
func noHeartbeat(fs *fakeServer) bool {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.lastHB == nil
}

// errorLines returns the ERROR lines of logs that contain every one of subs.
func errorLines(logs *syncBuffer, subs ...string) int {
	n := 0
lines:
	for _, line := range strings.Split(logs.String(), "\n") {
		if !strings.Contains(line, "level=ERROR") {
			continue
		}
		for _, s := range subs {
			if !strings.Contains(line, s) {
				continue lines
			}
		}
		n++
	}
	return n
}

// checkKeptUntouched fails unless the kept service of taskID still runs (its
// process has not exited) and its state file is still there.
func checkKeptUntouched(t *testing.T, w *Worker, taskID string, exited <-chan struct{}) {
	t.Helper()
	if stoppedWithin(exited, 300*time.Millisecond) {
		t.Errorf("the kept service %s was stopped", taskID)
	}
	if _, err := os.Lstat(serviceStatePath(serviceStateDir(w.workDir), taskID)); err != nil {
		t.Errorf("state file of %s: %v, want it kept", taskID, err)
	}
}

// The request for the assigned services keeps failing: retried (not after a
// 4xx), then one ERROR and a non-zero exit, with every kept service and file
// left alone, nothing reported or deregistered, no heartbeat sent.
func TestKeepServices_AssignedServicesFailure(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		wantRetried bool
	}{
		{"5xx: retried, then not starting", http.StatusInternalServerError, true},
		{"4xx: not retried", http.StatusForbidden, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shrinkServiceTimers(t)
			setHook(t, &assignedServicesRetryWindow, 300*time.Millisecond)
			setHook(t, &assignedServicesRetryBackoff, 10*time.Millisecond)
			fs := newFakeServer(t, regRespResumed)
			fs.servicesStatus = tt.status
			fs.assigned = []model.AssignedService{assignedService("svc_old")}
			logs := &syncBuffer{}
			w := keepTestWorker(t, fs, 1, logs)
			writeWorkerFile(t, w, "wrk_1")
			cmd, exited := startGroupLeader(t)
			lo, _ := freePortRange(t, 1)
			keptState(t, w, "svc_old", cmd.Process.Pid, lo)

			err := runUntilReturn(t, w)
			if err == nil || !strings.Contains(err.Error(), "cannot ask the server which services it holds worker wrk_1 responsible for") {
				t.Errorf("Run = %v, want the start-up refusal", err)
			}
			n := countEvents(fs, "services")
			if (tt.wantRetried && n < 2) || (!tt.wantRetried && n != 1) {
				t.Errorf("%d services requests (retried: %v)", n, tt.wantRetried)
			}
			checkKeptUntouched(t, w, "svc_old", exited)
			if f, err := readServiceWorkerFile(serviceStateDir(w.workDir)); err != nil || f.WorkerID != "wrk_1" {
				t.Errorf("worker.json = %+v, %v; want it naming wrk_1", f, err)
			}
			for _, e := range fs.eventLog() {
				if e == "deregister" || strings.HasPrefix(e, "complete:") || strings.HasPrefix(e, "checkout:") {
					t.Errorf("event %q after the request failed", e)
				}
			}
			if !noHeartbeat(fs) {
				t.Error("a heartbeat was sent")
			}
			if n := errorLines(logs, "cannot ask the server which services", "worker_id=wrk_1", "state_files=1"); n != 1 {
				t.Errorf("%d ERROR lines naming the worker and the state files, want 1:\n%s", n, logs.String())
			}
			checkNoIncarnationLogged(t, logs)
		})
	}
}

// A shutdown while the worker waits for the services request stops nothing,
// removes nothing, reports and deregisters nothing; Run returns nil.
func TestKeepServices_ShutdownDuringAssignedServices(t *testing.T) {
	shrinkServiceTimers(t)
	fs := newFakeServer(t, regRespResumed)
	entered := make(chan struct{}, 1)
	fs.onServices = func(r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-r.Context().Done() // no answer: the worker gives up when it shuts down
	}
	fs.assigned = []model.AssignedService{assignedService("svc_old")}
	logs := &syncBuffer{}
	w := keepTestWorker(t, fs, 1, logs)
	writeWorkerFile(t, w, "wrk_1")
	cmd, exited := startGroupLeader(t)
	lo, _ := freePortRange(t, 1)
	keptState(t, w, "svc_old", cmd.Process.Pid, lo)
	run := startWorker(t, w)
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("no services request")
	}
	if err := run.stop(); err != nil {
		t.Errorf("Run = %v, want nil for a shutdown during the start-up", err)
	}
	checkKeptUntouched(t, w, "svc_old", exited)
	if _, err := readServiceWorkerFile(serviceStateDir(w.workDir)); err != nil {
		t.Errorf("worker.json: %v, want it kept", err)
	}
	for _, e := range fs.eventLog() {
		if e == "deregister" || strings.HasPrefix(e, "complete:") || strings.HasPrefix(e, "checkout:") {
			t.Errorf("event %q after a shutdown during the start-up", e)
		}
	}
	if !noHeartbeat(fs) {
		t.Error("a heartbeat was sent")
	}
}

// The server did not take up the row worker.json names.
func TestKeepServices_NotResumedWithSavedRow(t *testing.T) {
	t.Run("a kept service runs: not swept, new row deregistered, start refused", func(t *testing.T) {
		shrinkServiceTimers(t)
		fs := newFakeServer(t, regRespKeep) // a new row, wrk_1
		logs := &syncBuffer{}
		w := keepTestWorker(t, fs, 1, logs)
		writeWorkerFile(t, w, "wrk_old")
		cmd, exited := startGroupLeader(t)
		lo, _ := freePortRange(t, 1)
		keptState(t, w, "svc_live", cmd.Process.Pid, lo)

		err := runUntilReturn(t, w)
		if err == nil || !strings.Contains(err.Error(), "wrk_old") || !strings.Contains(err.Error(), "svc_live") {
			t.Errorf("Run = %v, want the refusal naming wrk_old and svc_live", err)
		}
		if got := fs.registration()["worker_id"]; got != "wrk_old" {
			t.Errorf("registration worker_id = %v, want wrk_old", got)
		}
		checkKeptUntouched(t, w, "svc_live", exited)
		if countEvents(fs, "deregister") != 1 {
			t.Errorf("events %v: want the new row deregistered once", fs.eventLog())
		}
		if f, err := readServiceWorkerFile(serviceStateDir(w.workDir)); err != nil || f.WorkerID != "wrk_old" {
			t.Errorf("worker.json = %+v, %v; want it kept naming wrk_old", f, err)
		}
		if indexOf(fs.eventLog(), "services") >= 0 || !noHeartbeat(fs) {
			t.Errorf("events %v: asked for services or sent a heartbeat", fs.eventLog())
		}
		if n := errorLines(logs, "did not take up this worker's earlier row", "old_worker_id=wrk_old", "svc_live", "force-release"); n != 1 {
			t.Errorf("%d ERROR lines naming the old row, the service and the remedies, want 1:\n%s", n, logs.String())
		}
	})

	t.Run("no kept service runs: swept, new id saved, WARN", func(t *testing.T) {
		shrinkServiceTimers(t)
		fs := newFakeServer(t, regRespKeep)
		logs := &syncBuffer{}
		w := keepTestWorker(t, fs, 1, logs)
		writeWorkerFile(t, w, "wrk_old")
		cmd, exited := startGroupLeader(t)
		lo, _ := freePortRange(t, 1)
		keptState(t, w, "svc_dead", cmd.Process.Pid, lo)
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-exited
		run := startWorker(t, w)
		waitLong(t, "worker.json naming the new row", func() bool {
			f, err := readServiceWorkerFile(serviceStateDir(w.workDir))
			return err == nil && f.WorkerID == "wrk_1"
		})
		waitLong(t, "state file removed", func() bool {
			_, err := os.Lstat(serviceStatePath(serviceStateDir(w.workDir), "svc_dead"))
			return errors.Is(err, os.ErrNotExist)
		})
		if indexOf(fs.eventLog(), "deregister") >= 0 {
			t.Error("deregistered although the start went on")
		}
		warned := false
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, "level=WARN") && strings.Contains(line, "old_worker_id=wrk_old") && strings.Contains(line, "force-release") {
				warned = true
			}
		}
		if !warned {
			t.Errorf("no WARN naming the old row:\n%s", logs.String())
		}
		_ = run.stop()
	})

	t.Run("no saved row: no claim about an earlier process", func(t *testing.T) {
		shrinkServiceTimers(t)
		fs := newFakeServer(t, regRespKeep)
		logs := &syncBuffer{}
		w := keepTestWorker(t, fs, 1, logs)
		run := startWorker(t, w)
		waitLong(t, "worker.json", func() bool {
			_, err := readServiceWorkerFile(serviceStateDir(w.workDir))
			return err == nil
		})
		_ = run.stop()
		if reg := fs.registration(); reg == nil || reg["worker_id"] != nil {
			t.Errorf("registration %v, want one without worker_id", reg)
		}
		if !strings.Contains(logs.String(), "the server registered this worker as a new worker") {
			t.Errorf("no INFO about the new row:\n%s", logs.String())
		}
		for _, s := range []string{"are not this worker's any more", "old_worker_id", "left behind by an earlier worker process"} {
			if strings.Contains(logs.String(), s) {
				t.Errorf("log claims %q although nothing was left:\n%s", s, logs.String())
			}
		}
	})
}

// worker.json cannot be written: at shutdown the worker stops and reports its
// service and deregisters, as without --keep-services.
func TestKeepServices_WorkerFileUnwritable(t *testing.T) {
	shrinkServiceTimers(t)
	stub := installFakeModelApptainer(t)
	fs := newFakeServer(t, regRespKeep, serviceTask("svc_w", "healthy", nil))
	logs := &syncBuffer{}
	w := keepTestWorker(t, fs, 1, logs)
	// A non-empty directory where worker.json goes: it cannot be replaced,
	// while the state files can still be written.
	if err := os.MkdirAll(filepath.Join(serviceStateDir(w.workDir), serviceWorkerFileName, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	run := startWorker(t, w)
	waitLong(t, "ready", func() bool { s, _ := registryState(w, "svc_w"); return s == model.ServiceStateReady })
	waitLong(t, "state file", func() bool {
		_, err := os.Lstat(serviceStatePath(serviceStateDir(w.workDir), "svc_w"))
		return err == nil
	})
	if err := run.stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	res, ok := fs.result("svc_w")
	if !ok || res.State != model.TaskStateFailed || !strings.HasPrefix(res.Stderr, "worker shut down; service stopped") {
		t.Errorf("result = %v %s %q, want stopped at shutdown", ok, res.State, res.Stderr)
	}
	if indexOf(fs.eventLog(), "deregister") < 0 {
		t.Error("no deregistration")
	}
	if pids := stubPIDs(stub); len(pids) != 1 || !groupGone(pids[0]) {
		t.Errorf("service left running although worker.json could not be written (pids %v)", pids)
	}
	if n := strings.Count(logs.String(), "worker id file not written"); n != 1 {
		t.Errorf("%d WARNs about worker.json, want 1:\n%s", n, logs.String())
	}
}

// groupMembersAlive returns the processes of process group pgid that are
// neither zombies nor dead.
func groupMembersAlive(pgid int) []int {
	src := dirProcSource(procRoot)
	pids, _ := src.pids()
	var out []int
	for _, pid := range pids {
		if ps, err := src.stat(pid); err == nil && ps.pgrp == pgid && ps.state != "Z" && ps.state != "X" {
			out = append(out, pid)
		}
	}
	return out
}

// startSessionGroup starts a session leader (pid = process group) running
// "sleep 60", with a member of its group that ignores SIGTERM, and releases
// it: no goroutine of this test waits for it, as for a service a restarted
// worker takes up (no toolexec waiter reaps it and kills its group). When
// the leader ends it stays a zombie child of the test process until the
// cleanup reaps it. It returns the leader's and the member's pid.
func startSessionGroup(t *testing.T) (leader, member int) {
	t.Helper()
	memberFile := filepath.Join(t.TempDir(), "member")
	script := `trap "" TERM; sleep 60 & echo $! > '` + memberFile + `.tmp'; mv '` + memberFile + `.tmp' '` + memberFile + `'; trap - TERM; exec sleep 60`
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	leader = cmd.Process.Pid
	_ = cmd.Process.Release()
	t.Cleanup(func() {
		_ = syscall.Kill(-leader, syscall.SIGKILL)
		var ws syscall.WaitStatus
		_, _ = syscall.Wait4(leader, &ws, 0, nil)
	})
	waitLong(t, "the group member's pid", func() bool {
		data, err := os.ReadFile(memberFile)
		if err != nil {
			return false
		}
		member, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && member > 0
	})
	waitLong(t, "the leader exec'd sleep", func() bool {
		comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", leader))
		return err == nil && strings.TrimSpace(string(comm)) == "sleep"
	})
	return leader, member
}

// When the leader of an adopted service is gone (stopped: it exits on
// SIGTERM; or ended by itself), a group member that ignores SIGTERM is
// killed: nothing of its group is left.
func TestAdoptedHandle_KillsGroupLeftovers(t *testing.T) {
	tests := []struct {
		name string
		end  func(t *testing.T, h *adoptedHandle, leader int)
	}{
		{"stopped", func(t *testing.T, h *adoptedHandle, _ int) {
			if h.Stop() {
				t.Error("Stop needed SIGKILL although the leader exits on SIGTERM")
			}
		}},
		{"leader ends by itself", func(t *testing.T, h *adoptedHandle, leader int) {
			_ = syscall.Kill(leader, syscall.SIGKILL) // the leader only
			select {
			case <-h.Done():
			case <-time.After(20 * time.Second):
				t.Fatal("the leader's end was not seen")
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setHook(t, &adoptedPollInterval, 20*time.Millisecond)
			leader, member := startSessionGroup(t)
			ps, err := readProcStat(leader)
			if err != nil || ps.pgrp != leader {
				t.Fatalf("leader stat %+v, %v; want it leading its group", ps, err)
			}
			if !slices.Contains(groupMembersAlive(leader), member) {
				t.Fatalf("member %d not in the group of %d", member, leader)
			}
			logs := &syncBuffer{}
			st := serviceState{TaskID: "svc_grp", PID: leader, PGID: leader, StartTime: ps.startTime}
			h, _ := newAdoptedHandle(st, filepath.Join(t.TempDir(), serviceStderrFile), 5*time.Second, slog.New(slog.NewTextHandler(logs, nil)))
			t.Cleanup(func() { _ = h.Close() })
			tt.end(t, h, leader)
			if left := groupMembersAlive(leader); len(left) != 0 {
				t.Errorf("processes of the group left running: %v (member %d)", left, member)
			}
			if !strings.Contains(logs.String(), "SIGKILL sent to what was left of a service's process group") {
				t.Errorf("no WARN about the leftovers:\n%s", logs.String())
			}
		})
	}
}

// startGroupLeaderSlowToStop is startGroupLeader with a leader that takes
// about a second to exit on SIGTERM.
func startGroupLeaderSlowToStop(t *testing.T) (*exec.Cmd, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command("sh", "-c", `trap 'sleep 1; exit 0' TERM; while :; do sleep 0.1; done`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		select {
		case <-exited:
		default:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-exited
		}
	})
	return cmd, exited
}

// The start-up stops (here a state file the server does not list, whose
// process takes a while to exit and holds a GPU) have ended when
// takeUpServices returns, before the first checkout.
func TestKeepServices_StartupStopsEndBeforeCheckout(t *testing.T) {
	shrinkServiceTimers(t)
	// Long enough that the process exits on SIGTERM, so the sweep returns
	// only once its group is gone (not right after a SIGKILL).
	setHook(t, &leftoverServiceStopWait, 30*time.Second)
	fs := newFakeServer(t, regRespResumed) // lists nothing
	logs := &syncBuffer{}
	w := keepTestWorker(t, fs, 2, logs)
	w.gpuLedger = newGPULedger(fakeGPUs(2))
	cmd, _ := startGroupLeaderSlowToStop(t)
	pid := cmd.Process.Pid
	lo, _ := freePortRange(t, 1)
	st := keptState(t, w, "svc_unlisted", pid, lo)
	st.GPUDevices = []string{"GPU-0"}
	st.GPUs = []model.ServiceGPU{{UUID: "GPU-0", Index: 0}}
	if err := writeServiceState(serviceStateDir(w.workDir), st); err != nil {
		t.Fatal(err)
	}
	if _, err := w.client.Register(context.Background(), "w", "", "default", "none", RegisterOptions{ServiceMode: true, Resumable: true, WorkerID: "wrk_1"}); err != nil {
		t.Fatal(err)
	}
	ts := newTaskSlots(2)
	started := time.Now()
	if err := w.takeUpServices(context.Background(), ts, "w", "default", "wrk_1"); err != nil {
		t.Fatal(err)
	}
	if ps, err := readProcStat(pid); err == nil && ps.state != "Z" {
		t.Errorf("the unlisted service still runs when takeUpServices returns (%s after its start)", time.Since(started).Round(time.Millisecond))
	}
	ts.wg.Wait()
	if _, err := os.Lstat(serviceStatePath(serviceStateDir(w.workDir), "svc_unlisted")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state file: %v, want it removed", err)
	}
	if err := w.gpuLedger.hold(whole("GPU-0")); err != nil {
		t.Errorf("GPU-0 after the stop: %v, want it free", err)
	}
	if len(ts.slots) != 0 {
		t.Errorf("%d slots taken, want none", len(ts.slots))
	}
}

// 409 WorkerRowTakenOver to one kind of request: every service is left
// running, the request is not retried, nothing is deregistered, Run returns
// errWorkerSuperseded.
func TestKeepServices_TakenOver(t *testing.T) {
	refusedOn := func(suffix string) func(string, string) bool {
		return func(_, path string) bool { return strings.HasSuffix(path, suffix) }
	}
	countRefused := func(fs *fakeServer) int {
		n := 0
		for _, e := range fs.eventLog() {
			if strings.HasPrefix(e, "refused:") {
				n++
			}
		}
		return n
	}

	t.Run("assigned services", func(t *testing.T) {
		shrinkServiceTimers(t)
		fs := newFakeServer(t, regRespResumed)
		fs.takenOverOn = refusedOn("/services")
		logs := &syncBuffer{}
		w := keepTestWorker(t, fs, 1, logs)
		writeWorkerFile(t, w, "wrk_1")
		cmd, exited := startGroupLeader(t)
		lo, _ := freePortRange(t, 1)
		keptState(t, w, "svc_old", cmd.Process.Pid, lo)
		if err := runUntilReturn(t, w); !errors.Is(err, errWorkerSuperseded) {
			t.Errorf("Run = %v, want errWorkerSuperseded", err)
		}
		checkKeptUntouched(t, w, "svc_old", exited)
		if n := countRefused(fs); n != 1 {
			t.Errorf("%d refused requests, want 1 (no retry)", n)
		}
		if indexOf(fs.eventLog(), "deregister") >= 0 || indexOf(fs.eventLog(), "refused:DELETE") >= 0 || !noHeartbeat(fs) {
			t.Errorf("events %v: deregistered or heartbeat sent", fs.eventLog())
		}
		checkNoIncarnationLogged(t, logs)
	})

	// runKept runs a --keep-services worker (concurrency 2) with one healthy
	// service until it is ready, then makes the server refuse what refuse
	// matches (and hands out the extra tasks).
	runKept := func(t *testing.T, refuse func(string, string) bool, extra ...*model.Task) (*Worker, *fakeServer, *loopRun, int) {
		shrinkServiceTimers(t)
		stub := installFakeModelApptainer(t)
		fs := newFakeServer(t, regRespKeep, serviceTask("svc_kept", "healthy", nil))
		logs := &syncBuffer{}
		w := serviceTestWorker(t, fs, 2, logs)
		w.keepServices = true
		run := startWorker(t, w)
		waitLong(t, "ready", func() bool { s, _ := registryState(w, "svc_kept"); return s == model.ServiceStateReady })
		pid := stubPIDs(stub)[0]
		t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
		fs.mu.Lock()
		fs.takenOverOn = refuse
		fs.queue = append(fs.queue, extra...)
		fs.mu.Unlock()
		waitLong(t, "superseded", w.superseded.Load)
		t.Cleanup(func() { checkNoIncarnationLogged(t, logs) })
		return w, fs, run, pid
	}
	checkKeptRunning := func(t *testing.T, w *Worker, fs *fakeServer, pid int) {
		t.Helper()
		if syscall.Kill(-pid, 0) != nil {
			t.Error("the kept service was stopped")
		}
		if _, err := os.Lstat(serviceStatePath(serviceStateDir(w.workDir), "svc_kept")); err != nil {
			t.Errorf("state file: %v, want it kept", err)
		}
		if _, ok := fs.result("svc_kept"); ok {
			t.Error("the kept service was reported")
		}
		if indexOf(fs.eventLog(), "deregister") >= 0 || indexOf(fs.eventLog(), "refused:DELETE") >= 0 {
			t.Errorf("events %v: deregistration attempted", fs.eventLog())
		}
	}

	t.Run("checkout", func(t *testing.T) {
		w, fs, run, pid := runKept(t, refusedOn("/work"))
		if err := run.stop(); !errors.Is(err, errWorkerSuperseded) {
			t.Errorf("Run = %v, want errWorkerSuperseded", err)
		}
		checkKeptRunning(t, w, fs, pid)
		if n := countEvents(fs, "refused:GET"); n != 1 {
			t.Errorf("%d refused checkouts, want 1", n)
		}
	})

	t.Run("complete", func(t *testing.T) {
		w, fs, run, pid := runKept(t, refusedOn("/complete"), serviceTask("svc_exits", "exits-with-3", nil))
		if err := run.stop(); !errors.Is(err, errWorkerSuperseded) {
			t.Errorf("Run = %v, want errWorkerSuperseded", err)
		}
		checkKeptRunning(t, w, fs, pid)
		if n := countEvents(fs, "refused:PUT"); n != 1 {
			t.Errorf("%d refused reports, want 1 (no retry)", n)
		}
	})

	t.Run("deregister", func(t *testing.T) {
		shrinkServiceTimers(t)
		fs := newFakeServer(t, regRespKeep)
		fs.takenOverOn = func(method, _ string) bool { return method == http.MethodDelete }
		logs := &syncBuffer{}
		w := keepTestWorker(t, fs, 1, logs)
		run := startWorker(t, w)
		waitLong(t, "worker.json", func() bool {
			_, err := readServiceWorkerFile(serviceStateDir(w.workDir))
			return err == nil
		})
		if err := run.stop(); !errors.Is(err, errWorkerSuperseded) {
			t.Errorf("Run = %v, want errWorkerSuperseded", err)
		}
		if n := countEvents(fs, "refused:DELETE"); n != 1 {
			t.Errorf("%d refused deregistrations, want 1 (no retry)", n)
		}
		if _, err := readServiceWorkerFile(serviceStateDir(w.workDir)); err != nil {
			t.Errorf("worker.json: %v, want it kept (the row is the newer process's)", err)
		}
	})
}

// While a second service is being stopped at the shutdown (a server stop
// request, a long stop grace), every heartbeat lists the service already
// detached, in running_tasks and services.
func TestKeepServices_HeartbeatListsDetachedWhileAnotherStops(t *testing.T) {
	shrinkServiceTimers(t)
	stub := installFakeModelApptainer(t)
	slow := serviceTask("svc_slow", "ignores-TERM", func(s *model.ServiceSpec) { s.StopGraceSeconds = 30 }) // 1.5 s, below the 3 s shutdown wait
	fs := newFakeServer(t, regRespKeep, serviceTask("svc_kept", "healthy", nil), slow)
	var afterDetach atomic.Bool
	var checked, omitted atomic.Int64
	fs.setOnHeartbeat(func(body []byte) {
		if !afterDetach.Load() {
			return
		}
		running, services := heartbeatBody(body)
		slowListed, keptListed := false, false
		for _, s := range services {
			switch s.TaskID {
			case "svc_slow":
				slowListed = true
			case "svc_kept":
				keptListed = true
			}
		}
		if !slowListed {
			return // svc_slow has ended: no longer the case under test
		}
		checked.Add(1)
		if !keptListed || !slices.Contains(running, "svc_kept") {
			omitted.Add(1)
		}
	})
	logs := &syncBuffer{}
	w := serviceTestWorker(t, fs, 2, logs)
	w.keepServices = true
	run := startWorker(t, w)
	for _, id := range []string{"svc_kept", "svc_slow"} {
		waitLong(t, id+" ready", func() bool { s, _ := registryState(w, id); return s == model.ServiceStateReady })
	}
	for _, pid := range stubPIDs(stub) {
		t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
	}
	fs.setCancelTasks("svc_slow")
	waitLong(t, "svc_slow stopping", func() bool { s, _ := registryState(w, "svc_slow"); return s == model.ServiceStateStopping })
	run.cancel() // the shutdown, while svc_slow is being stopped
	waitLong(t, "svc_kept detached", func() bool { return slices.Contains(w.services.detachedIDs(), "svc_kept") })
	afterDetach.Store(true)
	waitLong(t, "heartbeats while svc_slow is still being stopped", func() bool { return checked.Load() >= 3 })
	if n := omitted.Load(); n != 0 {
		t.Errorf("%d of %d heartbeats during the other stop omitted the detached service", n, checked.Load())
	}
	if err := run.stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res, ok := fs.result("svc_slow"); !ok || res.State != model.TaskStateSkipped {
		t.Errorf("svc_slow result %v %+v, want SKIPPED", ok, res)
		t.Logf("worker log:\n%s", logs.String())
	}
	if _, ok := fs.result("svc_kept"); ok {
		t.Error("the detached service was reported")
	}
}

// KillServices while the worker keeps its services spares a service with a
// state file, but kills one without (its launch in progress).
func TestKeepServices_KillServicesWhileKeeping(t *testing.T) {
	fs := newFakeServer(t, regRespKeep)
	w := superviseTestWorker(fs)
	kept, keptExited := startGroupLeader(t)
	fresh, freshExited := startGroupLeader(t)
	open := make(chan struct{})
	for _, c := range []struct {
		id        string
		pid       int
		stateFile bool
	}{{"svc_kept", kept.Process.Pid, true}, {"svc_fresh", fresh.Process.Pid, false}} {
		if _, err := w.services.reserve(c.id, &serviceEntry{}); err != nil {
			t.Fatal(err)
		}
		w.services.update(c.id, func(e *serviceEntry) {
			e.pid, e.done, e.state, e.stateFile = c.pid, open, model.ServiceStateReady, c.stateFile
		})
	}
	if n := w.KillServices(); n != 1 {
		t.Errorf("KillServices = %d, want 1", n)
	}
	if !stoppedWithin(freshExited, 5*time.Second) {
		t.Error("the service without a state file was not killed")
	}
	if stoppedWithin(keptExited, 300*time.Millisecond) {
		t.Error("the service with a state file was killed")
	}
}

// A service taken up after a restart is detached again at the next
// shutdown: still running, its state file kept (naming the second worker),
// not reported, no deregistration.
func TestKeepServices_AdoptedDetachedAgain(t *testing.T) {
	k := runAndKeep(t, "svc_keep")
	fsB := newFakeServer(t, regRespResumed)
	fsB.assigned = []model.AssignedService{assignedService("svc_keep")}
	logsB := &syncBuffer{}
	wB := serviceTestWorker(t, fsB, 1, logsB)
	wB.keepServices = true
	wB.workDir = k.w.workDir
	runB := startWorker(t, wB)
	waitLong(t, "taken up and ready", func() bool { s, _ := registryState(wB, "svc_keep"); return s == model.ServiceStateReady })
	if err := runB.stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !stillRunning(k.pid, 300*time.Millisecond) {
		t.Fatal("the service was stopped at the second shutdown")
	}
	st, err := readServiceState(serviceStatePath(serviceStateDir(wB.workDir), "svc_keep"))
	if err != nil || st.WorkerPID != os.Getpid() || st.ReadyAt == nil {
		t.Errorf("state file = %+v, %v; want it kept naming this process, with ready_at", st, err)
	}
	if _, ok := fsB.result("svc_keep"); ok {
		t.Error("the service was reported")
	}
	if indexOf(fsB.eventLog(), "deregister") >= 0 {
		t.Error("deregistered although a service was kept")
	}
	if !strings.Contains(logsB.String(), "service left running: the worker shuts down") {
		t.Errorf("no INFO for the detach:\n%s", logsB.String())
	}
}

// A state file whose writing worker process still runs: the start is
// refused before registering; nothing is touched.
func TestKeepServices_RefusesLiveStateWriter(t *testing.T) {
	shrinkServiceTimers(t)
	fs := newFakeServer(t, regRespResumed)
	logs := &syncBuffer{}
	w := keepTestWorker(t, fs, 1, logs)
	cmd, exited := startGroupLeader(t)
	lo, _ := freePortRange(t, 1)
	st := keptState(t, w, "svc_owned", cmd.Process.Pid, lo)
	self, err := readProcStat(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	st.WorkerPID, st.WorkerStartTime = os.Getpid(), self.startTime // a running worker process
	if err := writeServiceState(serviceStateDir(w.workDir), st); err != nil {
		t.Fatal(err)
	}
	err = runUntilReturn(t, w)
	if err == nil || !strings.Contains(err.Error(), "still runs service svc_owned") {
		t.Errorf("Run = %v, want the refusal", err)
	}
	if fs.registration() != nil {
		t.Error("registered although the start was refused")
	}
	checkKeptUntouched(t, w, "svc_owned", exited)
	if n := errorLines(logs, "another worker process still runs a service of this work directory"); n != 1 {
		t.Errorf("%d ERROR lines, want 1:\n%s", n, logs.String())
	}
}

// openAdoptedStderrLog opens only the very file the process writes its
// stderr to: never through a symlink, never another file, never a FIFO.
func TestOpenAdoptedStderrLog(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, serviceStderrFile)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	cmd := exec.Command("sleep", "60")
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	other := filepath.Join(dir, "other.log")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.log")
	if err := os.Symlink(logPath, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo.log")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, path, wantErr string
	}{
		{"its stderr", logPath, ""},
		{"a symlink to it", link, "too many levels of symbolic links"},
		{"another file", other, "is not the file the service writes its stderr to"},
		{"a FIFO", fifo, "is not a regular file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := openAdoptedStderrLog(tt.path, pid)
			if f != nil {
				_ = f.Close()
			}
			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("open: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Errorf("open = %v, want an error containing %q", err, tt.wantErr)
			case tt.wantErr != "" && f != nil:
				t.Error("a descriptor was returned with the error")
			}
		})
	}
}

// A 409 WorkerRowTakenOver: one ERROR, every service left running (no stop,
// no report), no deregistration, Run returns errWorkerSuperseded.
func TestKeepServices_Superseded(t *testing.T) {
	shrinkServiceTimers(t)
	stub := installFakeModelApptainer(t)
	fs := newFakeServer(t, regRespKeep, serviceTask("svc_sup", "healthy", nil))
	logs := &syncBuffer{}
	w := serviceTestWorker(t, fs, 1, logs)
	w.keepServices = true
	run := startWorker(t, w)
	waitLong(t, "ready", func() bool { s, _ := registryState(w, "svc_sup"); return s == model.ServiceStateReady })
	pid := stubPIDs(stub)[0]
	t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })

	fs.mu.Lock()
	fs.takenOver = true
	fs.mu.Unlock()
	waitLong(t, "superseded", w.superseded.Load)
	err := run.stop()
	if !errors.Is(err, errWorkerSuperseded) {
		t.Errorf("Run = %v, want errWorkerSuperseded", err)
	}
	if syscall.Kill(-pid, 0) != nil {
		t.Error("the service was stopped")
	}
	if _, err := os.Lstat(serviceStatePath(serviceStateDir(w.workDir), "svc_sup")); err != nil {
		t.Errorf("state file: %v, want it kept", err)
	}
	for _, e := range fs.eventLog() {
		if strings.HasPrefix(e, "complete:") || e == "deregister" || e == "refused:DELETE" {
			t.Errorf("event %q: a report or deregistration after the takeover", e)
		}
	}
	if _, ok := fs.result("svc_sup"); ok {
		t.Error("the service was reported")
	}
	errLines := 0
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "level=ERROR") && strings.Contains(line, "took up its row") {
			errLines++
		}
	}
	if errLines != 1 {
		t.Errorf("%d ERROR lines about the takeover, want 1:\n%s", errLines, logs.String())
	}
	if !strings.Contains(logs.String(), "service left running for the newer process of this worker") {
		t.Errorf("no INFO for the service left running:\n%s", logs.String())
	}
	checkNoIncarnationLogged(t, logs)
}

// GPU sharing and --keep-services: shared services are taken up again with
// their shares (the worker restarted without --gpu-share: the ledger holds
// shares anyway); a state file that disagrees with the server's assignment
// is refused; state files without a memory budget stay exclusive.
func TestKeepServices_AdoptSharedGPU(t *testing.T) {
	type svc struct {
		id  string
		mb  int64                 // budget in the state file (0: none)
		asg []model.GPUAssignment // the server's assignment
	}
	tests := []struct {
		name     string
		services []svc
		refused  string // task refused (FAILED), "" = all taken up
		wantErr  string
	}{
		{"two shares of one device", []svc{
			{"svc_s1", 600, []model.GPUAssignment{{UUID: "GPU-0", MemMB: 600}}},
			{"svc_s2", 400, []model.GPUAssignment{{UUID: "GPU-0", MemMB: 400}}},
		}, "", ""},
		{"assignment differs from the state file", []svc{
			{"svc_s1", 600, []model.GPUAssignment{{UUID: "GPU-0", MemMB: 600}}},
			{"svc_s2", 400, []model.GPUAssignment{{UUID: "GPU-0", MemMB: 300}}},
		}, "svc_s2", "its state file's GPU devices differ from the server's assignment"},
		{"pre-upgrade state files stay exclusive", []svc{
			{"svc_s1", 0, nil},
			{"svc_s2", 0, nil},
		}, "svc_s2", "GPU device GPU-0 is already held"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shrinkServiceTimers(t)
			setHook(t, &adoptedPollInterval, 20*time.Millisecond)
			fs := newFakeServer(t, regRespResumed)
			logs := &syncBuffer{}
			lo, _ := freePortRange(t, 3)
			w := keepTestWorker(t, fs, 2, logs)
			w.gpu = GPUWorkerConfig{Enabled: true}
			w.gpuInventory = fakeGPUs(2)
			w.gpuLedger = newGPULedger(w.gpuInventory) // as New builds it, --gpu-share or not
			exited := map[string]<-chan struct{}{}
			var assigned []model.AssignedService
			for i, s := range tt.services {
				cmd, ex := startGroupLeader(t)
				exited[s.id] = ex
				st := keptState(t, w, s.id, cmd.Process.Pid, lo+i)
				st.GPUDevices = []string{"GPU-0"}
				st.GPUs = []model.ServiceGPU{{UUID: "GPU-0", Index: 0, MemBudgetMB: s.mb}}
				if err := writeServiceState(serviceStateDir(w.workDir), st); err != nil {
					t.Fatal(err)
				}
				as := assignedService(s.id)
				as.Task.ChargedGPUs = loopPtr(1)
				as.Task.GPUAssignment = s.asg
				if s.mb > 0 {
					as.Task.RuntimeHints.GPUMemoryMB = s.mb
				}
				assigned = append(assigned, as)
			}
			fs.assigned = assigned
			run := startWorker(t, w)
			if tt.refused != "" {
				waitLong(t, "report", func() bool { _, ok := fs.result(tt.refused); return ok })
				res, _ := fs.result(tt.refused)
				if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, tt.wantErr) {
					t.Errorf("result = %s %q, want FAILED with %q", res.State, res.Stderr, tt.wantErr)
				}
				if !stoppedWithin(exited[tt.refused], 10*time.Second) {
					t.Error("the refused service was not stopped")
				}
			}
			for _, s := range tt.services {
				if s.id == tt.refused {
					continue
				}
				waitLong(t, s.id+" taken up", func() bool { return w.active.has(s.id) })
			}
			if tt.refused == "" {
				// Both shares stay held: nothing more fits, no whole claim.
				if err := w.gpuLedger.hold([]gpuClaim{{Device: "GPU-0", MemMB: 1}}); err == nil {
					t.Error("GPU-0 has room although its two shares fill it")
				}
				if _, ok := fs.result("svc_s2"); ok {
					t.Error("svc_s2 was reported although it was taken up")
				}
			}
			_ = run.stop()
		})
	}
}

// A service taken up after a restart that ends while the server cannot store
// its report stays in the heartbeats until the report is accepted.
func TestKeepServices_AdoptedListedWhileReportRetried(t *testing.T) {
	shrinkServiceTimers(t)
	shrinkBackoff(t)
	setHook(t, &adoptedPollInterval, 20*time.Millisecond)
	fs := newFakeServer(t, regRespResumed)
	fs.completeDown.Store(true)
	w := keepTestWorker(t, fs, 1, &syncBuffer{})
	lo, _ := freePortRange(t, 1)
	cmd, _ := startGroupLeader(t)
	keptState(t, w, "svc_a", cmd.Process.Pid, lo)
	fs.assigned = []model.AssignedService{assignedService("svc_a")}
	run := startWorker(t, w)

	waitLong(t, "adopted", func() bool { return w.active.has("svc_a") })
	if err := syscall.Kill(cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitLong(t, "more than 3 failed reports", func() bool { return fs.failedReports.Load() > 3 })
	heartbeatLists(t, fs, "svc_a")
	fs.completeDown.Store(false)
	waitLong(t, "report", func() bool { _, ok := fs.result("svc_a"); return ok })
	if res, _ := fs.result("svc_a"); res.State != model.TaskStateFailed {
		t.Errorf("result = %s, want FAILED", res.State)
	}
	_ = run.stop()
}
