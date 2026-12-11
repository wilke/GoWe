package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// A QUEUED service gets a wait reason in the services list (#408), checked
// in order: workers of its group, prestage datasets, GPU sharing, slots,
// GPUs that fit.
func TestListServices_WaitReason(t *testing.T) {
	const card = int64(143771)
	tests := []struct {
		name string
		seed func(t *testing.T, st *SQLStore)
		task func() *model.Task
		want string
	}{
		{
			name: "no worker in the group",
			seed: func(t *testing.T, st *SQLStore) {},
			task: func() *model.Task { return svcQueued("svc", true, 0, 0, time.Minute) },
			want: fmt.Sprintf(waitNoWorker, svcGroup),
		},
		{
			name: "offline and batch workers do not count",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_off", true, func(w *model.Worker) { w.State = model.WorkerStateOffline }))
				mustCreateWorker(t, st, svcWorker("wrk_batch", false, nil))
			},
			task: func() *model.Task { return svcQueued("svc", true, 0, 0, time.Minute) },
			want: fmt.Sprintf(waitNoWorker, svcGroup),
		},
		{
			name: "no worker with the prestage dataset",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_a", true, func(w *model.Worker) {
					w.Datasets = map[string]string{"other": "/data/other"}
				}))
			},
			task: func() *model.Task {
				tk := svcQueued("svc", true, 0, 0, time.Minute)
				tk.RuntimeHints.RequiredDatasets = []model.DatasetRequirement{
					{ID: "weights", Mode: "prestage"}, {ID: "cached", Mode: "cache"}}
				return tk
			},
			want: fmt.Sprintf(waitNoDataset, svcGroup, "weights"),
		},
		{
			name: "gpu_memory but no sharing worker",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_a", true, oneGPU))
			},
			task: func() *model.Task { return shareTask("svc", 1, 8192, time.Minute) },
			want: fmt.Sprintf(waitNoShare, svcGroup),
		},
		{
			name: "no free slot",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, shareWorker("wrk_a", []int64{card}, func(w *model.Worker) { w.Slots = intP(1) }))
				seedRunningService(t, st, "run1", "wrk_a", 1, []model.GPUAssignment{{UUID: "GPU-0", MemMB: 8192}})
			},
			task: func() *model.Task { return shareTask("svc", 1, 8192, time.Minute) },
			want: fmt.Sprintf(waitNoSlot, svcGroup),
		},
		{
			name: "share does not fit the free memory",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, shareWorker("wrk_a", []int64{card}, func(w *model.Worker) { w.Slots = intP(4) }))
				seedRunningService(t, st, "run1", "wrk_a", 1, []model.GPUAssignment{{UUID: "GPU-0", MemMB: 16 * gib}})
			},
			task: func() *model.Task { return shareTask("svc", 1, 130*gib, time.Minute) },
			want: fmt.Sprintf(waitNoMemory, 130*gib, card-model.GPUShareReserveMB-16*gib),
		},
		{
			name: "two shares do not fit",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, shareWorker("wrk_a", []int64{card, 20 * gib}, nil))
			},
			task: func() *model.Task { return shareTask("svc", 2, 40*gib, time.Minute) },
			want: fmt.Sprintf(waitNoMemoryK, 2, 40*gib, card-model.GPUShareReserveMB),
		},
		{
			name: "share while every GPU is held whole",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, shareWorker("wrk_a", []int64{card}, nil))
				seedRunningService(t, st, "run1", "wrk_a", 1, []model.GPUAssignment{{UUID: "GPU-0"}})
			},
			task: func() *model.Task { return shareTask("svc", 1, 8192, time.Minute) },
			want: waitAllWhole,
		},
		{
			name: "whole GPU while the only card is shared",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, shareWorker("wrk_a", []int64{card}, nil))
				seedRunningService(t, st, "run1", "wrk_a", 1, []model.GPUAssignment{{UUID: "GPU-0", MemMB: 8192}})
			},
			task: func() *model.Task { return shareTask("svc", 1, 0, time.Minute) },
			want: fmt.Sprintf(waitNoWhole, 1),
		},
		{
			name: "whole GPU on a count row in use",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_a", true, func(w *model.Worker) { oneGPU(w); w.HostID = "host-1" }))
				seedRunningService(t, st, "run1", "wrk_a", 1, nil)
			},
			task: func() *model.Task { return svcQueued("svc", true, 0, 1, time.Minute) },
			want: fmt.Sprintf(waitNoWhole, 1),
		},
		{
			name: "everything fits: no cause found",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, shareWorker("wrk_a", []int64{card}, nil))
			},
			task: func() *model.Task { return shareTask("svc", 1, 8192, time.Minute) },
			want: waitUnknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			tt.seed(t, st)
			mustCreateTask(t, st, tt.task())
			got, err := st.ListServices(context.Background(), model.ServiceListOptions{})
			if err != nil {
				t.Fatalf("ListServices: %v", err)
			}
			var reason, found = "", false
			for _, e := range got {
				if e.TaskID == "svc" {
					reason, found = e.Reason, true
				} else if e.Reason != "" {
					t.Errorf("running entry %s has reason %q, want none", e.TaskID, e.Reason)
				}
			}
			if !found {
				t.Fatalf("svc not listed: %s", listIDs(got))
			}
			if reason != tt.want {
				t.Errorf("reason = %q, want %q", reason, tt.want)
			}
		})
	}
}
