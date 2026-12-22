package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// A QUEUED service gets a wait reason in the services list (#408): the first
// filter (workers of its group, prestage datasets, GPU sharing, GPU
// capacity, a free slot, free GPUs) that leaves no worker, describing the
// set it looked at; else the neutral text. Each case is cross-checked
// against CheckoutTask: with a specific reason no online worker of the group
// that would poll (one with a free slot: a full worker does not ask for
// work) gets the task; with the neutral text one does.
func TestListServices_WaitReason(t *testing.T) {
	const card = int64(143771)
	withDataset := func(w *model.Worker) { w.Datasets = map[string]string{"weights": "/data/weights"} }
	needsDataset := func(tk *model.Task) *model.Task {
		tk.RuntimeHints.RequiredDatasets = []model.DatasetRequirement{
			{ID: "weights", Mode: "prestage"}, {ID: "cached", Mode: "cache"}}
		return tk
	}
	grp := fmt.Sprintf("online service-mode worker of group %q", svcGroup)
	const imgHost = "shock.example.org"
	needsImage := func(tk *model.Task) *model.Task {
		tk.RuntimeHints.Image = &model.ImageSpec{Host: imgHost, NodeID: "0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f",
			SHA256: "4c3f1d5e6a7b8c9d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f"}
		return tk
	}
	fetches := func(hosts ...string) func(w *model.Worker) {
		return func(w *model.Worker) { w.ArtifactFetch, w.ShockHosts = boolP(true), hosts }
	}
	needsSquashFS := func(tk *model.Task) *model.Task {
		tk.RuntimeHints.ArtifactHost, tk.RuntimeHints.NeedsSquashFS = imgHost, true
		return tk
	}
	fetchesSquashFS := func(hosts ...string) func(w *model.Worker) {
		return func(w *model.Worker) {
			w.ArtifactFetch, w.ShockHosts, w.ArtifactFormats = boolP(true), hosts, []string{"sif", "squashfs"}
		}
	}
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
			task: func() *model.Task { return needsDataset(svcQueued("svc", true, 0, 0, time.Minute)) },
			want: fmt.Sprintf(waitNoDataset, svcGroup, "weights"),
		},
		{
			name: "Shock image: no worker can fetch from its host",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_old", true, nil))
				mustCreateWorker(t, st, svcWorker("wrk_other", true, fetches("other.example.org")))
			},
			task: func() *model.Task { return needsImage(svcQueued("svc", true, 0, 0, time.Minute)) },
			want: fmt.Sprintf(waitNoFetch, grp, imgHost),
		},
		{
			name: "Shock image: the fetching worker lacks the dataset",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_ds", true, withDataset))
				mustCreateWorker(t, st, svcWorker("wrk_fetch", true, fetches(imgHost)))
			},
			task: func() *model.Task { return needsImage(needsDataset(svcQueued("svc", true, 0, 0, time.Minute))) },
			want: fmt.Sprintf(waitNoFetch, grp+" with dataset(s) weights", imgHost),
		},
		{
			name: "Shock image: the fetching worker has no free slot",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_fetch", true, func(w *model.Worker) { fetches(imgHost)(w); w.Slots = intP(1) }))
				seedRunningOn(t, st, "run1", "wrk_fetch", true, 0, 0)
				mustCreateWorker(t, st, svcWorker("wrk_free", true, func(w *model.Worker) { w.Slots = intP(4) }))
			},
			task: func() *model.Task { return needsImage(svcQueued("svc", true, 0, 0, time.Minute)) },
			want: fmt.Sprintf(waitNoSlot, grp+fmt.Sprintf(" with Shock host %q", imgHost)),
		},
		{
			name: "neutral: a worker can fetch from the image's host",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_old", true, nil))
				mustCreateWorker(t, st, svcWorker("wrk_fetch", true, fetches("other.example.org", imgHost)))
			},
			task: func() *model.Task { return needsImage(svcQueued("svc", true, 0, 0, time.Minute)) },
			want: waitNeutral,
		},
		{
			name: "fetch dataset: an older fetching worker (formats not reported) cannot fetch squashfs",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_old", true, fetches(imgHost)))
			},
			task: func() *model.Task { return needsSquashFS(svcQueued("svc", true, 0, 0, time.Minute)) },
			want: fmt.Sprintf(waitNoFetchSq, grp, imgHost),
		},
		{
			name: "fetch dataset: the squashfs worker is of another host",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_other", true, fetchesSquashFS("other.example.org")))
			},
			task: func() *model.Task { return needsSquashFS(svcQueued("svc", true, 0, 0, time.Minute)) },
			want: fmt.Sprintf(waitNoFetchSq, grp, imgHost),
		},
		{
			name: "fetch dataset: the squashfs worker has no free slot",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_sq", true, func(w *model.Worker) { fetchesSquashFS(imgHost)(w); w.Slots = intP(1) }))
				seedRunningOn(t, st, "run1", "wrk_sq", true, 0, 0)
				mustCreateWorker(t, st, svcWorker("wrk_old", true, func(w *model.Worker) { fetches(imgHost)(w); w.Slots = intP(4) }))
			},
			task: func() *model.Task { return needsSquashFS(svcQueued("svc", true, 0, 0, time.Minute)) },
			want: fmt.Sprintf(waitNoSlot, grp+fmt.Sprintf(" with squashfs from Shock host %q", imgHost)),
		},
		{
			name: "neutral: a worker can fetch squashfs from the host",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_old", true, fetches(imgHost)))
				mustCreateWorker(t, st, svcWorker("wrk_sq", true, fetchesSquashFS("other.example.org", imgHost)))
			},
			task: func() *model.Task { return needsSquashFS(svcQueued("svc", true, 0, 0, time.Minute)) },
			want: waitNeutral,
		},
		{
			name: "gpu_memory but no sharing worker",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_a", true, oneGPU))
			},
			task: func() *model.Task { return shareTask("svc", 1, 8192, time.Minute) },
			want: fmt.Sprintf(waitNoShare, grp),
		},
		{
			name: "mixed: the sharing worker lacks the dataset",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_ds", true, func(w *model.Worker) { oneGPU(w); withDataset(w) }))
				mustCreateWorker(t, st, shareWorker("wrk_sh", []int64{card}, nil))
			},
			task: func() *model.Task { return needsDataset(shareTask("svc", 1, 8192, time.Minute)) },
			want: fmt.Sprintf(waitNoShare, grp+" with dataset(s) weights"),
		},
		{
			name: "mixed: dataset on a full worker, free slots on another",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_ds", true, func(w *model.Worker) { withDataset(w); w.Slots = intP(1) }))
				seedRunningOn(t, st, "run1", "wrk_ds", true, 0, 0)
				mustCreateWorker(t, st, svcWorker("wrk_free", true, func(w *model.Worker) { w.Slots = intP(4) }))
			},
			task: func() *model.Task { return needsDataset(svcQueued("svc", true, 0, 0, time.Minute)) },
			want: fmt.Sprintf(waitNoSlot, grp+" with dataset(s) weights"),
		},
		{
			name: "no free slot on the only sharing worker",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, shareWorker("wrk_a", []int64{card}, func(w *model.Worker) { w.Slots = intP(1) }))
				seedRunningService(t, st, "run1", "wrk_a", 1, []model.GPUAssignment{{UUID: "GPU-0", MemMB: 8192}})
			},
			task: func() *model.Task { return shareTask("svc", 1, 8192, time.Minute) },
			want: fmt.Sprintf(waitNoSlot, "GPU-sharing "+grp+" with 1 usable GPU(s)"),
		},
		{
			name: "capacity: a worker without GPUs",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_cpu", true, nil))
			},
			task: func() *model.Task { return svcQueued("svc", true, 0, 1, time.Minute) },
			want: fmt.Sprintf(waitNoCapacity, grp, 1),
		},
		{
			name: "capacity: two whole GPUs on a one-GPU worker",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_a", true, func(w *model.Worker) { oneGPU(w); w.HostID = "host-1" }))
			},
			task: func() *model.Task { return svcQueued("svc", true, 0, 2, time.Minute) },
			want: fmt.Sprintf(waitNoCapacity, grp, 2),
		},
		{
			name: "capacity: two shares on a one-GPU sharing worker",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, shareWorker("wrk_a", []int64{card}, nil))
			},
			task: func() *model.Task { return shareTask("svc", 2, 8192, time.Minute) },
			want: fmt.Sprintf(waitNoCapacity, "GPU-sharing "+grp, 2),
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
			name: "neutral: a share fits",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, shareWorker("wrk_a", []int64{card}, nil))
			},
			task: func() *model.Task { return shareTask("svc", 1, 8192, time.Minute) },
			want: waitNeutral,
		},
		{
			name: "neutral: a share fits next to another share or on an empty GPU",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, shareWorker("wrk_a", []int64{card, card}, func(w *model.Worker) { w.Slots = intP(4) }))
				seedRunningService(t, st, "run1", "wrk_a", 1, []model.GPUAssignment{{UUID: "GPU-0", MemMB: 8192}})
			},
			task: func() *model.Task { return shareTask("svc", 1, 8192, time.Minute) },
			want: waitNeutral,
		},
		{
			name: "neutral: whole GPU free on a count row",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_a", true, func(w *model.Worker) { oneGPU(w); w.HostID = "host-1" }))
			},
			task: func() *model.Task { return svcQueued("svc", true, 0, 1, time.Minute) },
			want: waitNeutral,
		},
		{
			name: "neutral mixed: dataset and a free slot on one worker",
			seed: func(t *testing.T, st *SQLStore) {
				mustCreateWorker(t, st, svcWorker("wrk_ds", true, func(w *model.Worker) { withDataset(w); w.Slots = intP(2) }))
				seedRunningOn(t, st, "run1", "wrk_ds", true, 0, 0)
				mustCreateWorker(t, st, svcWorker("wrk_free", true, func(w *model.Worker) { w.Slots = intP(4) }))
			},
			task: func() *model.Task { return needsDataset(svcQueued("svc", true, 0, 0, time.Minute)) },
			want: waitNeutral,
		},
	}
	// Every case with GPU memory runs again with gpu_placement spread (#450):
	// placement never makes a service wait, so the reason is the same.
	type waitCase struct {
		name   string
		seed   func(t *testing.T, st *SQLStore)
		task   func() *model.Task
		want   string
		spread bool
	}
	var cases []waitCase
	for _, tt := range tests {
		cases = append(cases, waitCase{tt.name, tt.seed, tt.task, tt.want, false})
		if tt.task().RuntimeHints.GPUMemoryMB > 0 {
			cases = append(cases, waitCase{tt.name + " (gpu_placement spread)", tt.seed, tt.task, tt.want, true})
		}
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			tt.seed(t, st)
			tk := tt.task()
			if tt.spread {
				tk.RuntimeHints.GPUPlacement = model.GPUPlacementSpread
			}
			mustCreateTask(t, st, tk)
			got, err := st.ListServices(ctx, model.ServiceListOptions{})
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

			// Cross-check with the checkout of every online worker of the
			// group that would poll.
			workers, err := st.ListWorkers(ctx)
			if err != nil {
				t.Fatal(err)
			}
			running, err := st.ListTasksBySubmission(ctx, "sub_1")
			if err != nil {
				t.Fatal(err)
			}
			busy := map[string]int{}
			for _, tk := range running {
				if tk.State == model.TaskStateRunning {
					busy[tk.ExternalID]++
				}
			}
			taker := ""
			for _, w := range workers {
				if w.State != model.WorkerStateOnline || w.Group != svcGroup ||
					(w.Slots != nil && busy[w.ID] >= *w.Slots) {
					continue
				}
				tk, err := st.CheckoutTask(ctx, w.ID, w.Group, w.Runtime)
				if err != nil {
					t.Fatalf("checkout for %s: %v", w.ID, err)
				}
				if tk != nil {
					if tk.ID != "svc" {
						t.Fatalf("worker %s checked out %s", w.ID, tk.ID)
					}
					taker = w.ID
					break
				}
			}
			switch {
			case tt.want == waitNeutral && taker == "":
				t.Errorf("neutral reason, but no worker checked the task out")
			case tt.want != waitNeutral && taker != "":
				t.Errorf("reason %q, but worker %s checked the task out", reason, taker)
			}
		})
	}
}
