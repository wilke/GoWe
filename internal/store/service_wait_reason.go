package store

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/me/gowe/internal/queuepause"
	"github.com/me/gowe/pkg/model"
)

// Wait reasons of a QUEUED service task, as the services list shows them
// (ListServices, model.ServiceListEntry.Reason). They are computed when the
// list is read, from the online service-mode workers of the task's group,
// their running tasks and CheckoutTask's own GPU accounting (gpuDeviceUsage /
// gpuDevicePlan for a share row, the count rule with overlappingServiceGPUs
// otherwise), and name only the task's own group, datasets and GPU figures.
// Each text describes exactly the set of workers it was computed on (%s: a
// set as serviceWaitReason describes it); "the workers that could take it"
// are those left after every filter but the free GPUs.
const (
	waitNoWorker   = "no online service-mode worker in group %q"
	waitNoDataset  = "no online service-mode worker of group %q has dataset(s) %s"
	waitNoFetch    = "no %s can fetch a container image from Shock host %q"
	waitNoFetchSq  = "no %s can fetch squashfs data from Shock host %q"
	waitNoShare    = "declares gpu_memory but no %s shares GPUs (--gpu-share)"
	waitNoCapacity = "no %s has %d usable GPU(s)"
	waitNoSlot     = "no %s has a free slot"
	waitNoWhole    = "no worker that could take it has %d free whole GPU(s)"
	waitNoMemory   = "no GPU of the workers that could take it has %d MiB free for the share (largest free: %d MiB)"
	waitNoMemoryK  = "no worker that could take it has %d GPUs with %d MiB free each for the share (largest free: %d MiB)"
	waitAllWhole   = "every GPU of the workers that could take it is held whole"
	waitNoShareGPU = "no GPU of the workers that could take it can take a %d MiB share"
	// waitNeutral: no blocking cause found (the task may simply not have
	// been polled for yet); it claims nothing.
	waitNeutral = "waiting for a worker"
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
	pause, err := queuepause.Load(ctx, s)
	if err != nil {
		return err
	}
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
		if e.Reason = queuePauseReason(pause, wt.group); e.Reason != "" {
			continue
		}
		if e.Reason, err = pausedServiceWaitReason(wt, byGroup[wt.group], gpuOf); err != nil {
			return err
		}
	}
	return nil
}

// pausedServiceWaitReason is serviceWaitReason of the workers that are not
// paused. When those cannot take the service, a cause that also holds with
// the paused workers is named, else that the workers are paused.
func pausedServiceWaitReason(wt serviceWait, workers []*waitWorker, gpuOf func(*waitWorker) error) (string, error) {
	active := slices.DeleteFunc(slices.Clone(workers), func(ww *waitWorker) bool { return ww.w.Paused })
	if len(active) == 0 && len(workers) > 0 {
		return fmt.Sprintf(waitWorkersPaused, wt.group), nil
	}
	reason, err := serviceWaitReason(wt, active, gpuOf)
	if err != nil || reason == waitNeutral || len(active) == len(workers) {
		return reason, err
	}
	reason, err = serviceWaitReason(wt, workers, gpuOf)
	if err != nil || reason != waitNeutral {
		return reason, err
	}
	return fmt.Sprintf(waitTakeWorkerPaused, wt.group), nil
}

// gpuCapacity is how many GPUs CheckoutTask could ever give a task declaring
// memMB MiB per GPU (0: whole devices) on worker w (service mode): 0 without
// GPUs or with an unknown capacity, the inventory size otherwise, and for a
// share (memMB > 0) only on a share row.
func gpuCapacity(w *model.Worker, memMB int64) int {
	gpuCap := w.GPUCapacity()
	if !w.GPUEnabled || gpuCap == nil {
		return 0
	}
	if memMB > 0 && !isGPUShareRow(w.GPUShare, w.ServiceMode, w.GPUEnabled, gpuCap, w.HostID, w.GPUs) {
		return 0
	}
	return *gpuCap
}

// serviceWaitReason is the wait reason of one queued service. It narrows
// the online service-mode workers of its group step by step (prestage
// datasets, a Shock image's host, fetch datasets' host, GPU sharing for a gpu_memory service, GPU
// capacity, a free slot) and names the first step that leaves none, describing exactly the
// set that step looked at; then the GPUs free on what is left. When nothing
// blocks it, the neutral waitNeutral.
func serviceWaitReason(wt serviceWait, cands []*waitWorker, gpuOf func(*waitWorker) error) (string, error) {
	h := wt.hints
	if len(cands) == 0 {
		return fmt.Sprintf(waitNoWorker, wt.group), nil
	}
	// The set described: prefix + "online service-mode worker of group g"
	// + " with " + the qualifiers met so far.
	prefix := ""
	var quals []string
	desc := func() string {
		d := prefix + fmt.Sprintf("online service-mode worker of group %q", wt.group)
		if len(quals) > 0 {
			d += " with " + strings.Join(quals, " and ")
		}
		return d
	}
	keep := func(ok func(*waitWorker) bool) []*waitWorker {
		var out []*waitWorker
		for _, ww := range cands {
			if ok(ww) {
				out = append(out, ww)
			}
		}
		return out
	}

	var prestage []string
	for _, req := range h.RequiredDatasets {
		if req.Mode == "prestage" {
			prestage = append(prestage, req.ID)
		}
	}
	if len(prestage) > 0 {
		cands = keep(func(ww *waitWorker) bool {
			for _, id := range prestage {
				if _, has := ww.w.Datasets[id]; !has {
					return false
				}
			}
			return true
		})
		if len(cands) == 0 {
			return fmt.Sprintf(waitNoDataset, wt.group, strings.Join(prestage, ", ")), nil
		}
		quals = append(quals, "dataset(s) "+strings.Join(prestage, ", "))
	}
	if img := h.Image; img != nil {
		cands = keep(func(ww *waitWorker) bool { return ww.w.CanFetchImageFrom(img.Host) })
		if len(cands) == 0 {
			return fmt.Sprintf(waitNoFetch, desc(), img.Host), nil
		}
		quals = append(quals, fmt.Sprintf("Shock host %q", img.Host))
	}
	if h.NeedsSquashFS {
		host := h.ArtifactHost
		cands = keep(func(ww *waitWorker) bool { return ww.w.CanFetchArtifact(model.ArtifactFormatSquashFS, host) })
		if len(cands) == 0 {
			return fmt.Sprintf(waitNoFetchSq, desc(), host), nil
		}
		quals = append(quals, fmt.Sprintf("squashfs from Shock host %q", host))
	}
	memMB := h.GPUMemoryMB
	if memMB > 0 {
		cands = keep(func(ww *waitWorker) bool { return ww.w.GPUShare })
		if len(cands) == 0 {
			return fmt.Sprintf(waitNoShare, desc()), nil
		}
		prefix = "GPU-sharing "
	}
	k := h.GPUCount()
	if k > 0 {
		cands = keep(func(ww *waitWorker) bool { return gpuCapacity(ww.w, memMB) >= k })
		if len(cands) == 0 {
			return fmt.Sprintf(waitNoCapacity, desc(), k), nil
		}
		quals = append(quals, fmt.Sprintf("%d usable GPU(s)", k))
	}
	cands = keep((*waitWorker).hasFreeSlot)
	if len(cands) == 0 {
		return fmt.Sprintf(waitNoSlot, desc()), nil
	}
	if k <= 0 {
		return waitNeutral, nil
	}

	// GPUs free now on the workers that could take it (every one has the
	// capacity; a share always runs on a share row, which has a plan).
	largest, shareable, allExclusive := int64(-1), false, true
	for _, ww := range cands {
		if err := gpuOf(ww); err != nil {
			return "", err
		}
		if ww.plan == nil {
			if memMB == 0 && int64(k) <= ww.freeGPUs {
				return waitNeutral, nil
			}
			continue
		}
		if ww.plan.assign(k, memMB) != nil {
			return waitNeutral, nil
		}
		for _, d := range ww.plan.devs {
			if !d.exclusive {
				allExclusive = false
			}
			if d.shareable() {
				shareable = true
				largest = max(largest, d.shareFree())
			}
		}
	}
	switch {
	case memMB == 0:
		return fmt.Sprintf(waitNoWhole, k), nil
	case !shareable && allExclusive:
		return waitAllWhole, nil
	case !shareable:
		return fmt.Sprintf(waitNoShareGPU, memMB), nil
	}
	largest = max(largest, 0) // over-committed devices
	if k == 1 {
		return fmt.Sprintf(waitNoMemory, memMB, largest), nil
	}
	return fmt.Sprintf(waitNoMemoryK, k, memMB, largest), nil
}
