package worker

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// gpuRecordingRuntime is a blockingRuntime that records the GPU configuration
// each task reached the runtime layer with.
type gpuRecordingRuntime struct {
	*blockingRuntime
	mu   sync.Mutex
	gpus map[string]GPUConfig
}

func newGPURecordingRuntime() *gpuRecordingRuntime {
	return &gpuRecordingRuntime{blockingRuntime: newBlockingRuntime(), gpus: map[string]GPUConfig{}}
}

func (r *gpuRecordingRuntime) Run(ctx context.Context, spec RunSpec) (RunResult, error) {
	r.mu.Lock()
	r.gpus[filepath.Base(spec.WorkDir)] = spec.GPU
	r.mu.Unlock()
	return r.blockingRuntime.Run(ctx, spec)
}

func (r *gpuRecordingRuntime) gpuOf(id string) (GPUConfig, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.gpus[id]
	return g, ok
}

// gpuLoopTask is a charged legacy task needing gpus GPUs, with the GPU charge
// chargedGPUs (nil = a server that does not count GPUs).
func gpuLoopTask(id string, gpus int, chargedGPUs *int) *model.Task {
	task := loopTask(id, true)
	task.RuntimeHints = &model.RuntimeHints{RequiresGPU: gpus > 0, GPUs: gpus}
	task.ChargedGPUs = chargedGPUs
	return task
}

// newGPULoopWorker is a --gpu loop test worker with a fake inventory of
// devices GPUs; above one slot it assigns devices per task. The inventory is
// given to the ledger only (gpuInventory stays nil), so the usage sampler
// started by Run never runs nvidia-smi.
func newGPULoopWorker(t *testing.T, url string, rt Runtime, concurrency, devices int, logs io.Writer) *Worker {
	t.Helper()
	w := newLoopTestWorker(t, url, rt, concurrency, logs)
	w.gpu = GPUWorkerConfig{Enabled: true}
	if concurrency > 1 {
		w.gpuLedger = newGPULedger(fakeGPUs(devices))
	}
	return w
}

// shortGPUWait sets gpuAcquireWait for one test. Call it before startWorker
// so the restore runs after the worker stopped.
func shortGPUWait(t *testing.T, d time.Duration) {
	t.Helper()
	orig := gpuAcquireWait
	gpuAcquireWait = d
	t.Cleanup(func() { gpuAcquireWait = orig })
}

func TestTaskLoop_GPUWorkerGivesEachTaskItsOwnDevices(t *testing.T) {
	fs := newFakeServer(t, regRespCharging,
		gpuLoopTask("g1", 1, loopPtr(1)), gpuLoopTask("g2", 1, loopPtr(1)), gpuLoopTask("cpu", 0, loopPtr(0)))
	rt := newGPURecordingRuntime()
	w := newGPULoopWorker(t, fs.srv.URL, rt, 3, 2, nil)
	run := startWorker(t, w)

	waitFor(t, "3 tasks running", func() bool { return rt.runningCount() == 3 })
	g1, _ := rt.gpuOf("g1")
	g2, _ := rt.gpuOf("g2")
	cpu, _ := rt.gpuOf("cpu")
	for name, g := range map[string]GPUConfig{"g1": g1, "g2": g2} {
		if len(g.Devices) != 1 || !g.HasAccess() || g.AccessDenied {
			t.Errorf("%s GPU config = %+v, want exactly one assigned device", name, g)
		}
	}
	if len(g1.Devices) == 1 && len(g2.Devices) == 1 && g1.Devices[0] == g2.Devices[0] {
		t.Errorf("g1 and g2 share device %s", g1.Devices[0])
	}
	if !cpu.AccessDenied || len(cpu.Devices) != 0 || cpu.HasAccess() {
		t.Errorf("cpu GPU config = %+v, want GPU access denied", cpu)
	}

	for _, id := range []string{"g1", "g2", "cpu"} {
		rt.release(id)
		waitFor(t, id+" reported", func() bool { _, ok := fs.result(id); return ok })
		if res, _ := fs.result(id); res.State != model.TaskStateSuccess {
			t.Errorf("%s reported %q, want SUCCESS", id, res.State)
		}
	}
	waitFor(t, "task goroutines done", func() bool { return len(w.active.ids()) == 0 })
	if err := run.stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// Every device was released.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if got, err := w.gpuLedger.acquire(ctx, 2, nil); err != nil || len(got) != 2 {
		t.Errorf("acquire(2) after all tasks ended = (%v, %v), want both devices free", got, err)
	}
}

func TestTaskLoop_GPUWaitTimeoutFailsTask(t *testing.T) {
	shortGPUWait(t, 50*time.Millisecond)
	// The server charged g2 although g1 still holds the only device (its
	// charge was released early): g2 waits, then fails.
	fs := newFakeServer(t, regRespCharging, gpuLoopTask("g1", 1, loopPtr(1)), gpuLoopTask("g2", 1, loopPtr(1)))
	rt := newGPURecordingRuntime()
	logs := &syncBuffer{}
	w := newGPULoopWorker(t, fs.srv.URL, rt, 2, 1, logs)
	run := startWorker(t, w)

	waitFor(t, "g1 running", func() bool { return rt.isRunning("g1") })
	waitFor(t, "g2 reported", func() bool { _, ok := fs.result("g2"); return ok })
	res, _ := fs.result("g2")
	if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "free GPU devices after waiting") {
		t.Errorf("g2 result = %s %q, want FAILED with the wait error", res.State, res.Stderr)
	}
	if _, ran := rt.gpuOf("g2"); ran {
		t.Error("g2 reached the runtime without devices")
	}
	if n := strings.Count(logs.String(), "waiting for GPU devices"); n != 1 {
		t.Errorf("wait WARN logged %d times, want once:\n%s", n, logs.String())
	}
	rt.release("g1")
	waitFor(t, "g1 reported", func() bool { _, ok := fs.result("g1"); return ok })
	_ = run.stop()
}

func TestTaskLoop_GPUWaitCancelledByServerIsSkipped(t *testing.T) {
	shortGPUWait(t, 10*time.Second)
	fs := newFakeServer(t, regRespCharging, gpuLoopTask("g1", 1, loopPtr(1)), gpuLoopTask("g2", 1, loopPtr(1)))
	rt := newGPURecordingRuntime()
	logs := &syncBuffer{}
	w := newGPULoopWorker(t, fs.srv.URL, rt, 2, 1, logs)
	run := startWorker(t, w)

	waitFor(t, "g1 running", func() bool { return rt.isRunning("g1") })
	waitFor(t, "g2 waiting", func() bool { return strings.Contains(logs.String(), "waiting for GPU devices") })
	if !w.active.cancel("g2") {
		t.Fatal("g2 not active")
	}
	waitFor(t, "g2 reported", func() bool { _, ok := fs.result("g2"); return ok })
	if res, _ := fs.result("g2"); res.State != model.TaskStateSkipped {
		t.Errorf("g2 reported %s, want SKIPPED", res.State)
	}
	rt.release("g1")
	waitFor(t, "g1 reported", func() bool { _, ok := fs.result("g1"); return ok })
	_ = run.stop()
}

func TestTaskLoop_GPUCountAboveDevicesFails(t *testing.T) {
	shortGPUWait(t, 10*time.Second)
	fs := newFakeServer(t, regRespCharging, gpuLoopTask("big", 2, loopPtr(2)))
	rt := newGPURecordingRuntime()
	w := newGPULoopWorker(t, fs.srv.URL, rt, 2, 1, nil)
	run := startWorker(t, w)

	waitFor(t, "big reported", func() bool { _, ok := fs.result("big"); return ok })
	res, _ := fs.result("big")
	if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "needs 2 GPUs but this worker has 1") {
		t.Errorf("big result = %s %q, want FAILED naming the counts", res.State, res.Stderr)
	}
	_ = run.stop()
}

// A task without a GPU charge (server that does not count GPUs) drops the
// worker to one task at a time, and tasks keep getting devices from the
// ledger, never every GPU.
func TestTaskLoop_GPUNilChargeDropsToOneTaskAndKeepsLedger(t *testing.T) {
	fs := newFakeServer(t, regRespCharging, gpuLoopTask("g1", 1, nil), gpuLoopTask("cpu", 0, nil))
	rt := newGPURecordingRuntime()
	logs := &syncBuffer{}
	w := newGPULoopWorker(t, fs.srv.URL, rt, 2, 2, logs)
	run := startWorker(t, w)

	waitFor(t, "g1 running", func() bool { return rt.isRunning("g1") })
	if l := w.slotLimit(); l != 1 {
		t.Errorf("slotLimit = %d after a checkout without a GPU charge, want 1", l)
	}
	if !strings.Contains(logs.String(), "carries no GPU charge") {
		t.Errorf("missing WARN:\n%s", logs.String())
	}
	g1, _ := rt.gpuOf("g1")
	if len(g1.Devices) != 1 || g1.DeviceID != "" {
		t.Errorf("g1 GPU config = %+v, want one assigned device (from the requested count)", g1)
	}
	settle()
	if n := fs.checkouts(); n != 1 {
		t.Errorf("checkouts = %d while g1 runs at one slot, want 1", n)
	}
	rt.release("g1")
	waitFor(t, "cpu running", func() bool { return rt.isRunning("cpu") })
	if cpu, _ := rt.gpuOf("cpu"); !cpu.AccessDenied {
		t.Errorf("cpu GPU config = %+v, want GPU access denied (ledger kept)", cpu)
	}
	rt.release("cpu")
	waitFor(t, "cpu reported", func() bool { _, ok := fs.result("cpu"); return ok })
	_ = run.stop()
}

// At one slot every task gets the worker's static GPU config, as before.
func TestTaskLoop_GPUConcurrencyOneKeepsLegacyConfig(t *testing.T) {
	fs := newFakeServer(t, regRespCharging, gpuLoopTask("cpu", 0, loopPtr(0)), gpuLoopTask("g2", 2, loopPtr(2)))
	rt := newGPURecordingRuntime()
	w := newGPULoopWorker(t, fs.srv.URL, rt, 1, 0, nil)
	w.gpu.DeviceID = "0,1"
	run := startWorker(t, w)

	want := GPUConfig{Enabled: true, DeviceID: "0,1"}
	for _, id := range []string{"cpu", "g2"} {
		waitFor(t, id+" running", func() bool { return rt.isRunning(id) })
		g, _ := rt.gpuOf(id)
		if !g.Enabled || g.DeviceID != want.DeviceID || len(g.Devices) != 0 || g.AccessDenied {
			t.Errorf("%s GPU config = %+v, want %+v", id, g, want)
		}
		rt.release(id)
		waitFor(t, id+" reported", func() bool { _, ok := fs.result(id); return ok })
	}
	_ = run.stop()
}

func TestValidateGPUConcurrency(t *testing.T) {
	tests := []struct {
		name    string
		slots   int
		gpu     bool
		inv     []model.GPUInfo
		wantErr bool
	}{
		{"several slots, GPU, no inventory", 2, true, nil, true},
		{"several slots, GPU, empty inventory", 2, true, []model.GPUInfo{}, true},
		{"several slots, GPU, inventory", 2, true, fakeGPUs(2), false},
		{"one slot, GPU, no inventory", 1, true, nil, false},
		{"several slots, no GPU", 4, false, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateGPUConcurrency(tt.slots, tt.gpu, tt.inv)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "per-task GPU assignment needs the GPU inventory (nvidia-smi)") {
				t.Errorf("err = %v, want the inventory message", err)
			}
		})
	}
}

func TestTaskGPUCount(t *testing.T) {
	tests := []struct {
		name string
		task *model.Task
		want int
	}{
		{"charge wins over the request", &model.Task{ChargedGPUs: loopPtr(1), RuntimeHints: &model.RuntimeHints{RequiresGPU: true, GPUs: 2}}, 1},
		{"zero charge", &model.Task{ChargedGPUs: loopPtr(0), RuntimeHints: &model.RuntimeHints{RequiresGPU: true}}, 0},
		{"no charge: requested count", &model.Task{RuntimeHints: &model.RuntimeHints{RequiresGPU: true, GPUs: 3}}, 3},
		{"no charge: boolean only", &model.Task{RuntimeHints: &model.RuntimeHints{RequiresGPU: true}}, 1},
		{"no charge, no hints", &model.Task{}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := taskGPUCount(tt.task); got != tt.want {
				t.Errorf("taskGPUCount = %d, want %d", got, tt.want)
			}
		})
	}
}

// shareTestWorker is a worker with a ledger over two 98304 MiB devices
// (GPU-a, GPU-b) whose --gpu-share was confirmed when share is true.
func shareTestWorker(share bool) *Worker {
	inv := []model.GPUInfo{{Index: 0, UUID: "GPU-a", MemTotalMB: 98304}, {Index: 1, UUID: "GPU-b", MemTotalMB: 98304}}
	w := &Worker{
		gpu:          GPUWorkerConfig{Enabled: true},
		gpuInventory: inv,
		gpuLedger:    newGPULedger(inv),
		gpuShareFlag: share,
		logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	w.gpuShare.Store(share)
	return w
}

// shareTask is a service task charged k GPUs declaring mem MiB per GPU, with
// the server's assignment asg.
func shareTask(id string, k int, mem int64, asg ...model.GPUAssignment) *model.Task {
	return &model.Task{
		ID:            id,
		IsService:     true,
		ChargedGPUs:   loopPtr(k),
		GPUAssignment: asg,
		RuntimeHints:  &model.RuntimeHints{RequiresGPU: k > 0, GPUs: k, GPUMemoryMB: mem, Service: &model.ServiceSpec{PortInput: "port"}},
	}
}

func TestTaskGPU_FollowsAssignment(t *testing.T) {
	w := shareTestWorker(true)
	ctx := context.Background()
	// Two shares on GPU-b (not the first device: the server's choice wins).
	h1, h2 := &gpuHold{}, &gpuHold{}
	g1, err := w.taskGPU(ctx, shareTask("s1", 1, 40960, model.GPUAssignment{UUID: "GPU-b", MemMB: 40960}), h1)
	if err != nil {
		t.Fatalf("s1: %v", err)
	}
	g2, err := w.taskGPU(ctx, shareTask("s2", 1, 40960, model.GPUAssignment{UUID: "GPU-b", MemMB: 40960}), h2)
	if err != nil {
		t.Fatalf("s2: %v", err)
	}
	for name, g := range map[string]GPUConfig{"s1": g1, "s2": g2} {
		if !g.Enabled || len(g.Devices) != 1 || g.Devices[0] != "GPU-b" {
			t.Errorf("%s GPU config = %+v, want GPU-b", name, g)
		}
	}
	if h1.memMB() != 40960 || !reflect.DeepEqual(h1.claims, []gpuClaim{{Device: "GPU-b", MemMB: 40960}}) {
		t.Errorf("s1 hold = %+v", h1.claims)
	}
	// A whole-GPU assignment of the other device.
	h3 := &gpuHold{}
	g3, err := w.taskGPU(ctx, shareTask("s3", 1, 0, model.GPUAssignment{UUID: "GPU-a"}), h3)
	if err != nil || len(g3.Devices) != 1 || g3.Devices[0] != "GPU-a" || h3.memMB() != 0 {
		t.Fatalf("whole assignment = (%+v, %v), hold %+v", g3, err, h3.claims)
	}
	// Released shares make room exactly as large as they were.
	w.releaseTaskGPUs("s1", h1)
	w.releaseTaskGPUs("s2", h2)
	if err := w.gpuLedger.hold(whole("GPU-b")); err != nil {
		t.Errorf("GPU-b after both shares ended: %v", err)
	}
}

func TestTaskGPU_RefusesGPUMemoryWithoutAssignment(t *testing.T) {
	w := shareTestWorker(true)
	_, err := w.taskGPU(context.Background(), shareTask("s1", 1, 1024), &gpuHold{})
	if err == nil || !strings.Contains(err.Error(), "the server assigned no GPU devices") {
		t.Errorf("err = %v, want the missing-assignment refusal", err)
	}
}

func TestTaskGPU_RefusesGPUMemoryWithoutShareFlag(t *testing.T) {
	w := shareTestWorker(false)
	_, err := w.taskGPU(context.Background(), shareTask("s1", 1, 1024, model.GPUAssignment{UUID: "GPU-a", MemMB: 1024}), &gpuHold{})
	if err == nil || !strings.Contains(err.Error(), "declares gpu_memory (1024 MiB per GPU) but this worker does not share GPUs") {
		t.Errorf("err = %v, want the no-share refusal", err)
	}
	if err := w.gpuLedger.hold(whole("GPU-a")); err != nil {
		t.Errorf("GPU-a held after the refusal: %v", err)
	}
}

func TestTaskGPU_RefusesAssignmentCountMismatch(t *testing.T) {
	tests := []struct {
		name string
		task *model.Task
		want string
	}{
		{"fewer devices than charged", shareTask("s", 2, 1024, model.GPUAssignment{UUID: "GPU-a", MemMB: 1024}),
			"the server assigned 1 GPU devices for a task charged 2"},
		{"more devices than charged", shareTask("s", 1, 0, model.GPUAssignment{UUID: "GPU-a"}, model.GPUAssignment{UUID: "GPU-b"}),
			"the server assigned 2 GPU devices for a task charged 1"},
		{"memory differs from gpu_memory", shareTask("s", 1, 1024, model.GPUAssignment{UUID: "GPU-a", MemMB: 2048}),
			"the assignment's memory does not match the task's gpu_memory"},
		{"share without gpu_memory", shareTask("s", 1, 0, model.GPUAssignment{UUID: "GPU-a", MemMB: 2048}),
			"assigned a GPU share"},
		{"empty uuid", shareTask("s", 1, 1024, model.GPUAssignment{MemMB: 1024}), "names no device"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := shareTestWorker(true)
			_, err := w.taskGPU(context.Background(), tt.task, &gpuHold{})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestTaskGPU_RefusesUnknownDevice(t *testing.T) {
	tests := []struct {
		name string
		asg  []model.GPUAssignment
		want string
	}{
		{"unknown", []model.GPUAssignment{{UUID: "GPU-z", MemMB: 1024}}, "GPU device GPU-z is not in this worker's inventory"},
		{"named twice", []model.GPUAssignment{{UUID: "GPU-a", MemMB: 1024}, {UUID: "GPU-a", MemMB: 1024}}, "GPU device GPU-a is named twice"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shortGPUWait(t, 10*time.Second)
			w := shareTestWorker(true)
			start := time.Now()
			_, err := w.taskGPU(context.Background(), shareTask("s", len(tt.asg), 1024, tt.asg...), &gpuHold{})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
			if time.Since(start) > 5*time.Second {
				t.Error("the refusal waited")
			}
		})
	}
}

// Without gpu_memory and without an assignment the count path runs as
// before: the first free devices, whole; none needed: access denied.
func TestTaskGPU_CountPathUnchanged(t *testing.T) {
	for _, share := range []bool{false, true} {
		t.Run(fmt.Sprintf("gpu share %v", share), func(t *testing.T) {
			w := shareTestWorker(share)
			h := &gpuHold{}
			g, err := w.taskGPU(context.Background(), shareTask("s1", 1, 0), h)
			if err != nil || !g.Enabled || !reflect.DeepEqual(g.Devices, []string{"GPU-a"}) {
				t.Fatalf("count path = (%+v, %v), want GPU-a", g, err)
			}
			if !reflect.DeepEqual(h.claims, whole("GPU-a")) {
				t.Errorf("hold = %+v, want GPU-a whole", h.claims)
			}
			g0, err := w.taskGPU(context.Background(), shareTask("s0", 0, 0), &gpuHold{})
			if err != nil || !g0.AccessDenied {
				t.Errorf("no GPU = (%+v, %v), want access denied", g0, err)
			}
			// No ledger: the static config, whatever the task says.
			w.gpuLedger = nil
			w.gpu.DeviceID = "0,1"
			gs, err := w.taskGPU(context.Background(), shareTask("s2", 1, 0), &gpuHold{})
			if err != nil || gs.DeviceID != "0,1" || len(gs.Devices) != 0 {
				t.Errorf("static = (%+v, %v)", gs, err)
			}
		})
	}
}
