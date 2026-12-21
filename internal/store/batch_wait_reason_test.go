package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// A QUEUED batch worker task gets a wait reason in the active tasks list: the
// first cause that leaves no online batch worker of its group able to take it
// (no worker, none with its labels, only exclusive workers). Each case is
// cross-checked against CheckoutTask: with a reason no worker of the scenario
// takes the task; without one the matching worker does.
func TestListActiveTasks_WaitReason(t *testing.T) {
	excl := func(id string) *model.Worker {
		return labelWorker(id, false, []string{"role=a", "zone=x"}, []string{"role=a"})
	}
	tests := []struct {
		name    string
		workers []*model.Worker
		labels  string
		want    string
		// taker is the worker that must check the task out when want is "".
		taker string
	}{
		{
			name:   "no worker in the group",
			labels: "",
			want:   fmt.Sprintf(batchWaitNoWorker, svcGroup),
		},
		{
			name:    "only a service-mode worker",
			workers: []*model.Worker{labelWorker("wrk_svc", true, nil, nil)},
			want:    fmt.Sprintf(batchWaitNoWorker, svcGroup),
		},
		{
			name: "offline worker does not count",
			workers: []*model.Worker{svcWorker("wrk_off", false, func(w *model.Worker) {
				w.State = model.WorkerStateOffline
			})},
			want: fmt.Sprintf(batchWaitNoWorker, svcGroup),
		},
		{
			name: "worker of another group does not count",
			workers: []*model.Worker{svcWorker("wrk_other", false, func(w *model.Worker) {
				w.Group = "elsewhere"
			})},
			want: fmt.Sprintf(batchWaitNoWorker, svcGroup),
		},
		{
			name:    "no worker has the label",
			workers: []*model.Worker{labelWorker("wrk_plain", false, nil, nil)},
			labels:  "role=a",
			want:    fmt.Sprintf(batchWaitNoLabels, svcGroup, "role=a"),
		},
		{
			name:    "no worker has both labels",
			workers: []*model.Worker{labelWorker("wrk_a", false, []string{"role=a"}, nil)},
			labels:  "role=a,zone=x",
			want:    fmt.Sprintf(batchWaitNoLabels, svcGroup, "role=a, zone=x"),
		},
		{
			name:    "label only on an exclusive worker for other labels",
			workers: []*model.Worker{excl("wrk_excl")},
			labels:  "zone=x",
			want:    fmt.Sprintf(batchWaitLabelsElse, svcGroup, "zone=x"),
		},
		{
			name:    "unlabeled task, only exclusive workers",
			workers: []*model.Worker{excl("wrk_excl")},
			labels:  "",
			want:    fmt.Sprintf(batchWaitOnlyExclusive, svcGroup),
		},
		{
			name:    "unlabeled task, plain worker",
			workers: []*model.Worker{labelWorker("wrk_plain", false, nil, nil)},
			taker:   "wrk_plain",
		},
		{
			name:    "labeled task, exclusive worker matches",
			workers: []*model.Worker{excl("wrk_excl")},
			labels:  "role=a,zone=x",
			taker:   "wrk_excl",
		},
		{
			name:    "labeled task, a matching worker among others",
			workers: []*model.Worker{labelWorker("wrk_plain", false, nil, nil), labelWorker("wrk_b", false, []string{"role=b"}, nil), labelWorker("wrk_a", false, []string{"role=a"}, nil)},
			labels:  "role=a",
			taker:   "wrk_a",
		},
		{
			// CheckoutTask hands an undecodable row nothing; the reason leaves it out.
			name:    "worker with undecodable labels does not count",
			workers: []*model.Worker{labelWorker("wrk_bad", false, []string{"role=a"}, nil)},
			labels:  "role=a",
			want:    fmt.Sprintf(batchWaitNoWorker, svcGroup),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			for _, w := range tt.workers {
				mustCreateWorker(t, st, w)
				if w.ID == "wrk_bad" {
					if _, err := st.db.ExecContext(ctx, `UPDATE workers SET route_labels = ? WHERE id = ?`, "{not json", w.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			mustCreateTask(t, st, labelTask("tk", tt.labels, false, time.Minute))

			list, err := st.ListActiveTasks(ctx, model.ActiveTaskListOptions{})
			if err != nil {
				t.Fatalf("ListActiveTasks: %v", err)
			}
			if len(list.Tasks) != 1 || list.Tasks[0].TaskID != "tk" {
				t.Fatalf("tasks = %+v, want just tk", list.Tasks)
			}
			if got := list.Tasks[0].WaitReason; got != tt.want {
				t.Errorf("wait reason = %q, want %q", got, tt.want)
			}

			// Cross-check with the checkout of every worker, each in its own group.
			taker := ""
			for _, w := range tt.workers {
				if w.State != model.WorkerStateOnline {
					continue
				}
				tk, err := st.CheckoutTask(ctx, w.ID, w.Group, w.Runtime)
				if err != nil {
					t.Fatalf("checkout for %s: %v", w.ID, err)
				}
				if tk != nil {
					taker = w.ID
					break
				}
			}
			switch {
			case tt.want != "" && taker != "":
				t.Errorf("reason %q, but worker %s checked the task out", tt.want, taker)
			case tt.want == "" && taker != tt.taker:
				t.Errorf("no reason; checked out by %q, want %q", taker, tt.taker)
			}
		})
	}
}

// RUNNING tasks, service tasks and tasks of other executors never get a
// wait reason, though no worker could take them.
func TestListActiveTasks_WaitReasonOnlyQueuedBatch(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()

	seedRunningOn(t, st, "running", "wrk_gone", false, 0, 0)
	mustCreateTask(t, st, labelTask("service", "role=a", true, time.Minute))
	local := labelTask("local", "role=a", false, time.Minute)
	local.ExecutorType = model.ExecutorTypeLocal
	mustCreateTask(t, st, local)
	mustCreateTask(t, st, labelTask("batch", "role=a", false, time.Minute))

	list, err := st.ListActiveTasks(ctx, model.ActiveTaskListOptions{})
	if err != nil {
		t.Fatalf("ListActiveTasks: %v", err)
	}
	reasons := map[string]string{}
	for _, e := range list.Tasks {
		reasons[e.TaskID] = e.WaitReason
	}
	if len(reasons) != 4 {
		t.Fatalf("tasks = %v, want running, service, local, batch", reasons)
	}
	for _, id := range []string{"running", "service", "local"} {
		if reasons[id] != "" {
			t.Errorf("%s has wait reason %q, want none", id, reasons[id])
		}
	}
	if want := fmt.Sprintf(batchWaitNoWorker, svcGroup); reasons["batch"] != want {
		t.Errorf("batch wait reason = %q, want %q", reasons["batch"], want)
	}
}
