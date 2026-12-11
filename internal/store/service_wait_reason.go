package store

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/me/gowe/pkg/model"
)

// Wait reasons of a QUEUED service task, as the services list shows them
// (ListServices, model.ServiceListEntry.Reason). They are computed when the
// list is read, from the online service-mode workers of the task's group,
// their running tasks and CheckoutTask's own GPU accounting (gpuDeviceUsage /
// gpuDevicePlan for a share row, the count rule with overlappingServiceGPUs
// otherwise), and name only the task's own group, datasets and GPU figures.
const (
	waitNoWorker  = "no online service-mode worker in group %q"
	waitNoDataset = "no online service-mode worker of group %q has dataset(s) %s"
	waitNoShare   = "declares gpu_memory but no online worker of group %q shares GPUs (--gpu-share)"
	waitNoSlot    = "every online service-mode worker of group %q is full (no free slot)"
	waitNoWhole   = "no free whole GPU (needs %d)"
	waitNoMemory  = "no GPU has %d MiB free for the share (largest free: %d MiB)"
	waitNoMemoryK = "fewer than %d GPUs have %d MiB free each for the share (largest free: %d MiB)"
	waitAllWhole  = "no GPU can take a share (every shared GPU of the group is held whole)"
	// waitUnknown: none of the causes above was found; the checkout has
	// other gates (cores, memory, container runtime, the submission's state)
	// this list does not repeat.
	waitUnknown = "no worker can take it now"
)

// serviceWait is a QUEUED service task of a services list page whose wait
// reason is to be computed: its entry's index and its runtime hints.
type serviceWait struct {
	idx   int
	group string
	hints *model.RuntimeHints
}

// isGPUShareRow is the share-row predicate of CheckoutTask: a gpu_share
// service-mode GPU worker with a known GPU capacity, a host id and an
// inventory of unique non-empty UUIDs.
func isGPUShareRow(gpuShare, serviceMode, gpuEnabled bool, gpuCap *int, hostID string, gpus []model.GPUInfo) bool {
	return gpuShare && serviceMode && gpuEnabled && gpuCap != nil && hostID != "" && uniqueNonEmptyUUIDs(gpus)
}

// waitWorker is an online service-mode worker as the wait reasons see it.
type waitWorker struct {
	w       *model.Worker
	running int64 // RUNNING tasks it holds
	charged int64 // GPUs charged to them
	// GPU accounting, computed at most once (gpuDone).
	gpuDone  bool
	plan     *gpuDevicePlan // share row only
	freeGPUs int64          // count rule only
}

// hasFreeSlot: the worker reported no slots, or holds fewer RUNNING tasks.
func (ww *waitWorker) hasFreeSlot() bool {
	return ww.w.Slots == nil || ww.running < int64(*ww.w.Slots)
}

// serviceWaitReasons sets the Reason of every entry of waits that has none
// (best effort: an error is logged and leaves the reasons empty). Its cost is
// bounded by the workers of the groups involved: one worker query, one
// running-task query and, only for GPU services, CheckoutTask's GPU
// accounting once per worker.
func (s *SQLStore) serviceWaitReasons(ctx context.Context, out []model.ServiceListEntry, waits []serviceWait) {
	if len(waits) == 0 {
		return
	}
	if err := s.fillServiceWaitReasons(ctx, out, waits); err != nil {
		s.logger.Warn("list services: wait reasons not computed", "error", err)
	}
}

func (s *SQLStore) fillServiceWaitReasons(ctx context.Context, out []model.ServiceListEntry, waits []serviceWait) error {
	groupSet := map[string]bool{}
	for _, w := range waits {
		groupSet[w.group] = true
	}
	groups := make([]string, 0, len(groupSet))
	for g := range groupSet {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(groups)), ", ")
	args := make([]any, len(groups))
	for i, g := range groups {
		args[i] = g
	}
	workers, err := s.listWorkers(ctx,
		`WHERE service_mode = 1 AND state = 'online' AND worker_group IN (`+marks+`)`, args...)
	if err != nil {
		return fmt.Errorf("list workers: %w", err)
	}
	byGroup := map[string][]*waitWorker{}
	byID := map[string]*waitWorker{}
	for _, w := range workers {
		ww := &waitWorker{w: w}
		byGroup[w.Group] = append(byGroup[w.Group], ww)
		byID[w.ID] = ww
	}
	if len(byID) > 0 {
		ids := make([]any, 0, len(byID))
		for id := range byID {
			ids = append(ids, id)
		}
		rows, err := s.db.QueryContext(ctx,
			`SELECT external_id, COUNT(*), CAST(COALESCE(SUM(charged_gpus), 0) AS BIGINT) FROM tasks
			 WHERE state = 'RUNNING' AND executor_type = 'worker'
			   AND external_id IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ")+`)
			 GROUP BY external_id`, ids...)
		if err != nil {
			return fmt.Errorf("count running tasks: %w", err)
		}
		for rows.Next() {
			var id string
			var n, gpus int64
			if err := rows.Scan(&id, &n, &gpus); err != nil {
				rows.Close()
				return fmt.Errorf("count running tasks: scan: %w", err)
			}
			if ww := byID[id]; ww != nil {
				ww.running, ww.charged = n, gpus
			}
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("count running tasks: %w", err)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("count running tasks: %w", err)
		}
	}

	// The GPU accounting needs a transaction (CheckoutTask's helpers); it is
	// begun only once a GPU service reaches that step, and only read.
	var tx *sqlTx
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	gpuOf := func(ww *waitWorker) error {
		if ww.gpuDone {
			return nil
		}
		if tx == nil {
			if tx, err = s.db.BeginTx(ctx, nil); err != nil {
				tx = nil
				return fmt.Errorf("begin tx: %w", err)
			}
		}
		w := ww.w
		gpuCap := w.GPUCapacity()
		switch {
		case !w.GPUEnabled || gpuCap == nil:
			// CheckoutTask gives a service-mode worker of unknown capacity
			// no GPU task.
		case isGPUShareRow(w.GPUShare, w.ServiceMode, w.GPUEnabled, gpuCap, w.HostID, w.GPUs):
			if ww.plan, err = s.gpuDeviceUsage(ctx, tx, w.ID, w.HostID, w.GPUs); err != nil {
				return err
			}
		default:
			var host int64
			if w.HostID != "" {
				if host, err = s.overlappingServiceGPUs(ctx, tx, w.ID, w.HostID, w.GPUs); err != nil {
					return err
				}
			}
			ww.freeGPUs = int64(*gpuCap) - ww.charged - host
		}
		ww.gpuDone = true
		return nil
	}

	for _, wt := range waits {
		e := &out[wt.idx]
		if e.Reason != "" {
			continue
		}
		reason, err := serviceWaitReason(wt, byGroup[wt.group], gpuOf)
		if err != nil {
			return err
		}
		e.Reason = reason
	}
	return nil
}

// serviceWaitReason is the wait reason of one queued service, checking in
// order: online service-mode workers of its group, prestage datasets, GPU
// sharing for a gpu_memory service, a free slot, GPUs that fit.
func serviceWaitReason(wt serviceWait, cands []*waitWorker, gpuOf func(*waitWorker) error) (string, error) {
	h := wt.hints
	if len(cands) == 0 {
		return fmt.Sprintf(waitNoWorker, wt.group), nil
	}
	var prestage []string
	for _, req := range h.RequiredDatasets {
		if req.Mode == "prestage" {
			prestage = append(prestage, req.ID)
		}
	}
	if len(prestage) > 0 {
		var keep []*waitWorker
		for _, ww := range cands {
			ok := true
			for _, id := range prestage {
				if _, has := ww.w.Datasets[id]; !has {
					ok = false
					break
				}
			}
			if ok {
				keep = append(keep, ww)
			}
		}
		if len(keep) == 0 {
			return fmt.Sprintf(waitNoDataset, wt.group, strings.Join(prestage, ", ")), nil
		}
		cands = keep
	}
	memMB := h.GPUMemoryMB
	if memMB > 0 {
		var keep []*waitWorker
		for _, ww := range cands {
			if ww.w.GPUShare {
				keep = append(keep, ww)
			}
		}
		if len(keep) == 0 {
			return fmt.Sprintf(waitNoShare, wt.group), nil
		}
		cands = keep
	}
	var free []*waitWorker
	for _, ww := range cands {
		if ww.hasFreeSlot() {
			free = append(free, ww)
		}
	}
	if len(free) == 0 {
		return fmt.Sprintf(waitNoSlot, wt.group), nil
	}
	k := h.GPUCount()
	if k <= 0 {
		return waitUnknown, nil
	}
	largest, shareable, shareRows := int64(-1), false, false
	for _, ww := range free {
		if err := gpuOf(ww); err != nil {
			return "", err
		}
		if ww.plan != nil {
			if ww.plan.assign(k, memMB) != nil {
				return waitUnknown, nil
			}
			shareRows = true
			for _, d := range ww.plan.devs {
				if d.shareable() {
					shareable = true
					if f := d.shareFree(); f > largest {
						largest = f
					}
				}
			}
			continue
		}
		// Count rule (never a gpu_memory service: CheckoutTask places those
		// only on a share row).
		if memMB == 0 && ww.w.GPUEnabled && ww.w.GPUCapacity() != nil &&
			int64(k) <= int64(*ww.w.GPUCapacity()) && int64(k) <= ww.freeGPUs {
			return waitUnknown, nil
		}
	}
	switch {
	case memMB == 0:
		return fmt.Sprintf(waitNoWhole, k), nil
	case !shareRows:
		return waitUnknown, nil
	case !shareable:
		return waitAllWhole, nil
	}
	if largest < 0 { // over-committed devices
		largest = 0
	}
	if k == 1 {
		return fmt.Sprintf(waitNoMemory, memMB, largest), nil
	}
	return fmt.Sprintf(waitNoMemoryK, k, memMB, largest), nil
}
