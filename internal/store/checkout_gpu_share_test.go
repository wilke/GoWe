package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// GPU sharing (#408): on a gpu_share service-mode row CheckoutTask accounts
// per GPU UUID and records the devices it gives a GPU service in
// gpu_assignment; every other row keeps the count rule.

const gib = int64(1024)

// shareInventory returns GPUs GPU-0, GPU-1, ... with the given totals in MiB.
func shareInventory(totalsMB ...int64) []model.GPUInfo {
	gpus := make([]model.GPUInfo, len(totalsMB))
	for i, mb := range totalsMB {
		gpus[i] = model.GPUInfo{Index: i, UUID: fmt.Sprintf("GPU-%d", i), Name: "Fake GPU", MemTotalMB: mb}
	}
	return gpus
}

// shareWorker returns an online gpu_share service-mode worker of group
// svcGroup on host host-1 with GPUs of the given totals (MiB), modified by
// mod.
func shareWorker(id string, totalsMB []int64, mod func(w *model.Worker)) *model.Worker {
	return svcWorker(id, true, func(w *model.Worker) {
		w.GPUEnabled = true
		w.GPUs = shareInventory(totalsMB...)
		w.HostID = "host-1"
		w.GPUShare = true
		if mod != nil {
			mod(w)
		}
	})
}

// shareTask returns a QUEUED service task needing k GPUs with memMB MiB on
// each (0: whole GPUs).
func shareTask(id string, k int, memMB int64, age time.Duration) *model.Task {
	tk := svcQueued(id, true, 0, k, age)
	tk.RuntimeHints.GPUMemoryMB = memMB
	return tk
}

// seedRunningService stores a RUNNING service task of workerID charged
// len(asg) GPUs (at least charged) with asg as its gpu_assignment (none
// when asg is empty).
func seedRunningService(t *testing.T, st *SQLStore, id, workerID string, charged int, asg []model.GPUAssignment) {
	t.Helper()
	seedRunningOn(t, st, id, workerID, true, 0, charged)
	if len(asg) == 0 {
		return
	}
	b, err := json.Marshal(asg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(context.Background(), `UPDATE tasks SET gpu_assignment = ? WHERE id = ?`, string(b), id); err != nil {
		t.Fatalf("set gpu_assignment of %s: %v", id, err)
	}
}

// setServiceStatusGPUs stores a service status of task id that reports the
// given GPU UUIDs.
func setServiceStatusGPUs(t *testing.T, st *SQLStore, id string, uuids ...string) {
	t.Helper()
	status := model.ServiceStatus{State: "ready", UpdatedAt: time.Now().UTC()}
	for i, u := range uuids {
		status.GPUs = append(status.GPUs, model.ServiceGPU{UUID: u, Index: i})
	}
	b, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(context.Background(), `UPDATE tasks SET service_status = ? WHERE id = ?`, string(b), id); err != nil {
		t.Fatalf("set service_status of %s: %v", id, err)
	}
}

// setGPUUsage stores a usage report of workerID received at at, with the
// given used MiB per GPU UUID.
func setGPUUsage(t *testing.T, st *SQLStore, workerID string, at time.Time, usedMB map[string]int64) {
	t.Helper()
	u := model.WorkerUsage{}
	for uuid, mb := range usedMB {
		u.GPUs = append(u.GPUs, model.GPUUsage{UUID: uuid, MemUsedMB: int64P(mb)})
	}
	b, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(context.Background(), `UPDATE workers SET host_usage = ?, host_usage_at = ? WHERE id = ?`,
		string(b), formatTime(at), workerID); err != nil {
		t.Fatalf("set usage of %s: %v", workerID, err)
	}
}

// checkoutShare checks out one task for workerID (group svcGroup).
func checkoutShare(t *testing.T, st *SQLStore, workerID string) *model.Task {
	t.Helper()
	got, err := st.CheckoutTask(context.Background(), workerID, svcGroup, model.RuntimeNone)
	if err != nil {
		t.Fatalf("checkout for %s: %v", workerID, err)
	}
	return got
}

// wantAssigned fails unless got is task id with exactly assignment want,
// stored as well as returned, and charged len(want) GPUs.
func wantAssigned(t *testing.T, st *SQLStore, got *model.Task, id string, want []model.GPUAssignment) {
	t.Helper()
	if got == nil || got.ID != id {
		t.Fatalf("checked out %v, want %s", taskIDOf(got), id)
	}
	if !reflect.DeepEqual(got.GPUAssignment, want) {
		t.Errorf("returned assignment of %s = %+v, want %+v", id, got.GPUAssignment, want)
	}
	stored := mustGetTask(t, st, id)
	if !reflect.DeepEqual(stored.GPUAssignment, want) {
		t.Errorf("stored assignment of %s = %+v, want %+v", id, stored.GPUAssignment, want)
	}
	if stored.ChargedGPUs == nil || *stored.ChargedGPUs != len(want) {
		t.Errorf("charged_gpus of %s = %s, want %d", id, ptrStr(stored.ChargedGPUs), len(want))
	}
}

func taskIDOf(tk *model.Task) string {
	if tk == nil {
		return "nothing"
	}
	return tk.ID
}

func share(uuid string, memMB int64) model.GPUAssignment {
	return model.GPUAssignment{UUID: uuid, MemMB: memMB}
}

func TestCheckoutShare_TwoServicesOneDevice(t *testing.T) {
	st := testStore(t)
	mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{96 * gib}, nil))
	mustCreateTask(t, st, shareTask("a", 1, 60*gib, 3*time.Minute))
	mustCreateTask(t, st, shareTask("b", 1, 30*gib, 2*time.Minute))

	wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "a", []model.GPUAssignment{share("GPU-0", 60*gib)})
	wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "b", []model.GPUAssignment{share("GPU-0", 30*gib)})

	// 6 GiB are left, of which the reserve takes 1 GiB: 5.5 GiB does not fit,
	// 5 GiB exactly does.
	mustCreateTask(t, st, shareTask("c", 1, 5*gib+512, time.Minute))
	if got := checkoutShare(t, st, "wrk_sh"); got != nil {
		t.Fatalf("checked out %s, want nothing: 5.5 GiB is above the 5 GiB free after the reserve", got.ID)
	}
	mustCreateTask(t, st, shareTask("d", 1, 5*gib, 30*time.Second))
	wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "d", []model.GPUAssignment{share("GPU-0", 5*gib)})
}

func TestCheckoutShare_SplitFreeDoesNotFit(t *testing.T) {
	st := testStore(t)
	mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{16 * gib, 16 * gib}, nil))
	mustCreateTask(t, st, shareTask("big", 1, 30*gib, 2*time.Minute))
	if got := checkoutShare(t, st, "wrk_sh"); got != nil {
		t.Fatalf("checked out %s, want nothing: 15 + 15 GiB free on two devices is not 30 GiB on one", got.ID)
	}
	mustCreateTask(t, st, shareTask("fits", 1, 15*gib, time.Minute))
	wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "fits", []model.GPUAssignment{share("GPU-0", 15*gib)})
}

func TestCheckoutShare_BestFitPacks(t *testing.T) {
	tests := []struct {
		name    string
		totals  []int64
		running map[string]model.GPUAssignment // task id -> its share
		want    string
	}{
		{
			name:    "a device with a share is preferred over an empty one",
			totals:  []int64{96 * gib, 96 * gib},
			running: map[string]model.GPUAssignment{"r1": share("GPU-1", 20*gib)},
			want:    "GPU-1",
		},
		{
			name:   "among devices with shares the tightest fit wins",
			totals: []int64{96 * gib, 96 * gib, 96 * gib},
			running: map[string]model.GPUAssignment{
				"r0": share("GPU-0", 45*gib), // 50 GiB free
				"r1": share("GPU-1", 75*gib), // 20 GiB free
			},
			want: "GPU-1",
		},
		{
			name:   "a device too full for the share is passed over",
			totals: []int64{96 * gib, 96 * gib},
			running: map[string]model.GPUAssignment{
				"r1": share("GPU-1", 90*gib), // 5 GiB free
			},
			want: "GPU-0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			mustCreateWorker(t, st, shareWorker("wrk_sh", tt.totals, nil))
			for id, a := range tt.running {
				seedRunningService(t, st, id, "wrk_sh", 1, []model.GPUAssignment{a})
			}
			mustCreateTask(t, st, shareTask("new", 1, 10*gib, time.Minute))
			wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "new", []model.GPUAssignment{share(tt.want, 10*gib)})
		})
	}
}

func TestCheckoutShare_GPUCountTwo(t *testing.T) {
	st := testStore(t)
	mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{48 * gib, 48 * gib, 48 * gib}, nil))
	mustCreateTask(t, st, shareTask("two", 2, 24*gib, time.Minute))
	got := checkoutShare(t, st, "wrk_sh")
	wantAssigned(t, st, got, "two", []model.GPUAssignment{share("GPU-0", 24*gib), share("GPU-1", 24*gib)})
}

func TestCheckoutShare_WholeAndSharedExclude(t *testing.T) {
	tests := []struct {
		name    string
		running model.GPUAssignment
		queued  *model.Task
	}{
		{"a whole-GPU service closes its device to shares", share("GPU-0", 0), shareTask("q", 1, 10*gib, time.Minute)},
		{"a share closes its device to whole-GPU services", share("GPU-0", 10*gib), shareTask("q", 1, 0, time.Minute)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{96 * gib}, nil))
			seedRunningService(t, st, "r", "wrk_sh", 1, []model.GPUAssignment{tt.running})
			mustCreateTask(t, st, tt.queued)
			if got := checkoutShare(t, st, "wrk_sh"); got != nil {
				t.Fatalf("checked out %s, want nothing", got.ID)
			}
		})
	}
}

func TestCheckoutShare_WholeTaskGetsAssignment(t *testing.T) {
	st := testStore(t)
	mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{96 * gib, 96 * gib, 96 * gib}, nil))
	mustCreateTask(t, st, shareTask("w1", 1, 0, 2*time.Minute))
	mustCreateTask(t, st, shareTask("w2", 1, 0, time.Minute))
	got := checkoutShare(t, st, "wrk_sh")
	wantAssigned(t, st, got, "w1", []model.GPUAssignment{{UUID: "GPU-0"}})
	b, _ := json.Marshal(got.GPUAssignment)
	if string(b) != `[{"uuid":"GPU-0"}]` {
		t.Errorf("assignment JSON = %s, want mem_mb omitted for a whole device", b)
	}
	wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "w2", []model.GPUAssignment{{UUID: "GPU-1"}})

	// A plain service needing no GPU gets no assignment.
	mustCreateTask(t, st, shareTask("cpu", 0, 0, 30*time.Second))
	got = checkoutShare(t, st, "wrk_sh")
	if got == nil || got.ID != "cpu" || got.GPUAssignment != nil || mustGetTask(t, st, "cpu").GPUAssignment != nil {
		t.Fatalf("checkout = %v (assignment %+v), want cpu without an assignment", taskIDOf(got), got)
	}
}

func TestCheckoutShare_OnlyShareRows(t *testing.T) {
	tests := []struct {
		name string
		mod  func(w *model.Worker)
	}{
		{"gpu_share off", func(w *model.Worker) { w.GPUShare = false }},
		{"no host id", func(w *model.Worker) { w.HostID = "" }},
		{"duplicate uuid", func(w *model.Worker) { w.GPUs[1].UUID = w.GPUs[0].UUID }},
		{"empty uuid", func(w *model.Worker) { w.GPUs[1].UUID = "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			mustCreateWorker(t, st, shareWorker("wrk_x", []int64{96 * gib, 96 * gib}, tt.mod))
			mustCreateTask(t, st, shareTask("mem", 1, 10*gib, 2*time.Minute))
			mustCreateTask(t, st, shareTask("plain", 1, 0, time.Minute))
			got := checkoutShare(t, st, "wrk_x")
			if got == nil || got.ID != "plain" {
				t.Fatalf("checked out %s, want plain: a gpu_memory task goes only to a share row", taskIDOf(got))
			}
			if got.GPUAssignment != nil || mustGetTask(t, st, "plain").GPUAssignment != nil {
				t.Errorf("plain service got assignment %+v on a row that does not share, want none", got.GPUAssignment)
			}
			if got.ChargedGPUs == nil || *got.ChargedGPUs != 1 {
				t.Errorf("charged_gpus = %s, want 1", ptrStr(got.ChargedGPUs))
			}
			if again := checkoutShare(t, st, "wrk_x"); again != nil {
				t.Fatalf("checked out %s, want nothing: mem waits for a share row", again.ID)
			}
		})
	}
}

func TestCheckoutShare_OtherRowSameHost(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	mustCreateWorker(t, st, shareWorker("wrk_old", []int64{96 * gib}, func(w *model.Worker) { w.Name = "old" }))
	seedRunningService(t, st, "r", "wrk_old", 1, []model.GPUAssignment{share("GPU-0", 60*gib)})
	if _, err := st.db.ExecContext(ctx, `UPDATE workers SET state = 'offline' WHERE id = ?`, "wrk_old"); err != nil {
		t.Fatal(err)
	}
	mustCreateWorker(t, st, shareWorker("wrk_new", []int64{96 * gib}, nil))

	mustCreateTask(t, st, shareTask("big", 1, 40*gib, 2*time.Minute))
	if got := checkoutShare(t, st, "wrk_new"); got != nil {
		t.Fatalf("checked out %s, want nothing: the offline row's share holds 60 of 96 GiB", got.ID)
	}
	mustCreateTask(t, st, shareTask("small", 1, 30*gib, time.Minute))
	wantAssigned(t, st, checkoutShare(t, st, "wrk_new"), "small", []model.GPUAssignment{share("GPU-0", 30*gib)})
}

func TestCheckoutShare_LegacyServiceUsesReportedGPUs(t *testing.T) {
	tests := []struct {
		name   string
		holder string // worker row of the legacy service
	}{
		{"own row", "wrk_sh"},
		{"other row of the host", "wrk_other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{96 * gib, 96 * gib}, nil))
			mustCreateWorker(t, st, svcWorker("wrk_other", true, func(w *model.Worker) {
				w.GPUEnabled, w.HostID, w.GPUs = true, "host-1", shareInventory(96*gib, 96*gib)
			}))
			seedRunningService(t, st, "legacy", tt.holder, 1, nil)
			setServiceStatusGPUs(t, st, "legacy", "GPU-0")

			mustCreateTask(t, st, shareTask("s", 1, 10*gib, 2*time.Minute))
			mustCreateTask(t, st, shareTask("w", 1, 0, time.Minute))
			wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "s", []model.GPUAssignment{share("GPU-1", 10*gib)})
			if got := checkoutShare(t, st, "wrk_sh"); got != nil {
				t.Fatalf("checked out %s, want nothing: GPU-0 is the legacy service's, GPU-1 has a share", got.ID)
			}
		})
	}
}

func TestCheckoutShare_LegacyServiceWithoutStatusClosesInventory(t *testing.T) {
	gpu1Only := []model.GPUInfo{{Index: 0, UUID: "GPU-1", MemTotalMB: 96 * gib}}
	tests := []struct {
		name      string
		holder    string
		otherInv  []model.GPUInfo // inventory of wrk_other
		charged   int
		status    []string // reported GPUs; nil = no status
		wantFirst string   // device of a 10 GiB share; "" = nothing fits
	}{
		{"own row, no status: every device closed", "wrk_sh", nil, 1, nil, ""},
		{"own row, status names fewer devices than charged", "wrk_sh", nil, 2, []string{"GPU-0"}, ""},
		{"own row, status names a device outside the inventory", "wrk_sh", nil, 1, []string{"GPU-9"}, ""},
		{"other row owning GPU-1 only, no status", "wrk_other", gpu1Only, 1, nil, "GPU-0"},
		{"other row without an inventory closes nothing", "wrk_other", nil, 1, nil, "GPU-0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{96 * gib, 96 * gib}, nil))
			mustCreateWorker(t, st, svcWorker("wrk_other", true, func(w *model.Worker) {
				w.GPUEnabled, w.HostID, w.GPUs = true, "host-1", tt.otherInv
			}))
			seedRunningService(t, st, "legacy", tt.holder, tt.charged, nil)
			if tt.status != nil {
				setServiceStatusGPUs(t, st, "legacy", tt.status...)
			}
			mustCreateTask(t, st, shareTask("s", 1, 10*gib, time.Minute))
			got := checkoutShare(t, st, "wrk_sh")
			if tt.wantFirst == "" {
				if got != nil {
					t.Fatalf("checked out %s (%+v), want nothing", got.ID, got.GPUAssignment)
				}
				return
			}
			wantAssigned(t, st, got, "s", []model.GPUAssignment{share(tt.wantFirst, 10*gib)})
		})
	}
}

func TestCheckoutShare_UnfitTasksDoNotHideFittingOne(t *testing.T) {
	st := testStore(t)
	mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{96 * gib, 96 * gib}, nil))
	for i := 0; i < 12; i++ {
		mustCreateTask(t, st, shareTask(fmt.Sprintf("huge%02d", i), 1, 200*gib, time.Duration(20-i)*time.Minute))
	}
	mustCreateTask(t, st, shareTask("fits", 1, 10*gib, time.Minute))
	wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "fits", []model.GPUAssignment{share("GPU-0", 10*gib)})
}

func TestCheckoutShare_NonShareRowCountsSharesAsWholeGPUs(t *testing.T) {
	st := testStore(t)
	mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{96 * gib, 96 * gib}, nil))
	seedRunningService(t, st, "s1", "wrk_sh", 1, []model.GPUAssignment{share("GPU-0", 10*gib)})
	seedRunningService(t, st, "s2", "wrk_sh", 1, []model.GPUAssignment{share("GPU-0", 10*gib)})
	mustCreateWorker(t, st, shareWorker("wrk_ns", []int64{96 * gib, 96 * gib}, func(w *model.Worker) { w.GPUShare = false }))

	// overlappingServiceGPUs sees two charged GPUs on the shared inventory:
	// nothing is free for the count-based row, although GPU-1 is idle.
	mustCreateTask(t, st, shareTask("plain", 1, 0, time.Minute))
	if got := checkoutShare(t, st, "wrk_ns"); got != nil {
		t.Fatalf("checked out %s on the non-share row, want nothing: the two shares count as two GPUs", got.ID)
	}
	// The share row itself still sees GPU-1 free.
	wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "plain", []model.GPUAssignment{{UUID: "GPU-1"}})
}

func TestCheckoutShare_ZeroTotalDeviceNotShared(t *testing.T) {
	st := testStore(t)
	mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{0, 96 * gib}, nil))
	mustCreateTask(t, st, shareTask("s", 1, 10*gib, 2*time.Minute))
	mustCreateTask(t, st, shareTask("w", 1, 0, time.Minute))
	wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "s", []model.GPUAssignment{share("GPU-1", 10*gib)})
	// A device that reports no total memory can still be given whole.
	wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "w", []model.GPUAssignment{{UUID: "GPU-0"}})
}

func TestCheckoutShare_SkipsDeviceReportedFull(t *testing.T) {
	st := testStore(t)
	mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{96 * gib, 96 * gib}, nil))
	// A process GoWe did not start holds 90 GiB of GPU-0.
	setGPUUsage(t, st, "wrk_sh", time.Now().UTC().Add(-15*time.Second), map[string]int64{"GPU-0": 90 * gib, "GPU-1": 0})
	mustCreateTask(t, st, shareTask("s", 1, 30*gib, time.Minute))
	wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "s", []model.GPUAssignment{share("GPU-1", 30*gib)})

	// Both devices reported full: nothing is handed out.
	setGPUUsage(t, st, "wrk_sh", time.Now().UTC(), map[string]int64{"GPU-0": 90 * gib, "GPU-1": 90 * gib})
	mustCreateTask(t, st, shareTask("s2", 1, 30*gib, 30*time.Second))
	if got := checkoutShare(t, st, "wrk_sh"); got != nil {
		t.Fatalf("checked out %s, want nothing: both devices report 6 GiB free", got.ID)
	}
}

func TestCheckoutShare_StaleUsageIgnored(t *testing.T) {
	st := testStore(t)
	mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{96 * gib, 96 * gib}, nil))
	setGPUUsage(t, st, "wrk_sh", time.Now().UTC().Add(-5*time.Minute), map[string]int64{"GPU-0": 90 * gib})
	mustCreateTask(t, st, shareTask("s", 1, 30*gib, time.Minute))
	wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "s", []model.GPUAssignment{share("GPU-0", 30*gib)})
}

func TestMigrate_GPUShareColumnsIdempotent(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate again: %v", err)
	}
	for _, c := range []struct{ table, column string }{{"tasks", "gpu_assignment"}, {"workers", "gpu_share"}} {
		if !hasColumn(t, st, c.table, c.column) {
			t.Errorf("column %s.%s missing", c.table, c.column)
		}
	}
	// gpu_share round-trips through CreateWorker / GetWorker.
	mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{96 * gib}, nil))
	w, err := st.GetWorker(ctx, "wrk_sh")
	if err != nil || w == nil || !w.GPUShare {
		t.Fatalf("GetWorker = (%+v, %v), want gpu_share true", w, err)
	}
	// A task is stored without an assignment, whatever it carries.
	tk := shareTask("t", 1, 10*gib, time.Minute)
	tk.GPUAssignment = []model.GPUAssignment{share("GPU-0", 1)}
	mustCreateTask(t, st, tk)
	if got := mustGetTask(t, st, "t"); got.GPUAssignment != nil {
		t.Errorf("inserted task assignment = %+v, want none (only checkout writes it)", got.GPUAssignment)
	}
}
