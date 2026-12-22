package store

import (
	"math/rand"
	"reflect"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// gowe:Execution.gpu_placement (#450): with spread a share prefers a device
// with no hold, then the fewest shares, then the most free memory, then
// inventory order; pack (default) is unchanged. Placement never changes
// whether a task fits.

// spreadTask is shareTask with gpu_placement spread.
func spreadTask(id string, k int, memMB int64, age time.Duration) *model.Task {
	tk := shareTask(id, k, memMB, age)
	tk.RuntimeHints.GPUPlacement = model.GPUPlacementSpread
	return tk
}

func TestCheckoutShare_Placement(t *testing.T) {
	type held struct {
		id  string
		asg model.GPUAssignment
	}
	tests := []struct {
		name       string
		totals     []int64
		running    []held
		usedMB     map[string]int64 // fresh usage report, nil = none
		k          int
		memMB      int64
		wantPack   []string // nil = not checked out
		wantSpread []string
	}{
		{
			name:       "one device holds a share: pack joins it, spread takes an empty one",
			totals:     []int64{96 * gib, 96 * gib, 96 * gib},
			running:    []held{{"r0", share("GPU-0", 20*gib)}},
			k:          1,
			memMB:      20 * gib,
			wantPack:   []string{"GPU-0"},
			wantSpread: []string{"GPU-1"},
		},
		{
			name:   "every device holds shares: spread takes the fewest shares, tie by most free memory",
			totals: []int64{96 * gib, 96 * gib, 96 * gib},
			running: []held{
				{"r0a", share("GPU-0", 5*gib)},
				{"r0b", share("GPU-0", 5*gib)}, // 2 shares, 85 GiB free
				{"r1", share("GPU-1", 30*gib)}, // 1 share, 65 GiB free
				{"r2", share("GPU-2", 10*gib)}, // 1 share, 85 GiB free
			},
			k:          1,
			memMB:      10 * gib,
			wantPack:   []string{"GPU-1"},
			wantSpread: []string{"GPU-2"},
		},
		{
			name:   "same shares and free memory: inventory order",
			totals: []int64{96 * gib, 96 * gib, 96 * gib},
			running: []held{
				{"r1", share("GPU-1", 10*gib)},
				{"r2", share("GPU-2", 10*gib)},
				{"r0", share("GPU-0", 10*gib)},
			},
			k:          1,
			memMB:      10 * gib,
			wantPack:   []string{"GPU-0"},
			wantSpread: []string{"GPU-0"},
		},
		{
			name:       "only the device with a share fits: spread still assigns it",
			totals:     []int64{96 * gib, 16 * gib, 16 * gib},
			running:    []held{{"r0", share("GPU-0", 20*gib)}},
			k:          1,
			memMB:      30 * gib,
			wantPack:   []string{"GPU-0"},
			wantSpread: []string{"GPU-0"},
		},
		{
			name:       "an empty device reported full is passed over by spread",
			totals:     []int64{96 * gib, 96 * gib},
			running:    []held{{"r0", share("GPU-0", 20*gib)}},
			usedMB:     map[string]int64{"GPU-0": 20 * gib, "GPU-1": 90 * gib},
			k:          1,
			memMB:      10 * gib,
			wantPack:   []string{"GPU-0"},
			wantSpread: []string{"GPU-0"},
		},
		{
			name:       "two GPUs: spread takes the two empty devices",
			totals:     []int64{96 * gib, 96 * gib, 96 * gib},
			running:    []held{{"r0", share("GPU-0", 20*gib)}},
			k:          2,
			memMB:      20 * gib,
			wantPack:   []string{"GPU-0", "GPU-1"},
			wantSpread: []string{"GPU-1", "GPU-2"},
		},
		{
			name:   "a whole-GPU hold is never shared",
			totals: []int64{96 * gib, 96 * gib},
			running: []held{
				{"r0", share("GPU-0", 20*gib)},
				{"r1", share("GPU-1", 0)},
			},
			k:          1,
			memMB:      10 * gib,
			wantPack:   []string{"GPU-0"},
			wantSpread: []string{"GPU-0"},
		},
		{
			name:    "every device held whole: nothing in either mode",
			totals:  []int64{96 * gib, 96 * gib},
			running: []held{{"r0", share("GPU-0", 0)}, {"r1", share("GPU-1", 0)}},
			k:       1,
			memMB:   10 * gib,
		},
		{
			name:    "no device fits: nothing in either mode",
			totals:  []int64{16 * gib, 16 * gib},
			running: []held{{"r0", share("GPU-0", 5*gib)}},
			k:       1,
			memMB:   16 * gib, // above the 15 GiB a device keeps after the reserve
		},
	}
	for _, tt := range tests {
		for _, spread := range []bool{false, true} {
			mode, want := "pack", tt.wantPack
			if spread {
				mode, want = "spread", tt.wantSpread
			}
			t.Run(tt.name+"/"+mode, func(t *testing.T) {
				st := testStore(t)
				mustCreateWorker(t, st, shareWorker("wrk_sh", tt.totals, nil))
				for _, r := range tt.running {
					seedRunningService(t, st, r.id, "wrk_sh", 1, []model.GPUAssignment{r.asg})
				}
				if tt.usedMB != nil {
					setGPUUsage(t, st, "wrk_sh", time.Now(), tt.usedMB)
				}
				tk := shareTask("new", tt.k, tt.memMB, time.Minute)
				if spread {
					tk = spreadTask("new", tt.k, tt.memMB, time.Minute)
				}
				mustCreateTask(t, st, tk)
				got := checkoutShare(t, st, "wrk_sh")
				if want == nil {
					if got != nil {
						t.Fatalf("checked out %s with %+v, want nothing", got.ID, got.GPUAssignment)
					}
					return
				}
				asg := make([]model.GPUAssignment, len(want))
				for i, u := range want {
					asg[i] = share(u, tt.memMB)
				}
				wantAssigned(t, st, got, "new", asg)
			})
		}
	}
}

// Two copies of the same service on a 3-GPU share row, end to end through
// CheckoutTask: pack stacks them on one device, spread puts them on two.
func TestCheckoutShare_PlacementTwoCopies(t *testing.T) {
	for _, tt := range []struct {
		mode   string
		mk     func(id string, k int, memMB int64, age time.Duration) *model.Task
		second string
	}{
		{"pack", shareTask, "GPU-0"},
		{"spread", spreadTask, "GPU-1"},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			st := testStore(t)
			mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{96 * gib, 96 * gib, 96 * gib}, nil))
			mustCreateTask(t, st, tt.mk("a", 1, 40*gib, 2*time.Minute))
			mustCreateTask(t, st, tt.mk("b", 1, 40*gib, time.Minute))
			wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "a", []model.GPUAssignment{share("GPU-0", 40*gib)})
			wantAssigned(t, st, checkoutShare(t, st, "wrk_sh"), "b", []model.GPUAssignment{share(tt.second, 40*gib)})
			if stored := mustGetTask(t, st, "b"); stored.RuntimeHints == nil ||
				(tt.mode == "spread") != (stored.RuntimeHints.GPUPlacement == model.GPUPlacementSpread) {
				t.Errorf("stored placement of b = %+v", stored.RuntimeHints)
			}
		})
	}
}

// Over random plans, spread finds an assignment exactly when pack does, of
// devices pack considers fit, and whole-GPU requests are the same in both.
func TestGPUDevicePlan_SpreadSameFit(t *testing.T) {
	rng := rand.New(rand.NewSource(450))
	for i := 0; i < 2000; i++ {
		plan := &gpuDevicePlan{}
		for d := 0; d < 1+rng.Intn(4); d++ {
			dev := &gpuDevice{uuid: string(rune('A' + d)), totalMB: int64(rng.Intn(4)) * 32 * gib, usedMB: -1}
			switch rng.Intn(3) {
			case 0:
				dev.exclusive = rng.Intn(4) == 0
			case 1:
				dev.shares = 1 + rng.Intn(3)
				dev.sharedMB = int64(dev.shares) * int64(rng.Intn(12)) * gib
			}
			if rng.Intn(4) == 0 {
				dev.usedMB = int64(rng.Intn(96)) * gib
			}
			plan.devs = append(plan.devs, dev)
		}
		k := rng.Intn(4)
		memMB := int64(rng.Intn(5)) * 8 * gib
		pack, spread := plan.place(k, memMB, false), plan.place(k, memMB, true)
		if !reflect.DeepEqual(pack, plan.assign(k, memMB)) {
			t.Fatalf("plan %d: place(pack) differs from assign", i)
		}
		if (pack == nil) != (spread == nil) {
			t.Fatalf("plan %d k=%d mem=%d: pack %+v, spread %+v", i, k, memMB, pack, spread)
		}
		if memMB == 0 && !reflect.DeepEqual(pack, spread) {
			t.Fatalf("plan %d: whole GPUs differ: pack %+v, spread %+v", i, pack, spread)
		}
		for _, a := range spread {
			for _, d := range plan.devs {
				if d.uuid == a.UUID && memMB > 0 && !(d.shareable() && d.shareFree() >= memMB) {
					t.Fatalf("plan %d: spread picked unfit device %s", i, a.UUID)
				}
			}
		}
	}
}
