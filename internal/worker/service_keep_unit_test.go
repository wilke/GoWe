package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

func TestValidServiceTaskID_RefusesWorker(t *testing.T) {
	for id, want := range map[string]bool{"worker": false, "worker2": true, "a.worker": true, "svc_1": true, ".x": false} {
		if got := validServiceTaskID(id); got != want {
			t.Errorf("validServiceTaskID(%q) = %v, want %v", id, got, want)
		}
	}
	if err := writeServiceState(t.TempDir(), serviceState{TaskID: "worker"}); err == nil {
		t.Error("a state file named worker.json was written")
	}
}

func TestServiceWorkerFile(t *testing.T) {
	logs := &syncBuffer{}
	w := &Worker{svcStateDir: t.TempDir(), hostID: "h1", logger: slog.New(slog.NewTextHandler(logs, nil))}
	if got := w.savedWorkerID("w", "g"); got != "" {
		t.Errorf("no file: savedWorkerID = %q, want empty", got)
	}
	w.saveWorkerID("wrk_7", "w", "g")
	path := filepath.Join(w.svcStateDir, serviceWorkerFileName)
	if fi, err := os.Lstat(path); err != nil || fi.Mode() != 0o600 {
		t.Fatalf("worker.json: %v, %v; want a regular file of mode 0600", fi, err)
	}
	f, err := readServiceWorkerFile(w.svcStateDir)
	if err != nil || f != (serviceWorkerFile{WorkerID: "wrk_7", Name: "w", Group: "g", HostID: "h1"}) {
		t.Fatalf("read = %+v, %v", f, err)
	}
	tests := []struct {
		name, workerName, group, hostID, want string
	}{
		{"same worker", "w", "g", "h1", "wrk_7"},
		{"other name", "w2", "g", "h1", "wrk_7"}, // sent: the server refuses, kept services decide
		{"other group", "w", "g2", "h1", "wrk_7"},
		{"other host", "w", "g", "h2", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w.hostID = tt.hostID
			if got := w.savedWorkerID(tt.workerName, tt.group); got != tt.want {
				t.Errorf("savedWorkerID = %q, want %q", got, tt.want)
			}
		})
	}
	w.hostID = "h1"
	t.Run("empty id", func(t *testing.T) {
		if err := writeServiceWorkerFile(w.svcStateDir, serviceWorkerFile{Name: "w", Group: "g", HostID: "h1"}); err != nil {
			t.Fatal(err)
		}
		if got := w.savedWorkerID("w", "g"); got != "" {
			t.Errorf("savedWorkerID = %q, want empty", got)
		}
	})
	t.Run("symlink refused", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "elsewhere.json")
		data, _ := json.Marshal(serviceWorkerFile{WorkerID: "wrk_x", Name: "w", Group: "g", HostID: "h1"})
		if err := os.WriteFile(target, data, 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(path)
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if got := w.savedWorkerID("w", "g"); got != "" {
			t.Errorf("savedWorkerID through a symlink = %q, want empty", got)
		}
	})
	w.removeServiceWorkerFile()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after remove: %v", err)
	}
}

// worker.json is not a state file: neither listed nor warned about by the
// sweep.
func TestServiceStateFileNames_SkipWorkerFile(t *testing.T) {
	dir := t.TempDir()
	if err := writeServiceWorkerFile(dir, serviceWorkerFile{WorkerID: "wrk_1", Name: "w", Group: "g", HostID: "h1"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "svc_a.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, serviceSweepLockName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	names, err := serviceStateFileNames(dir)
	if err != nil || !reflect.DeepEqual(names, []string{"svc_a.json"}) {
		t.Errorf("names = %v, %v; want only svc_a.json", names, err)
	}
	logs := &syncBuffer{}
	w := &Worker{workDir: filepath.Dir(dir), svcStateDir: dir, logger: slog.New(slog.NewTextHandler(logs, nil))}
	w.sweepLeftoverServices()
	if strings.Contains(logs.String(), serviceWorkerFileName) {
		t.Errorf("the sweep looked at worker.json:\n%s", logs.String())
	}
	if _, err := os.Lstat(filepath.Join(dir, serviceWorkerFileName)); err != nil {
		t.Errorf("worker.json after the sweep: %v", err)
	}
}

// A state file of an older worker (no adoption fields) is still read; a new
// one round-trips them.
func TestServiceState_NewFieldsOptional(t *testing.T) {
	dir := t.TempDir()
	old := `{"task_id":"svc_old","pid":4242,"pgid":4242,"start_time":7,"port":20000,"launched_at":"2026-11-01T00:00:00Z",` +
		`"host_id":"h1","boot_id":"b1","worker_pid":99,"worker_start_time":3}`
	if err := os.WriteFile(filepath.Join(dir, "svc_old.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := readServiceState(filepath.Join(dir, "svc_old.json"))
	if err != nil || st.TaskDir != "" || st.ReadyAt != nil || st.GPUDevices != nil {
		t.Errorf("old file = %+v, %v; want it read without the new fields", st, err)
	}
	ready := time.Date(2026, 11, 2, 3, 4, 5, 0, time.UTC)
	full := serviceState{
		TaskID: "svc_new", PID: 4243, PGID: 4243, StartTime: 8, Port: 20001, LaunchedAt: ready,
		HostID: "h1", BootID: "b1", WorkerPID: 99, WorkerStartTime: 3,
		TaskDir: "/w/svc_new", GPUDevices: []string{"GPU-1"}, GPUs: []model.ServiceGPU{{UUID: "GPU-1", Index: 1}},
		ImageSHA256: "ab", Scheme: "https", StopGraceSeconds: 30, ReadyAt: &ready,
	}
	if err := writeServiceState(dir, full); err != nil {
		t.Fatal(err)
	}
	got, err := readServiceState(serviceStatePath(dir, "svc_new"))
	if err != nil || got.ReadyAt == nil || !got.ReadyAt.Equal(ready) || !got.LaunchedAt.Equal(ready) {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
	got.ReadyAt, got.LaunchedAt = full.ReadyAt, full.LaunchedAt
	if !reflect.DeepEqual(got, full) {
		t.Errorf("round trip = %+v\nwant %+v", got, full)
	}
	// Content a state file may not hold is refused, not written unreadable.
	big := full
	big.TaskDir = "/" + strings.Repeat("x", serviceStateMaxBytes)
	if err := writeServiceState(dir, big); err == nil {
		t.Error("an oversized state file was written")
	}
}

func TestGPULedger_Hold(t *testing.T) {
	l := newGPULedger(fakeGPUs(3))
	if err := l.hold(whole("GPU-1")); err != nil {
		t.Fatalf("hold GPU-1: %v", err)
	}
	for _, tt := range []struct {
		devices []string
		want    string
	}{
		{[]string{"GPU-1"}, "already held"},
		{[]string{"GPU-9"}, "not in this worker's inventory"},
		{[]string{"GPU-2", "GPU-2"}, "named twice"},
		{[]string{"GPU-0", "GPU-1"}, "already held"},
	} {
		if err := l.hold(whole(tt.devices...)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("hold %v = %v, want %q", tt.devices, err, tt.want)
		}
	}
	// All or none: GPU-0 stayed free after the refused GPU-0+GPU-1.
	got, err := l.acquire(context.Background(), 2, nil)
	if err != nil || !reflect.DeepEqual(got, whole("GPU-0", "GPU-2")) {
		t.Errorf("acquire 2 = %v, %v; want GPU-0 and GPU-2", got, err)
	}
	l.release(whole("GPU-1"))
	if err := l.hold(whole("GPU-1")); err != nil {
		t.Errorf("hold after release: %v", err)
	}
}

func TestServiceRegistry_AdoptDetachKillTargets(t *testing.T) {
	r := newServiceRegistry(30000, 30009)
	r.canBind = func(int) bool { return true }
	if _, err := r.reserve("svc_a", &serviceEntry{}); err != nil { // port 30000
		t.Fatal(err)
	}
	if err := r.adopt("svc_b", &serviceEntry{port: 30000}); err == nil || !strings.Contains(err.Error(), "held by service svc_a") {
		t.Errorf("adopt on a held port = %v", err)
	}
	if err := r.adopt("svc_a", &serviceEntry{port: 31000}); err == nil {
		t.Error("adopt of a registered task id succeeded")
	}
	// Outside the range is fine: the service holds the port already.
	if err := r.adopt("svc_b", &serviceEntry{port: 40000}); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	var stB string
	r.update("svc_b", func(e *serviceEntry) { stB = e.state })
	if stB != model.ServiceStateStarting {
		t.Errorf("adopted state = %q, want starting", stB)
	}
	// Reservations go on as usual (30000 is svc_a's).
	if p, err := r.reserve("svc_c", &serviceEntry{}); err != nil || p != 30001 {
		t.Errorf("reserve = %d, %v; want 30001", p, err)
	}

	// svc_d: launched, its state file not written yet (launch in progress).
	if p, err := r.reserve("svc_d", &serviceEntry{}); err != nil || p != 30002 {
		t.Errorf("reserve = %d, %v; want 30002", p, err)
	}

	open := make(chan struct{})
	r.update("svc_a", func(e *serviceEntry) { e.pid, e.done, e.state, e.stateFile = 101, open, model.ServiceStateReady, true })
	r.update("svc_b", func(e *serviceEntry) {
		e.pid, e.done, e.state, e.stateFile = 102, open, model.ServiceStateStopping, true
	})
	r.update("svc_c", func(e *serviceEntry) {
		e.pid, e.done, e.state, e.stateFile, e.detached = 103, open, model.ServiceStateReady, true, true
	})
	r.update("svc_d", func(e *serviceEntry) { e.pid, e.done = 104, open })
	pids := func(ts []killTarget) []int {
		var out []int
		for _, k := range ts {
			out = append(out, k.pid)
		}
		return out
	}
	if got := pids(r.killTargets(false)); !reflect.DeepEqual(got, []int{101, 102, 104}) {
		t.Errorf("killTargets(false) = %v, want 101, 102, 104 (never the detached 103)", got)
	}
	if got := pids(r.killTargets(true)); !reflect.DeepEqual(got, []int{102, 104}) {
		t.Errorf("killTargets(true) = %v, want the stopping 102 and 104 without a state file", got)
	}
	if got := r.detachedIDs(); !reflect.DeepEqual(got, []string{"svc_c"}) {
		t.Errorf("detachedIDs = %v", got)
	}
	r.removeUnlessDetached("svc_c")
	r.removeUnlessDetached("svc_a")
	if got := r.detachedIDs(); !reflect.DeepEqual(got, []string{"svc_c"}) {
		t.Errorf("detached entry removed: %v", got)
	}
	var stA string
	r.update("svc_a", func(e *serviceEntry) { stA = e.state })
	if stA != "" {
		t.Error("a non-detached entry was kept")
	}
	if (*serviceRegistry)(nil).detachedIDs() != nil || (*serviceRegistry)(nil).killTargets(false) != nil {
		t.Error("nil registry")
	}
}

func TestMergeTaskIDs(t *testing.T) {
	tests := []struct{ a, b, want []string }{
		{nil, nil, nil},
		{[]string{"a"}, nil, []string{"a"}},
		{nil, []string{"b"}, []string{"b"}},
		{[]string{"a", "c"}, []string{"b", "c", "d"}, []string{"a", "b", "c", "d"}},
	}
	for _, tt := range tests {
		if got := mergeTaskIDs(tt.a, tt.b); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("mergeTaskIDs(%v, %v) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}

// A detached service's goroutine has left w.active; the heartbeat still names
// it in running_tasks and reports it in services.
func TestHeartbeat_ServiceModeListsDetached(t *testing.T) {
	hr := newHeartbeatRecorder(t)
	w := &Worker{
		client:        NewClient(hr.srv.URL, nil),
		active:        newActiveTaskSet(),
		serviceMode:   true,
		advertiseHost: "gpu01.example.org",
		services:      newServiceRegistry(20000, 20009),
		logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	w.services.canBind = func(int) bool { return true }
	w.active.add("svc_live", func() {})
	for _, id := range []string{"svc_kept", "svc_live"} {
		if _, err := w.services.reserve(id, &serviceEntry{scheme: "http"}); err != nil {
			t.Fatal(err)
		}
	}
	w.services.update("svc_kept", func(e *serviceEntry) { e.detached = true; e.state = model.ServiceStateReady })
	if _, err := w.sendHeartbeat(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	var body struct {
		RunningTasks []string              `json:"running_tasks"`
		Services     []model.ServiceReport `json:"services"`
	}
	if err := json.Unmarshal([]byte(hr.last()), &body); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(body.RunningTasks, []string{"svc_kept", "svc_live"}) {
		t.Errorf("running_tasks = %v, want svc_kept and svc_live", body.RunningTasks)
	}
	if len(body.Services) != 2 || body.Services[0].TaskID != "svc_kept" || body.Services[0].State != model.ServiceStateReady {
		t.Errorf("services = %+v", body.Services)
	}
}

// --keep-services needs the work directory alone: the owner lock and no
// sharer.
func TestCheckSoleWorkDirUser(t *testing.T) {
	newW := func(dir string) *Worker {
		return &Worker{workDir: dir, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	}
	t.Run("alone", func(t *testing.T) {
		w := newW(t.TempDir())
		w.lockWorkDir()
		t.Cleanup(func() { _ = w.wdLock.close() })
		if err := w.checkSoleWorkDirUser(); err != nil {
			t.Errorf("alone: %v", err)
		}
		// The check releases the sweep lock: a later worker can still start.
		other := newW(w.workDir)
		other.lockWorkDir()
		if other.wdLock == nil || other.wdLock.sharer == nil {
			t.Error("a second worker could not take the sharer lock after the check")
		} else {
			_ = other.wdLock.close()
		}
	})
	t.Run("another owner", func(t *testing.T) {
		dir := t.TempDir()
		owner := newW(dir)
		owner.lockWorkDir()
		t.Cleanup(func() { _ = owner.wdLock.close() })
		w := newW(dir)
		w.lockWorkDir()
		t.Cleanup(func() { _ = w.wdLock.close() })
		if err := w.checkSoleWorkDirUser(); err == nil || !strings.Contains(err.Error(), "another worker process holds the work directory") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("a sharer", func(t *testing.T) {
		dir := t.TempDir()
		w := newW(dir)
		w.lockWorkDir()
		t.Cleanup(func() { _ = w.wdLock.close() })
		sharer := newW(dir)
		sharer.lockWorkDir()
		t.Cleanup(func() { _ = sharer.wdLock.close() })
		if err := w.checkSoleWorkDirUser(); err == nil || !strings.Contains(err.Error(), "shares the work directory") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("no lock", func(t *testing.T) {
		if err := newW(t.TempDir()).checkSoleWorkDirUser(); err == nil || !strings.Contains(err.Error(), "could not be locked") {
			t.Errorf("err = %v", err)
		}
	})
}

// A state file of a service with 64 GPUs (real UUID lengths), a long task dir
// and an image digest is written and read back: more than the old 4 KiB cap.
func TestServiceState_64GPUsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	launched := time.Date(2026, 12, 1, 2, 3, 4, 0, time.UTC)
	st := serviceState{
		TaskID: "svc_big", PID: 4243, PGID: 4243, StartTime: 8, Port: 20001, LaunchedAt: launched,
		HostID: "h1", BootID: "b1", WorkerPID: 99, WorkerStartTime: 3,
		TaskDir: "/" + strings.Repeat("d", 1000), ImageSHA256: strings.Repeat("a", 64), Scheme: "https", StopGraceSeconds: 600,
	}
	for i := 0; i < 64; i++ {
		uuid := fmt.Sprintf("GPU-%08x-1111-2222-3333-%012x", i, i)
		st.GPUDevices = append(st.GPUDevices, uuid)
		st.GPUs = append(st.GPUs, model.ServiceGPU{UUID: uuid, Index: i})
	}
	if err := writeServiceState(dir, st); err != nil {
		t.Fatalf("write: %v", err)
	}
	fi, err := os.Stat(serviceStatePath(dir, "svc_big"))
	if err != nil || fi.Size() <= 4096 {
		t.Fatalf("state file: %v, %v; want more than 4096 bytes for this test to mean anything", fi, err)
	}
	got, err := readServiceState(serviceStatePath(dir, "svc_big"))
	if err != nil || !got.LaunchedAt.Equal(launched) {
		t.Fatalf("read = %+v, %v", got, err)
	}
	got.LaunchedAt = st.LaunchedAt
	if !reflect.DeepEqual(got, st) {
		t.Errorf("round trip differs:\ngot  %+v\nwant %+v", got, st)
	}
	if !sameServiceGPUs(got.GPUDevices, got.GPUs) {
		t.Error("the 64 devices and GPUs do not match")
	}
}

func TestSameServiceGPUs(t *testing.T) {
	gpus := []model.ServiceGPU{{UUID: "GPU-a", Index: 0}, {UUID: "GPU-b", Index: 1}}
	tests := []struct {
		name    string
		devices []string
		gpus    []model.ServiceGPU
		want    bool
	}{
		{"none", nil, nil, true},
		{"same", []string{"GPU-a", "GPU-b"}, gpus, true},
		{"other order", []string{"GPU-b", "GPU-a"}, gpus, true},
		{"index ids without UUIDs", []string{"0"}, []model.ServiceGPU{{Index: 0}}, true},
		{"one missing", []string{"GPU-a"}, gpus, false},
		{"other device", []string{"GPU-a", "GPU-c"}, gpus, false},
		{"devices without GPUs", []string{"GPU-a"}, nil, false},
		{"twice", []string{"GPU-a", "GPU-a"}, gpus, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sameServiceGPUs(tt.devices, tt.gpus); got != tt.want {
				t.Errorf("sameServiceGPUs = %v, want %v", got, tt.want)
			}
		})
	}
}

// An adopted process is gone only on proof: no /proc entry, another start
// time, a zombie or dead process. Any other read error counts as alive, with
// one WARN per handle; a signal needs a verified process.
func TestAdoptedHandle_Alive(t *testing.T) {
	const pid, start = 4242, 777
	statErr := func(errno error) error { return &fs.PathError{Op: "read", Path: "/proc/4242/stat", Err: errno} }
	tests := []struct {
		name     string
		stat     procStat
		err      error
		want     bool
		wantWarn bool
	}{
		{"running", procStat{state: "S", pgrp: pid, startTime: start}, nil, true, false},
		{"no such process (ENOENT)", procStat{}, statErr(syscall.ENOENT), false, false},
		{"ended during the read (ESRCH)", procStat{}, statErr(syscall.ESRCH), false, false},
		{"pid reused: other start time", procStat{state: "S", pgrp: pid, startTime: start + 1}, nil, false, false},
		{"zombie", procStat{state: "Z", pgrp: pid, startTime: start}, nil, false, false},
		{"dead", procStat{state: "X", pgrp: pid, startTime: start}, nil, false, false},
		{"permission denied", procStat{}, statErr(syscall.EACCES), true, true},
		{"unparsable entry", procStat{}, errors.New("proc stat: no ')' after the command name"), true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := &syncBuffer{}
			h := &adoptedHandle{
				pid:       pid,
				startTime: start,
				stat:      func(int) (procStat, error) { return tt.stat, tt.err },
				logger:    slog.New(slog.NewTextHandler(logs, nil)),
			}
			for i := 0; i < 3; i++ {
				if got := h.alive(); got != tt.want {
					t.Fatalf("alive (call %d) = %v, want %v", i+1, got, tt.want)
				}
			}
			if got, want := h.verified(), tt.name == "running"; got != want {
				t.Errorf("verified = %v, want %v", got, want)
			}
			warns := strings.Count(logs.String(), "level=WARN")
			if want := map[bool]int{true: 1, false: 0}[tt.wantWarn]; warns != want {
				t.Errorf("%d WARN lines after 3 checks, want %d:\n%s", warns, want, logs.String())
			}
		})
	}
}

// A tracker that starts with the ready time of a service taken up after a
// restart is ready at once, and turns unhealthy after failure_threshold
// failed checks, without a good one first.
func TestHealthTracker_ReadyBeforeTurnsUnhealthy(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := at.Add(time.Hour)
	// Recorded ready, or no recorded state (an older worker's file): ready.
	for _, last := range []string{model.ServiceStateReady, ""} {
		tr := newHealthTracker(2)
		tr.resumeReady(at, last)
		if tr.state != model.ServiceStateReady || !tr.everReady() {
			t.Errorf("resumed tracker (last %q): %s (ever ready %v), want ready", last, tr.state, tr.everReady())
		}
	}
	// Recorded unhealthy: unhealthy, still after a failed check, ready
	// after one good check.
	un := newHealthTracker(2)
	un.resumeReady(at, model.ServiceStateUnhealthy)
	if un.state != model.ServiceStateUnhealthy {
		t.Errorf("resumed unhealthy tracker: %s", un.state)
	}
	if s, changed := un.observe(false, now); s != model.ServiceStateUnhealthy || changed {
		t.Errorf("unhealthy after a failed check: %s (changed %v)", s, changed)
	}
	if s, changed := un.observe(true, now); s != model.ServiceStateReady || !changed || !un.readyAt.Equal(at) {
		t.Errorf("unhealthy after a good check: %s (changed %v) ready_at %v", s, changed, un.readyAt)
	}

	tr := newHealthTracker(2)
	tr.resumeReady(at, model.ServiceStateReady)
	if s, changed := tr.observe(false, now); s != model.ServiceStateReady || changed {
		t.Errorf("after 1 failed check: %s (changed %v), want still ready", s, changed)
	}
	if s, changed := tr.observe(false, now); s != model.ServiceStateUnhealthy || !changed {
		t.Errorf("after 2 failed checks: %s (changed %v), want unhealthy", s, changed)
	}
	if s, changed := tr.observe(true, now); s != model.ServiceStateReady || !changed || !tr.readyAt.Equal(at) {
		t.Errorf("after a good check: %s ready_at %v, want ready and the earlier ready_at", s, tr.readyAt)
	}
	// Without a ready time the old rule: starting until the first good check.
	fresh := newHealthTracker(2)
	for i := 0; i < 5; i++ {
		if s, _ := fresh.observe(false, now); s != model.ServiceStateStarting {
			t.Fatalf("never ready, check %d: %s, want starting", i+1, s)
		}
	}
}

func TestAdoptedHealthState(t *testing.T) {
	tests := []struct{ recorded, want string }{
		{model.ServiceStateReady, model.ServiceStateReady},
		{model.ServiceStateUnhealthy, model.ServiceStateUnhealthy},
		{"", model.ServiceStateReady},
	}
	for _, tt := range tests {
		t.Run("recorded "+tt.recorded, func(t *testing.T) {
			if got := adoptedHealthState(tt.recorded); got != tt.want {
				t.Errorf("adoptedHealthState(%q) = %q, want %q", tt.recorded, got, tt.want)
			}
		})
	}
}

// persistServiceHealth rewrites the state file on every change, keeping the
// first ready time; a failed write is logged and changes nothing else.
func TestPersistServiceHealth_Sequence(t *testing.T) {
	logs := &syncBuffer{}
	w := &Worker{svcStateDir: t.TempDir(), logger: slog.New(slog.NewTextHandler(logs, nil))}
	ready := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	st := serviceState{TaskID: "svc_seq", PID: 7, PGID: 7, StartTime: 42, Port: 20000, LaunchedAt: ready.Add(-time.Minute),
		WorkerPID: 8, WorkerStartTime: 43}
	for i, state := range []string{model.ServiceStateReady, model.ServiceStateUnhealthy, model.ServiceStateReady} {
		w.persistServiceHealth(&st, state, ready)
		got, err := readServiceState(serviceStatePath(w.svcStateDir, "svc_seq"))
		if err != nil || got.HealthState != state || got.ReadyAt == nil || !got.ReadyAt.Equal(ready) || got.PID != 7 {
			t.Errorf("write %d (%s): file = %+v, %v", i+1, state, got, err)
		}
	}
	w.svcStateDir = filepath.Join(w.svcStateDir, "missing")
	w.persistServiceHealth(&st, model.ServiceStateUnhealthy, ready)
	if !strings.Contains(logs.String(), "service state file not updated") {
		t.Errorf("no WARN for a failed write:\n%s", logs.String())
	}
}

func TestRetryableRequestError(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{errors.New("connection refused"), true},
		{&StatusError{StatusCode: http.StatusInternalServerError}, true},
		{&StatusError{StatusCode: http.StatusBadGateway}, true},
		{&StatusError{StatusCode: http.StatusTooManyRequests}, true},
		{&StatusError{StatusCode: http.StatusRequestTimeout}, true},
		{fmt.Errorf("assigned services: %w", &StatusError{StatusCode: http.StatusServiceUnavailable}), true},
		{&StatusError{StatusCode: http.StatusConflict}, false},
		{&StatusError{StatusCode: http.StatusForbidden}, false},
		{&StatusError{StatusCode: http.StatusNotFound}, false},
	}
	for _, tt := range tests {
		if got := retryableRequestError(tt.err); got != tt.want {
			t.Errorf("retryableRequestError(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

// fakeServiceHandle is a toolexec.ServiceHandle without a process: done
// closed means it has exited; Stop closes done.
type fakeServiceHandle struct {
	done     chan struct{}
	code     int
	stopOnce sync.Once
	stops    atomic.Int32
}

func (f *fakeServiceHandle) PID() int              { return 4242 }
func (f *fakeServiceHandle) Done() <-chan struct{} { return f.done }
func (f *fakeServiceHandle) ExitCode() int         { return f.code }
func (f *fakeServiceHandle) Err() error            { return nil }
func (f *fakeServiceHandle) StderrLog() *os.File   { return nil }
func (f *fakeServiceHandle) Close() error          { return nil }
func (f *fakeServiceHandle) Stop() bool {
	f.stops.Add(1)
	f.stopOnce.Do(func() {
		if !isClosed(f.done) {
			close(f.done)
		}
	})
	return false
}

// superviseTestWorker is a service-mode worker that keeps its services (an
// incarnation as from a resumable registration) reporting to fs, for calling
// superviseService directly.
func superviseTestWorker(fs *fakeServer) *Worker {
	w := &Worker{
		client:       NewClient(fs.srv.URL, nil),
		active:       newActiveTaskSet(),
		serviceMode:  true,
		keepServices: true,
		services:     newServiceRegistry(20000, 20063),
		logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	w.client.incarnation = "inc-secret-unit"
	w.services.canBind = func(int) bool { return true }
	return w
}

// superviseTestSpec is a validated service spec whose timers do not fire
// during a test.
func superviseTestSpec() model.ServiceSpec {
	spec := model.ServiceSpec{
		PortInput:        "port",
		Health:           model.ServiceHealth{Path: "/health", StartTimeoutSeconds: 3600, IntervalSeconds: 300, FailureThreshold: 2},
		StopGraceSeconds: 1,
	}
	spec.ApplyDefaults()
	return spec
}

// When the process has exited and the worker shuts down at the same time,
// the exit is reported (FAILED with its exit code), the service is never
// detached: select picks either ready case, so every run must end the same.
func TestSuperviseService_ExitAtShutdownNotDetached(t *testing.T) {
	fs := newFakeServer(t, regRespCharging)
	w := superviseTestWorker(fs)
	if !w.keepsServices() {
		t.Fatal("the test worker does not keep its services")
	}
	spec := superviseTestSpec()
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("svc_exit%d", i)
		if _, err := w.services.reserve(id, &serviceEntry{stateFile: true}); err != nil {
			t.Fatal(err)
		}
		w.active.add(id, func() {})
		h := &fakeServiceHandle{done: make(chan struct{}), code: 3}
		close(h.done)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := w.superviseService(ctx, &model.Task{ID: id}, spec, 20000+i, h, nil, superviseOpts{canDetach: true})
		if errors.Is(err, errServiceAbandoned) {
			t.Fatalf("run %d: an exited service was detached", i)
		}
		res, ok := fs.result(id)
		if !ok || res.State != model.TaskStateFailed || res.ExitCode == nil || *res.ExitCode != 3 {
			t.Fatalf("run %d: result %v %+v, want FAILED with exit code 3", i, ok, res)
		}
		w.services.remove(id)
		w.active.remove(id)
	}
	if ids := w.services.detachedIDs(); len(ids) != 0 {
		t.Errorf("detached: %v", ids)
	}
}

// A stop request that has arrived when the worker shuts down is carried out
// (stopped, SKIPPED), not detached.
func TestSuperviseService_StopRequestAtShutdownCarriedOut(t *testing.T) {
	fs := newFakeServer(t, regRespCharging)
	w := superviseTestWorker(fs)
	const id = "svc_stopreq"
	if _, err := w.services.reserve(id, &serviceEntry{stateFile: true}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.active.add(id, cancel)
	if !w.active.cancel(id) { // the server's cancel_tasks; cancels ctx
		t.Fatal("cancel")
	}
	h := &fakeServiceHandle{done: make(chan struct{})}
	err := w.superviseService(ctx, &model.Task{ID: id}, superviseTestSpec(), 20000, h, nil, superviseOpts{canDetach: true})
	if errors.Is(err, errServiceAbandoned) {
		t.Fatal("a service the server asked to stop was detached")
	}
	if h.stops.Load() != 1 {
		t.Errorf("Stop called %d times, want 1", h.stops.Load())
	}
	if res, ok := fs.result(id); !ok || res.State != model.TaskStateSkipped {
		t.Errorf("result %v %+v, want SKIPPED", ok, res)
	}
	if ids := w.services.detachedIDs(); len(ids) != 0 {
		t.Errorf("detached: %v", ids)
	}
}

// sharedState is a state file's GPU part: device on GPU-<i> with budget mb
// (0: none, as written before GPU sharing).
func sharedState(i int, mb int64) serviceState {
	id := fmt.Sprintf("GPU-%d", i)
	return serviceState{GPUDevices: []string{id}, GPUs: []model.ServiceGPU{{UUID: id, Index: i, MemBudgetMB: mb}}}
}

// Two services that shared one device before a restart are both held again,
// whatever --gpu-share says now (the ledger always holds shares).
func TestAdopt_SharedServicesSameDevice(t *testing.T) {
	l := newGPULedger(fakeGPUs(2)) // 1000 MiB each
	a, b := sharedState(0, 600), sharedState(0, 400)
	ca, cb := serviceStateClaims(a), serviceStateClaims(b)
	if !reflect.DeepEqual(ca, []gpuClaim{{Device: "GPU-0", MemMB: 600}}) {
		t.Fatalf("claims of a = %+v", ca)
	}
	if err := l.hold(ca); err != nil {
		t.Fatalf("hold a: %v", err)
	}
	if err := l.hold(cb); err != nil {
		t.Fatalf("hold b on the same device: %v", err)
	}
	if err := l.hold(serviceStateClaims(sharedState(0, 1))); err == nil {
		t.Error("a third share above the device total was held")
	}
	if err := l.hold(whole("GPU-0")); err == nil {
		t.Error("a whole claim on the shared device was held")
	}
}

func TestAdopt_AssignmentMismatchRefused(t *testing.T) {
	claims := serviceStateClaims(sharedState(1, 400))
	tests := []struct {
		name string
		asg  []model.GPUAssignment
		want bool
	}{
		{"same device and memory", []model.GPUAssignment{{UUID: "GPU-1", MemMB: 400}}, true},
		{"other device", []model.GPUAssignment{{UUID: "GPU-0", MemMB: 400}}, false},
		{"other memory", []model.GPUAssignment{{UUID: "GPU-1", MemMB: 500}}, false},
		{"whole instead of a share", []model.GPUAssignment{{UUID: "GPU-1"}}, false},
		{"one device more", []model.GPUAssignment{{UUID: "GPU-1", MemMB: 400}, {UUID: "GPU-0", MemMB: 400}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sameGPUClaims(claims, tt.asg); got != tt.want {
				t.Errorf("sameGPUClaims = %v, want %v", got, tt.want)
			}
		})
	}
}

// A state file written before GPU sharing (no memory budget) is taken up
// with whole devices, as before: a second service on the device is refused.
func TestAdopt_PreUpgradeStateFileExclusive(t *testing.T) {
	l := newGPULedger(fakeGPUs(2))
	c := serviceStateClaims(sharedState(0, 0))
	if !reflect.DeepEqual(c, whole("GPU-0")) {
		t.Fatalf("claims = %+v, want GPU-0 whole", c)
	}
	if err := l.hold(c); err != nil {
		t.Fatal(err)
	}
	if err := l.hold(serviceStateClaims(sharedState(0, 0))); err == nil || !strings.Contains(err.Error(), "already held") {
		t.Errorf("second pre-upgrade service on GPU-0 = %v, want already held", err)
	}
	if err := l.hold(serviceStateClaims(sharedState(0, 100))); err == nil || !strings.Contains(err.Error(), "held whole") {
		t.Errorf("share on GPU-0 held whole = %v, want held whole", err)
	}
}
