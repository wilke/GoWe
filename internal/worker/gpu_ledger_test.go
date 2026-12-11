package worker

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// checkLedgerInvariants fails when a device is held whole and shared at once,
// its shares exceed its total, or its share count and sum disagree.
func checkLedgerInvariants(t *testing.T, l *gpuLedger) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, d := range l.devices {
		switch {
		case d.exclusive && d.shares > 0:
			t.Errorf("device %s held whole and shared (%d shares)", d.id, d.shares)
		case d.sharedMB > d.totalMB:
			t.Errorf("device %s: %d MiB shared of %d", d.id, d.sharedMB, d.totalMB)
		case (d.shares == 0) != (d.sharedMB == 0), d.shares < 0, d.sharedMB < 0:
			t.Errorf("device %s: %d shares, %d MiB", d.id, d.shares, d.sharedMB)
		}
	}
}

// Many goroutines mixing whole claims (count path and named) and shares,
// with waits that time out, never break the invariants, and once everything
// is released every device is free again (no partial claim was left marked).
func TestGPULedger_StressMixedSharesAndWhole(t *testing.T) {
	const devices, workers, rounds = 3, 12, 200
	l := newGPULedger(fakeGPUs(devices)) // 1000 MiB each
	var wg sync.WaitGroup
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(g)))
			for r := 0; r < rounds; r++ {
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(1+rng.Intn(3))*time.Millisecond)
				var got []gpuClaim
				var err error
				switch rng.Intn(3) {
				case 0: // count path
					got, err = l.acquire(ctx, 1+rng.Intn(2), nil)
				case 1: // named whole devices
					got = whole(fmt.Sprintf("GPU-%d", rng.Intn(devices)))
					err = l.acquireNamed(ctx, got, nil)
				default: // shares on one or two distinct devices
					mb := int64(100 + rng.Intn(500))
					first := rng.Intn(devices)
					got = []gpuClaim{{Device: fmt.Sprintf("GPU-%d", first), MemMB: mb}}
					if rng.Intn(2) == 0 {
						got = append(got, gpuClaim{Device: fmt.Sprintf("GPU-%d", (first+1)%devices), MemMB: mb})
					}
					err = l.acquireNamed(ctx, got, nil)
				}
				cancel()
				if err != nil {
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("acquire: %v", err)
						return
					}
					checkLedgerInvariants(t, l)
					continue
				}
				checkLedgerInvariants(t, l)
				time.Sleep(time.Duration(rng.Intn(50)) * time.Microsecond)
				l.release(got)
			}
		}(g)
	}
	wg.Wait()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, d := range l.devices {
		if !d.free() || d.sharedMB != 0 {
			t.Errorf("device %s after every release: %+v, want free", d.id, d)
		}
	}
}

// fakeGPUs is a fake inventory of n GPUs with UUIDs GPU-0 ... GPU-(n-1).
func fakeGPUs(n int) []model.GPUInfo {
	gpus := make([]model.GPUInfo, n)
	for i := range gpus {
		gpus[i] = model.GPUInfo{Index: i, UUID: fmt.Sprintf("GPU-%d", i), Name: "Fake GPU", MemTotalMB: 1000}
	}
	return gpus
}

// whole returns whole-device claims of ids.
func whole(ids ...string) []gpuClaim {
	out := make([]gpuClaim, len(ids))
	for i, id := range ids {
		out[i] = gpuClaim{Device: id}
	}
	return out
}

// claimIDs returns the devices of claims.
func claimIDs(claims []gpuClaim) []string {
	return (&gpuHold{claims: claims}).devices()
}

func TestGPUDeviceID(t *testing.T) {
	if got := gpuDeviceID(model.GPUInfo{Index: 3, UUID: "GPU-abc"}); got != "GPU-abc" {
		t.Errorf("with uuid = %q, want GPU-abc", got)
	}
	if got := gpuDeviceID(model.GPUInfo{Index: 3}); got != "3" {
		t.Errorf("without uuid = %q, want 3", got)
	}
}

func TestGPULedger_DistinctDevicesInInventoryOrder(t *testing.T) {
	l := newGPULedger(fakeGPUs(3))
	ctx := context.Background()
	a, err := l.acquire(ctx, 1, nil)
	if err != nil || !reflect.DeepEqual(a, whole("GPU-0")) {
		t.Fatalf("first acquire = (%v, %v), want [GPU-0]", a, err)
	}
	b, err := l.acquire(ctx, 2, nil)
	if err != nil || !reflect.DeepEqual(b, whole("GPU-1", "GPU-2")) {
		t.Fatalf("second acquire = (%v, %v), want [GPU-1 GPU-2]", b, err)
	}
	// Nothing free: a bounded acquire times out.
	tctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if got, err := l.acquire(tctx, 1, nil); !errors.Is(err, context.DeadlineExceeded) || got != nil {
		t.Fatalf("acquire with nothing free = (%v, %v), want DeadlineExceeded", got, err)
	}
	// Release frees exactly those devices.
	l.release(a)
	c, err := l.acquire(ctx, 1, nil)
	if err != nil || !reflect.DeepEqual(c, whole("GPU-0")) {
		t.Fatalf("acquire after release = (%v, %v), want [GPU-0]", c, err)
	}
}

func TestGPULedger_Bounds(t *testing.T) {
	l := newGPULedger(fakeGPUs(2))
	if got, err := l.acquire(context.Background(), 0, nil); got != nil || err != nil {
		t.Errorf("acquire(0) = (%v, %v), want (nil, nil)", got, err)
	}
	called := false
	if _, err := l.acquire(context.Background(), 3, func() { called = true }); err == nil {
		t.Error("acquire(3) of 2 devices: want an error at once")
	}
	if called {
		t.Error("acquire above the device count must not wait")
	}
	// Releasing unknown or free devices is harmless.
	l.release(whole("GPU-9", "GPU-0"))
	l.release(nil)
	if got, err := l.acquire(context.Background(), 2, nil); err != nil || len(got) != 2 {
		t.Errorf("acquire(2) = (%v, %v), want both devices", got, err)
	}
}

func TestGPULedger_BlockingAcquireUnblocksOnRelease(t *testing.T) {
	l := newGPULedger(fakeGPUs(2))
	held, _ := l.acquire(context.Background(), 1, nil)

	waiting := make(chan struct{})
	done := make(chan []gpuClaim, 1)
	var waits int
	go func() {
		got, err := l.acquire(context.Background(), 2, func() {
			waits++
			close(waiting)
		})
		if err != nil {
			t.Errorf("blocked acquire: %v", err)
		}
		done <- got
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("acquire(2) with one device held did not wait")
	}
	select {
	case got := <-done:
		t.Fatalf("acquire(2) returned %v while a device was held", got)
	case <-time.After(20 * time.Millisecond):
	}
	l.release(held)
	select {
	case got := <-done:
		if len(got) != 2 {
			t.Errorf("acquire(2) = %v, want both devices", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("acquire(2) did not return after the release")
	}
	if waits != 1 {
		t.Errorf("onWait called %d times, want once", waits)
	}
}

func TestGPULedger_ContextCancel(t *testing.T) {
	l := newGPULedger(fakeGPUs(1))
	_, _ = l.acquire(context.Background(), 1, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := l.acquire(ctx, 1, func() { cancel() })
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("acquire did not return after cancellation")
	}
}

// Many tasks acquiring and releasing concurrently never share a device.
func TestGPULedger_NeverTheSameDeviceToTwoHolders(t *testing.T) {
	const devices, workers, rounds = 3, 8, 50
	l := newGPULedger(fakeGPUs(devices))
	var mu sync.Mutex
	owner := map[string]int{}
	var wg sync.WaitGroup
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				n := 1 + (g+r)%2
				got, err := l.acquire(context.Background(), n, nil)
				if err != nil || len(got) != n {
					t.Errorf("acquire(%d) = (%v, %v)", n, got, err)
					return
				}
				mu.Lock()
				for _, d := range claimIDs(got) {
					if o, taken := owner[d]; taken {
						t.Errorf("device %s handed to %d while held by %d", d, g, o)
					}
					owner[d] = g
				}
				mu.Unlock()
				time.Sleep(time.Microsecond)
				mu.Lock()
				for _, d := range claimIDs(got) {
					delete(owner, d)
				}
				mu.Unlock()
				l.release(got)
			}
		}(g)
	}
	wg.Wait()
}

// shareLedger is a ledger over two devices of 98304 and 49152 MiB.
func shareLedger() *gpuLedger {
	return newGPULedger([]model.GPUInfo{
		{Index: 0, UUID: "GPU-a", MemTotalMB: 98304},
		{Index: 1, UUID: "GPU-b", MemTotalMB: 49152},
	})
}

func TestGPULedger_SharedHoldsFitTotal(t *testing.T) {
	tests := []struct {
		name    string
		shares  []int64 // held one after another on GPU-a
		wantErr string  // of the last; "" = all fit
	}{
		{"two shares fit", []int64{61440, 30720}, ""},
		{"exactly the total", []int64{49152, 49152}, ""},
		{"one MiB over the total", []int64{49152, 49153}, "no room"},
		{"share larger than the device", []int64{98305}, "larger than the device"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := shareLedger()
			var err error
			for _, mb := range tt.shares {
				if err = l.hold([]gpuClaim{{Device: "GPU-a", MemMB: mb}}); err != nil {
					break
				}
			}
			if tt.wantErr == "" && err != nil {
				t.Fatalf("hold: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("hold = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestGPULedger_SharedExcludesWhole(t *testing.T) {
	t.Run("share closes the device to a whole claim", func(t *testing.T) {
		l := shareLedger()
		if err := l.hold([]gpuClaim{{Device: "GPU-a", MemMB: 1024}}); err != nil {
			t.Fatal(err)
		}
		if err := l.hold(whole("GPU-a")); err == nil || !strings.Contains(err.Error(), "already held") {
			t.Errorf("whole hold on a shared device = %v, want already held", err)
		}
	})
	t.Run("whole claim closes the device to shares", func(t *testing.T) {
		l := shareLedger()
		if err := l.hold(whole("GPU-a")); err != nil {
			t.Fatal(err)
		}
		if err := l.hold([]gpuClaim{{Device: "GPU-a", MemMB: 1024}}); err == nil || !strings.Contains(err.Error(), "held whole") {
			t.Errorf("share on a whole-held device = %v, want held whole", err)
		}
	})
}

// The count path takes only devices with no hold of any kind.
func TestGPULedger_AcquireSkipsSharedDevices(t *testing.T) {
	l := shareLedger()
	if err := l.hold([]gpuClaim{{Device: "GPU-a", MemMB: 1024}}); err != nil {
		t.Fatal(err)
	}
	got, err := l.acquire(context.Background(), 1, nil)
	if err != nil || !reflect.DeepEqual(got, whole("GPU-b")) {
		t.Fatalf("acquire(1) = (%v, %v), want [GPU-b]", got, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if got, err := l.acquire(ctx, 1, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("acquire(1) with a shared and a whole device = (%v, %v), want a timeout", got, err)
	}
}

func TestGPULedger_AcquireNamedWaitsThenGets(t *testing.T) {
	l := shareLedger()
	first := []gpuClaim{{Device: "GPU-a", MemMB: 61440}}
	if err := l.acquireNamed(context.Background(), first, nil); err != nil {
		t.Fatal(err)
	}
	waiting := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- l.acquireNamed(context.Background(), []gpuClaim{{Device: "GPU-a", MemMB: 40960}}, func() { close(waiting) })
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("acquireNamed of a share that does not fit did not wait")
	}
	select {
	case err := <-done:
		t.Fatalf("acquireNamed returned %v while the share did not fit", err)
	case <-time.After(20 * time.Millisecond):
	}
	l.release(first)
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("acquireNamed after the release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("acquireNamed did not return after the release")
	}
}

func TestGPULedger_AcquireNamedAllOrNone(t *testing.T) {
	l := shareLedger()
	if err := l.hold(whole("GPU-b")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	// GPU-a fits, GPU-b conflicts: nothing is marked.
	err := l.acquireNamed(ctx, []gpuClaim{{Device: "GPU-a", MemMB: 1024}, {Device: "GPU-b", MemMB: 1024}}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquireNamed = %v, want a timeout", err)
	}
	if err := l.hold(whole("GPU-a")); err != nil {
		t.Errorf("GPU-a after the refused pair: %v, want it free", err)
	}
}

func TestGPULedger_UnknownDeviceNoWait(t *testing.T) {
	tests := []struct {
		name   string
		claims []gpuClaim
		want   string
	}{
		{"unknown device", whole("GPU-z"), "not in this worker's inventory"},
		{"device named twice", []gpuClaim{{Device: "GPU-a", MemMB: 1}, {Device: "GPU-a", MemMB: 1}}, "named twice"},
		{"share larger than the device", []gpuClaim{{Device: "GPU-b", MemMB: 49153}}, "larger than the device"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := shareLedger()
			// Even with everything held, a permanent error comes at once.
			if err := l.hold(whole("GPU-a", "GPU-b")); err != nil {
				t.Fatal(err)
			}
			waited := false
			err := l.acquireNamed(context.Background(), tt.claims, func() { waited = true })
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("acquireNamed = %v, want %q", err, tt.want)
			}
			if waited {
				t.Error("acquireNamed waited on a permanent error")
			}
		})
	}
}

func TestGPULedger_ReleaseSubtractsOnlyItsShare(t *testing.T) {
	l := shareLedger()
	a := []gpuClaim{{Device: "GPU-a", MemMB: 61440}}
	b := []gpuClaim{{Device: "GPU-a", MemMB: 30720}}
	if err := l.hold(a); err != nil {
		t.Fatal(err)
	}
	if err := l.hold(b); err != nil {
		t.Fatal(err)
	}
	l.release(a)
	// b's 30720 stay: 67584 fit, 67585 do not.
	if err := l.hold([]gpuClaim{{Device: "GPU-a", MemMB: 67585}}); err == nil {
		t.Error("a share above the room left by b was granted")
	}
	if err := l.hold([]gpuClaim{{Device: "GPU-a", MemMB: 67584}}); err != nil {
		t.Errorf("a share of the room left by b: %v", err)
	}
	// Still shared: no whole claim.
	if err := l.hold(whole("GPU-a")); err == nil {
		t.Error("whole claim on a device still shared was granted")
	}
}
