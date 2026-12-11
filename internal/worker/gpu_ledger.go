package worker

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/me/gowe/pkg/model"
)

// gpuLedger hands out the GPU devices of a worker that runs several tasks at
// once. A device is held either whole by one task (exclusive), or in shares
// of declared memory by several services (gowe:Execution.gpu_memory on a
// --gpu-share worker) whose shares together fit the device's total memory.
// The server already keeps the GPUs charged to a worker's running tasks
// within its inventory (and, on a --gpu-share row, names the devices and
// shares); the ledger picks or follows which devices a task gets, and makes a
// task wait when the server released a charge before the process holding the
// device ended.
//
// The ledger always supports both kinds of hold, whatever --gpu-share says:
// a service shared before a restart is taken up (hold) also when the flag
// was forgotten. The flag decides only what the worker reports and which new
// tasks it accepts (taskGPU).
type gpuLedger struct {
	mu      sync.Mutex
	devices []ledgerDevice // in inventory order
	changed chan struct{}  // closed (and replaced) on every release
}

// ledgerDevice is one device of the ledger and its holds.
type ledgerDevice struct {
	id        string // gpuDeviceID
	totalMB   int64  // memory.total from the inventory (0 = unknown: never shared)
	exclusive bool   // held whole by one task
	sharedMB  int64  // sum of the shares held on it
	shares    int    // number of shares held on it
}

// free reports whether the device has no hold of any kind.
func (d *ledgerDevice) free() bool {
	return !d.exclusive && d.shares == 0
}

// gpuClaim is one device a task holds: whole (MemMB 0) or a share of MemMB
// MiB.
type gpuClaim struct {
	Device string
	MemMB  int64
}

// newGPULedger returns a ledger over the devices of inventory (see
// gpuDeviceID), all free.
func newGPULedger(inventory []model.GPUInfo) *gpuLedger {
	devs := make([]ledgerDevice, len(inventory))
	for i, g := range inventory {
		devs[i] = ledgerDevice{id: gpuDeviceID(g), totalMB: g.MemTotalMB}
	}
	return &gpuLedger{devices: devs, changed: make(chan struct{})}
}

// gpuDeviceID is the identifier passed to tools for a GPU: its UUID when the
// inventory has one (stable whatever the device numbering), else its
// nvidia-smi index.
func gpuDeviceID(g model.GPUInfo) string {
	if g.UUID != "" {
		return g.UUID
	}
	return strconv.Itoa(g.Index)
}

// size is the number of devices of the ledger.
func (l *gpuLedger) size() int {
	return len(l.devices)
}

// ids returns the device identifiers, in inventory order.
func (l *gpuLedger) ids() []string {
	out := make([]string, len(l.devices))
	for i, d := range l.devices {
		out[i] = d.id
	}
	return out
}

// acquire returns n distinct devices with no hold of any kind (the first ones
// in inventory order) as whole claims and marks them held, blocking until n
// are free or ctx is done (ctx.Err() then). onWait, when not nil, is called
// once, before the first wait. n <= 0 returns nil; n above the number of
// devices is an error, returned at once.
func (l *gpuLedger) acquire(ctx context.Context, n int, onWait func()) ([]gpuClaim, error) {
	if n <= 0 {
		return nil, nil
	}
	if n > len(l.devices) {
		return nil, fmt.Errorf("%d GPUs requested, the worker has %d", n, len(l.devices))
	}
	var got []gpuClaim
	err := l.waitFor(ctx, onWait, func() (bool, error) {
		got = l.takeLocked(n)
		return got != nil, nil
	})
	if err != nil {
		return nil, err
	}
	return got, nil
}

// takeLocked marks and returns the first n free devices as whole claims, or
// returns nil (marking nothing) when fewer than n are free. l.mu must be
// held.
func (l *gpuLedger) takeLocked(n int) []gpuClaim {
	var idx []int
	for i := range l.devices {
		if l.devices[i].free() {
			idx = append(idx, i)
			if len(idx) == n {
				break
			}
		}
	}
	if len(idx) < n {
		return nil
	}
	out := make([]gpuClaim, n)
	for j, i := range idx {
		l.devices[i].exclusive = true
		out[j] = gpuClaim{Device: l.devices[i].id}
	}
	return out
}

// gpuConflictError is a claim that cannot be granted now because of other
// holds (acquireNamed waits, hold fails).
type gpuConflictError string

func (e gpuConflictError) Error() string { return string(e) }

// acquireNamed marks exactly claims held (the devices and shares the server
// assigned), all or none, blocking while another hold conflicts with one of
// them until they fit or ctx is done (ctx.Err() then). onWait, when not nil,
// is called once, before the first wait. An unknown device, a device named
// twice or a share larger than the device is an error returned at once,
// marking nothing.
func (l *gpuLedger) acquireNamed(ctx context.Context, claims []gpuClaim, onWait func()) error {
	if len(claims) == 0 {
		return nil
	}
	return l.waitFor(ctx, onWait, func() (bool, error) {
		err := l.markLocked(claims)
		if _, ok := err.(gpuConflictError); ok {
			return false, nil
		}
		return err == nil, err
	})
}

// hold marks exactly claims held (a service taken up after a worker restart
// keeps the devices and shares it was launched with), all or none, without
// waiting: it fails, marking nothing, when a device is unknown or named
// twice, a share is larger than the device, or another hold conflicts.
// Release them with release.
func (l *gpuLedger) hold(claims []gpuClaim) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.markLocked(claims)
}

// waitFor calls try under l.mu until it reports done or an error, waiting for
// a release between tries; onWait is called once, before the first wait.
func (l *gpuLedger) waitFor(ctx context.Context, onWait func(), try func() (bool, error)) error {
	waited := false
	for {
		l.mu.Lock()
		done, err := try()
		changed := l.changed
		l.mu.Unlock()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if !waited && onWait != nil {
			onWait()
		}
		waited = true
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// markLocked checks claims against the devices and their holds and marks
// them, all or none. A conflict with other holds is a gpuConflictError; any
// other error is permanent. l.mu must be held.
func (l *gpuLedger) markLocked(claims []gpuClaim) error {
	idx := make([]int, len(claims))
	seen := make(map[int]bool, len(claims))
	var conflict error
	for c, cl := range claims {
		i := l.indexLocked(cl.Device)
		switch {
		case i < 0:
			return fmt.Errorf("GPU device %s is not in this worker's inventory", cl.Device)
		case seen[i]:
			return fmt.Errorf("GPU device %s is named twice", cl.Device)
		case cl.MemMB < 0:
			return fmt.Errorf("GPU device %s: negative share %d MiB", cl.Device, cl.MemMB)
		case cl.MemMB > 0 && cl.MemMB > l.devices[i].totalMB:
			return fmt.Errorf("GPU device %s: a share of %d MiB is larger than the device (%d MiB)", cl.Device, cl.MemMB, l.devices[i].totalMB)
		}
		seen[i] = true
		idx[c] = i
		d := &l.devices[i]
		if conflict != nil {
			continue
		}
		switch {
		case cl.MemMB == 0 && !d.free():
			conflict = gpuConflictError(fmt.Sprintf("GPU device %s is already held by another task of this worker", cl.Device))
		case cl.MemMB > 0 && d.exclusive:
			conflict = gpuConflictError(fmt.Sprintf("GPU device %s is held whole by another task of this worker", cl.Device))
		case cl.MemMB > 0 && d.sharedMB+cl.MemMB > d.totalMB:
			conflict = gpuConflictError(fmt.Sprintf("GPU device %s has %d of %d MiB shared already, no room for %d MiB more", cl.Device, d.sharedMB, d.totalMB, cl.MemMB))
		}
	}
	if conflict != nil {
		return conflict
	}
	for c, cl := range claims {
		d := &l.devices[idx[c]]
		if cl.MemMB == 0 {
			d.exclusive = true
		} else {
			d.sharedMB += cl.MemMB
			d.shares++
		}
	}
	return nil
}

// indexLocked is the index of device id, or -1. l.mu must be held.
func (l *gpuLedger) indexLocked(id string) int {
	for i := range l.devices {
		if l.devices[i].id == id {
			return i
		}
	}
	return -1
}

// release returns claims (from acquire, acquireNamed or hold) and wakes the
// waiting acquirers: a whole claim frees its device, a share subtracts
// exactly its own amount. Unknown devices and holds that are not there are
// ignored.
func (l *gpuLedger) release(claims []gpuClaim) {
	if len(claims) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, cl := range claims {
		i := l.indexLocked(cl.Device)
		if i < 0 {
			continue
		}
		d := &l.devices[i]
		if cl.MemMB == 0 {
			d.exclusive = false
			continue
		}
		if d.shares > 0 {
			d.shares--
			d.sharedMB = max(0, d.sharedMB-cl.MemMB)
			if d.shares == 0 {
				d.sharedMB = 0
			}
		}
	}
	close(l.changed)
	l.changed = make(chan struct{})
}

// gpuHold records the devices a task goroutine holds; the goroutine's
// outermost defer releases them (releaseTaskGPUs), before the task's slot.
type gpuHold struct {
	claims []gpuClaim
}

// devices returns the held device identifiers, in claim order (nil when
// nothing is held).
func (h *gpuHold) devices() []string {
	if h == nil || len(h.claims) == 0 {
		return nil
	}
	out := make([]string, len(h.claims))
	for i, c := range h.claims {
		out[i] = c.Device
	}
	return out
}

// memMB is the share held on each device (0: whole devices, or nothing held).
// Shares of one task are equal on every device (taskGPU checks it).
func (h *gpuHold) memMB() int64 {
	if h == nil || len(h.claims) == 0 {
		return 0
	}
	return h.claims[0].MemMB
}

// claimsString renders claims for logs: "GPU-0" for a whole device,
// "GPU-0:24576MiB" for a share.
func claimsString(claims []gpuClaim) string {
	parts := make([]string, len(claims))
	for i, c := range claims {
		if c.MemMB > 0 {
			parts[i] = fmt.Sprintf("%s:%dMiB", c.Device, c.MemMB)
		} else {
			parts[i] = c.Device
		}
	}
	return strings.Join(parts, ",")
}
