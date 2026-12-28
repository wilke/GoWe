package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/me/gowe/internal/queuepause"
	"github.com/me/gowe/pkg/model"
)

// Wait reasons of a QUEUED batch worker task, as the active tasks list shows
// them (ListActiveTasks, model.ActiveTaskEntry.WaitReason). They are
// computed when the list is read from the online batch (not service-mode)
// workers of the task's group, with CheckoutTask's group and label rules
// (model.AcceptedSets) and its total-capacity bounds (cores, RAM, GPU
// count), and name only the task's own group, labels and requests.
const (
	batchWaitNoWorker      = "no online batch worker in group %q"
	batchWaitNoLabels      = "no online worker in group %q has label(s) %s"
	batchWaitLabelsElse    = "the online workers of group %q with label(s) %s are exclusive to other labels"
	batchWaitOnlyExclusive = "only exclusive workers are online in group %q; the task requires no labels"
	// %s: the set of workers, batchWaitWho.
	batchWaitNoCores = "no %s has %d cores"
	batchWaitNoRam   = "no %s has %d MiB"
	batchWaitNoGPUs  = "no %s can give a task %d GPU(s)"
)

// batchRequest is what a task asks of a worker's total capacity, read from
// its scalar hints: cores, RAM (MiB) and the GPU count (GPUCount).
type batchRequest struct {
	cores, ramMB, gpus int64
}

// batchWait is a QUEUED batch worker task of an active tasks page whose wait
// reason is to be computed: its entry's index, its group ("default" for
// none), its required labels (canonical) and its request.
type batchWait struct {
	idx    int
	group  string
	labels string
	req    batchRequest
}

// batchWaitWorker is an online batch worker as the wait reasons see it: its
// labels and the stored capacity columns (model.Worker's effective
// capacity and GPU capacity, as CheckoutTask computes them).
type batchWaitWorker struct {
	route, exclusive []string
	w                model.Worker
}

// fillBatchWaitReasons sets the wait reason of every entry of waits, from
// one read (in tx) of the online batch workers of their groups.
func fillBatchWaitReasons(ctx context.Context, tx *sqlTx, entries []model.ActiveTaskEntry, waits []batchWait) error {
	settings, err := listServerSettings(ctx, tx, queuepause.KeyPrefix)
	if err != nil {
		return err
	}
	pause := queuepause.Parse(settings)
	var groups []string
	for _, w := range waits {
		if !slices.Contains(groups, w.group) {
			groups = append(groups, w.group)
		}
	}
	args := make([]any, len(groups))
	for i, g := range groups {
		args[i] = g
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT worker_group, route_labels, exclusive_labels, max_cpus, max_mem_mb, host_id, host_cpus, host_mem_mb, gpu_enabled, gpus, paused
		 FROM workers
		 WHERE service_mode = 0 AND state = 'online'
		   AND worker_group IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(groups)), ", ")+`)`, args...)
	if err != nil {
		return fmt.Errorf("list workers: %w", err)
	}
	defer rows.Close()
	byGroup := map[string][]batchWaitWorker{}
	for rows.Next() {
		var group, hostID string
		var route, exclusive, gpus sql.NullString
		var maxCPUs, maxMem, hostCPUs, hostMem sql.NullInt64
		var gpuEnabled, paused bool
		if err := rows.Scan(&group, &route, &exclusive, &maxCPUs, &maxMem, &hostID, &hostCPUs, &hostMem, &gpuEnabled, &gpus, &paused); err != nil {
			return fmt.Errorf("list workers: scan: %w", err)
		}
		var ww batchWaitWorker
		// An undecodable list: CheckoutTask hands that worker nothing.
		if route.Valid && route.String != "" && json.Unmarshal([]byte(route.String), &ww.route) != nil {
			continue
		}
		if exclusive.Valid && exclusive.String != "" && json.Unmarshal([]byte(exclusive.String), &ww.exclusive) != nil {
			continue
		}
		ww.w.HostID, ww.w.GPUEnabled, ww.w.Paused = hostID, gpuEnabled, paused
		if maxCPUs.Valid {
			v := int(maxCPUs.Int64)
			ww.w.MaxCPUs = &v
		}
		if hostCPUs.Valid {
			v := int(hostCPUs.Int64)
			ww.w.HostCPUs = &v
		}
		if maxMem.Valid {
			ww.w.MaxMemMB = &maxMem.Int64
		}
		if hostMem.Valid {
			ww.w.HostMemMB = &hostMem.Int64
		}
		// An undecodable inventory is an unknown GPU capacity, as in
		// CheckoutTask.
		if gpus.Valid && gpus.String != "" && json.Unmarshal([]byte(gpus.String), &ww.w.GPUs) != nil {
			ww.w.GPUs = nil
		}
		byGroup[group] = append(byGroup[group], ww)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list workers: %w", err)
	}
	for _, w := range waits {
		reason := queuePauseReason(pause, w.group)
		if reason == "" {
			reason = pausedBatchWaitReason(w.group, w.labels, w.req, byGroup[w.group])
		}
		entries[w.idx].WaitReason = reason
	}
	return nil
}

// pausedBatchWaitReason is batchWaitReason of the workers that are not
// paused. When those cannot take the task, a cause that also holds with the
// paused workers is named, else that the workers are paused.
func pausedBatchWaitReason(group, taskLabels string, req batchRequest, workers []batchWaitWorker) string {
	active := slices.DeleteFunc(slices.Clone(workers), func(ww batchWaitWorker) bool { return ww.w.Paused })
	if len(active) == 0 && len(workers) > 0 {
		return fmt.Sprintf(waitWorkersPaused, group)
	}
	reason := batchWaitReason(group, taskLabels, req, active)
	if reason == "" || len(active) == len(workers) {
		return reason
	}
	if reason = batchWaitReason(group, taskLabels, req, workers); reason != "" {
		return reason
	}
	return fmt.Sprintf(waitTakeWorkerPaused, group)
}

// batchGPULimit is the largest GPU count CheckoutTask gives a batch worker's
// task: none without GPUs, one with an unknown capacity, else the inventory.
func batchGPULimit(w *model.Worker) int64 {
	if !w.GPUEnabled {
		return 0
	}
	if c := w.GPUCapacity(); c != nil {
		return int64(*c)
	}
	return 1
}

// batchWaitReason names the first cause that leaves no online batch worker
// of the group able to take a task with the required labels taskLabels and
// the request req: no worker, none with the labels (or those with them
// exclusive to others), only exclusive workers for a task without labels,
// then, among the workers that accept the labels, none whose total cores,
// RAM or GPU count fits the request (one dimension at a time; nil
// capacity fits, as in CheckoutTask). "" when no such cause is seen (the
// task may wait for free capacity or a poll: nothing is claimed).
//
// Left out, because the page reads only scalar hints: the container runtime
// (a task's image may also be named by its _docker_image input), host
// tools, Shock fetches, prestage datasets and GPU sharing.
func batchWaitReason(group, taskLabels string, req batchRequest, workers []batchWaitWorker) string {
	if len(workers) == 0 {
		return fmt.Sprintf(batchWaitNoWorker, group)
	}
	var accepting []*model.Worker
	for i := range workers {
		if model.LabelsAccepted(taskLabels, workers[i].route, workers[i].exclusive) {
			accepting = append(accepting, &workers[i].w)
		}
	}
	if len(accepting) == 0 {
		if taskLabels == "" {
			return fmt.Sprintf(batchWaitOnlyExclusive, group)
		}
		want := model.LabelSet(taskLabels)
		text := strings.Join(want, ", ")
		for _, w := range workers {
			if len(model.MissingLabels(strings.Join(w.route, ","), want)) == 0 {
				return fmt.Sprintf(batchWaitLabelsElse, group, text)
			}
		}
		return fmt.Sprintf(batchWaitNoLabels, group, text)
	}
	who := fmt.Sprintf("online batch worker in group %q", group)
	if taskLabels != "" {
		who = fmt.Sprintf("online worker in group %q with label(s) %s", group, strings.Join(model.LabelSet(taskLabels), ", "))
	}
	fits := func(ok func(w *model.Worker) bool) bool { return slices.ContainsFunc(accepting, ok) }
	if req.cores > 0 && !fits(func(w *model.Worker) bool {
		c := w.EffectiveMaxCPUs()
		return c == nil || int64(*c) >= req.cores
	}) {
		return fmt.Sprintf(batchWaitNoCores, who, req.cores)
	}
	if req.ramMB > 0 && !fits(func(w *model.Worker) bool {
		m := w.EffectiveMaxMemMB()
		return m == nil || *m >= req.ramMB
	}) {
		return fmt.Sprintf(batchWaitNoRam, who, req.ramMB)
	}
	if req.gpus > 0 && !fits(func(w *model.Worker) bool { return batchGPULimit(w) >= req.gpus }) {
		return fmt.Sprintf(batchWaitNoGPUs, who, req.gpus)
	}
	return ""
}
