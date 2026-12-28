package store

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/me/gowe/internal/queuepause"
	"github.com/me/gowe/pkg/model"
)

// Queue pause (#458). These tests run on PostgreSQL too when
// GOWE_TEST_POSTGRES_URL is set (testStore).

func setSwitch(t *testing.T, st *SQLStore, key string, on bool) {
	t.Helper()
	if err := st.SetServerSetting(context.Background(), key, fmt.Sprint(on), "root"); err != nil {
		t.Fatalf("set %s: %v", key, err)
	}
}

func pauseWorker(t *testing.T, st *SQLStore, id string, paused bool) {
	t.Helper()
	if found, err := st.SetWorkerPaused(context.Background(), id, paused, "root"); err != nil || !found {
		t.Fatalf("pause %s: found %v, %v", id, found, err)
	}
}

// Every scope holds the worker's checkout, batch and service-mode, and only
// the scope's own workers; the running task still completes, and after the
// resume the tasks come in queue order.
func TestCheckoutTask_Paused(t *testing.T) {
	ctx := context.Background()
	scopes := []struct {
		name  string
		group string // the group the worker polls with
		set   func(t *testing.T, st *SQLStore, on bool)
		holds bool
	}{
		{"server", "", func(t *testing.T, st *SQLStore, on bool) { setSwitch(t, st, queuepause.ServerKey, on) }, true},
		{"group default, worker polls as empty", "", func(t *testing.T, st *SQLStore, on bool) { setSwitch(t, st, queuepause.GroupKey("default"), on) }, true},
		{"group empty, worker polls as default", "default", func(t *testing.T, st *SQLStore, on bool) { setSwitch(t, st, queuepause.GroupKey(""), on) }, true},
		{"worker", "", func(t *testing.T, st *SQLStore, on bool) { pauseWorker(t, st, "wrk_a", on) }, true},
		{"another group", "", func(t *testing.T, st *SQLStore, on bool) { setSwitch(t, st, queuepause.GroupKey("other"), on) }, false},
		{"another worker", "", func(t *testing.T, st *SQLStore, on bool) { pauseWorker(t, st, "wrk_b", on) }, false},
		{"submissions stopped", "", func(t *testing.T, st *SQLStore, on bool) { setSwitch(t, st, queuepause.SubmissionsKey, on) }, false},
	}
	for _, service := range []bool{false, true} {
		for _, sc := range scopes {
			t.Run(fmt.Sprintf("service=%v/%s", service, sc.name), func(t *testing.T) {
				st := testStore(t)
				for _, id := range []string{"wrk_a", "wrk_b"} {
					mustCreateWorker(t, st, chargeWorker(id, func(w *model.Worker) { w.ServiceMode = service }))
				}
				for i, id := range []string{"t1", "t2", "t3"} {
					tk := capTask(id, 0, 0, time.Duration(10-i)*time.Minute)
					if service {
						tk.RuntimeHints.Service = svcSpec()
					}
					mustCreateTask(t, st, tk)
				}
				if got := checkoutGroupID(t, st, "wrk_a", sc.group); got != "t1" {
					t.Fatalf("before the pause: %q, want t1", got)
				}

				sc.set(t, st, true)
				got := checkoutGroupID(t, st, "wrk_a", sc.group)
				if !sc.holds {
					if got != "t2" {
						t.Fatalf("pause of another scope: %q, want t2", got)
					}
					return
				}
				if got != "" {
					t.Fatalf("paused: handed out %q", got)
				}
				if q := mustGetTask(t, st, "t2"); q.State != model.TaskStateQueued || q.ExternalID != "" {
					t.Errorf("t2 changed: %s on %q", q.State, q.ExternalID)
				}
				running := mustGetTask(t, st, "t1")
				if running.State != model.TaskStateRunning {
					t.Fatalf("running task is %s", running.State)
				}
				running.State = model.TaskStateSuccess
				if applied, err := st.TerminalizeTask(ctx, running); err != nil || !applied {
					t.Errorf("complete the running task: %v, %v", applied, err)
				}

				sc.set(t, st, false)
				for _, want := range []string{"t2", "t3"} {
					if got := checkoutGroupID(t, st, "wrk_a", sc.group); got != want {
						t.Errorf("after the resume: %q, want %q", got, want)
					}
				}
			})
		}
	}
}

// Without the worker row (and the switches read with it) nothing is handed
// out: the error is returned.
func TestCheckoutTask_WorkerReadFails(t *testing.T) {
	st := testStore(t)
	mustCreateWorker(t, st, chargeWorker("wrk_a", nil))
	mustCreateTask(t, st, capTask("t1", 0, 0, time.Minute))
	if _, err := st.db.ExecContext(context.Background(), `DROP TABLE server_settings`); err != nil {
		t.Fatal(err)
	}
	if got, err := st.CheckoutTask(context.Background(), "wrk_a", "", model.RuntimeNone); err == nil || got != nil {
		t.Fatalf("checkout = %v, %v; want an error", got, err)
	}
	if q := mustGetTask(t, st, "t1"); q.State != model.TaskStateQueued {
		t.Errorf("task is %s, want QUEUED", q.State)
	}
}

// Only SetWorkerPaused changes a worker's pause.
func TestWorkerPaused_OnlySetWorkerPaused(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	at := time.Now().UTC()
	mustCreateWorker(t, st, resumableWorker(func(w *model.Worker) { w.Paused, w.PausedBy, w.PausedAt = true, "x", &at }))
	get := func() *model.Worker {
		t.Helper()
		w, err := st.GetWorker(ctx, "wrk_s")
		if err != nil || w == nil {
			t.Fatalf("GetWorker: %v, %v", w, err)
		}
		return w
	}
	if w := get(); w.Paused || w.PausedBy != "" || w.PausedAt != nil {
		t.Fatalf("a new row is paused: %v %q %v", w.Paused, w.PausedBy, w.PausedAt)
	}
	pauseWorker(t, st, "wrk_s", true)
	check := func(after string) {
		t.Helper()
		if w := get(); !w.Paused || w.PausedBy != "root" || w.PausedAt == nil {
			t.Errorf("after %s: paused %v by %q at %v", after, w.Paused, w.PausedBy, w.PausedAt)
		}
	}
	check("SetWorkerPaused")
	w := get()
	w.Paused, w.PausedBy, w.PausedAt = false, "", nil
	if err := st.UpdateWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	check("UpdateWorker")
	if err := st.TouchWorker(ctx, "wrk_s", model.WorkerStateOnline, time.Now(), "", nil); err != nil {
		t.Fatal(err)
	}
	check("TouchWorker")
	res, err := st.ResumeServiceWorker(ctx, registration(nil), "key-1")
	if err != nil || res.Outcome != ResumeOutcomeResumed {
		t.Fatalf("resume: %+v, %v", res, err)
	}
	check("ResumeServiceWorker")

	pauseWorker(t, st, "wrk_s", false)
	if w := get(); w.Paused || w.PausedBy != "" || w.PausedAt != nil {
		t.Errorf("after the resume: %v %q %v", w.Paused, w.PausedBy, w.PausedAt)
	}
	if found, err := st.SetWorkerPaused(ctx, "wrk_none", true, "root"); err != nil || found {
		t.Errorf("unknown worker: found %v, %v", found, err)
	}
}

func TestListServerSettings_Prefix(t *testing.T) {
	st := testStore(t)
	for _, k := range []string{"queue.paused.group:b", "queue.paused", "queueXpaused", "queue.paused.group:a", "worker_groups.default_deny"} {
		setSwitch(t, st, k, true)
	}
	setSwitch(t, st, "queue.paused", false)
	rows, err := st.ListServerSettings(context.Background(), queuepause.KeyPrefix)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, r := range rows {
		keys = append(keys, r.Key)
		if r.UpdatedBy != "root" || r.UpdatedAt.IsZero() {
			t.Errorf("%s: by %q at %v", r.Key, r.UpdatedBy, r.UpdatedAt)
		}
	}
	if want := []string{"queue.paused", "queue.paused.group:a", "queue.paused.group:b"}; !slices.Equal(keys, want) {
		t.Errorf("keys = %v, want %v", keys, want)
	}
	pause := queuepause.Parse(rows)
	if pause.Server || !slices.Equal(pause.Groups, []string{"a", "b"}) || pause.SubmissionsStopped {
		t.Errorf("state = %+v", pause)
	}
}

// The switches survive a restart of the server.
func TestQueuePause_SurvivesReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gowe.db")
	open := func() *SQLStore {
		t.Helper()
		st, err := NewSQLiteStore(path, testLogger())
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := open()
	mustCreateWorker(t, st, chargeWorker("wrk_a", nil))
	setSwitch(t, st, queuepause.GroupKey("gpu"), true)
	setSwitch(t, st, queuepause.SubmissionsKey, true)
	pauseWorker(t, st, "wrk_a", true)
	st.Close()

	st = open()
	defer st.Close()
	pause, err := queuepause.Load(ctx, st)
	if err != nil || pause.Server || !pause.Covers("gpu") || pause.Covers("") || !pause.SubmissionsStopped {
		t.Errorf("state after reopen = %+v, %v", pause, err)
	}
	if w, err := st.GetWorker(ctx, "wrk_a"); err != nil || !w.Paused {
		t.Errorf("worker after reopen: %+v, %v", w, err)
	}
}

func TestCountRunningTasks(t *testing.T) {
	st := testStore(t)
	mustCreateWorker(t, st, chargeWorker("wrk_def", func(w *model.Worker) { w.Group = "" }))
	mustCreateWorker(t, st, chargeWorker("wrk_gpu", func(w *model.Worker) { w.Group = "gpu" }))
	mustCreateWorker(t, st, svcWorker("wrk_svc", true, nil))
	seedRunning(t, st, "d1", "wrk_def", nil, nil)
	seedRunning(t, st, "g1", "wrk_gpu", nil, nil)
	seedRunning(t, st, "g2", "wrk_gpu", nil, nil)
	seedRunning(t, st, "gone", "wrk_removed", nil, nil)
	seedRunningOn(t, st, "svc", "wrk_svc", true, 0, 0)
	mustCreateTask(t, st, capTask("queued", 0, 0, time.Minute))
	for id, exec := range map[string]model.ExecutorType{"proxy": model.ExecutorTypeSubworkflow, "local": model.ExecutorTypeLocal, "bvbrc": model.ExecutorTypeBVBRC} {
		tk := capTask(id, 0, 0, time.Minute)
		tk.State, tk.ExecutorType = model.TaskStateRunning, exec
		mustCreateTask(t, st, tk)
	}

	got, err := st.CountRunningTasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Total != 4 || got.Other != 2 {
		t.Errorf("total %d, other %d; want 4 and 2", got.Total, got.Other)
	}
	if len(got.ByGroup) != 2 || got.ByGroup["default"] != 1 || got.ByGroup["gpu"] != 2 {
		t.Errorf("by group = %v", got.ByGroup)
	}
	if len(got.ByWorker) != 3 || got.ByWorker["wrk_def"] != 1 || got.ByWorker["wrk_gpu"] != 2 || got.ByWorker["wrk_removed"] != 1 {
		t.Errorf("by worker = %v", got.ByWorker)
	}
}

// A queued task held by a pause says so, batch and service alike, and a
// cause that is not the pause is still named.
func TestWaitReason_Paused(t *testing.T) {
	withDataset := func(w *model.Worker) { w.Datasets = map[string]string{"weights": "/d"} }
	allPaused := fmt.Sprintf(waitWorkersPaused, svcGroup)
	takePaused := fmt.Sprintf(waitTakeWorkerPaused, svcGroup)
	tests := []struct {
		name        string
		service     bool
		workers     []*model.Worker
		pause       func(t *testing.T, st *SQLStore)
		constrained bool // batch: label role=a; service: dataset weights
		want        string
	}{
		{"batch, server", false, []*model.Worker{svcWorker("w1", false, nil)},
			func(t *testing.T, st *SQLStore) { setSwitch(t, st, queuepause.ServerKey, true) }, false, waitQueuePaused},
		{"batch, group without workers", false, nil,
			func(t *testing.T, st *SQLStore) { setSwitch(t, st, queuepause.GroupKey(svcGroup), true) }, false, fmt.Sprintf(waitGroupPaused, svcGroup)},
		{"batch, only worker", false, []*model.Worker{svcWorker("w1", false, nil)},
			func(t *testing.T, st *SQLStore) { pauseWorker(t, st, "w1", true) }, false, allPaused},
		{"batch, one of two workers", false, []*model.Worker{svcWorker("w1", false, nil), svcWorker("w2", false, nil)},
			func(t *testing.T, st *SQLStore) { pauseWorker(t, st, "w1", true) }, false, ""},
		{"batch, the worker with the label", false, []*model.Worker{labelWorker("w1", false, []string{"role=a"}, nil), svcWorker("w2", false, nil)},
			func(t *testing.T, st *SQLStore) { pauseWorker(t, st, "w1", true) }, true, takePaused},
		{"batch, no worker has the label", false, []*model.Worker{svcWorker("w1", false, nil), svcWorker("w2", false, nil)},
			func(t *testing.T, st *SQLStore) { pauseWorker(t, st, "w1", true) }, true, fmt.Sprintf(batchWaitNoLabels, svcGroup, "role=a")},
		{"service, server", true, []*model.Worker{svcWorker("w1", true, nil)},
			func(t *testing.T, st *SQLStore) { setSwitch(t, st, queuepause.ServerKey, true) }, false, waitQueuePaused},
		{"service, group without workers", true, nil,
			func(t *testing.T, st *SQLStore) { setSwitch(t, st, queuepause.GroupKey(svcGroup), true) }, false, fmt.Sprintf(waitGroupPaused, svcGroup)},
		{"service, only worker", true, []*model.Worker{svcWorker("w1", true, nil)},
			func(t *testing.T, st *SQLStore) { pauseWorker(t, st, "w1", true) }, false, allPaused},
		{"service, one of two workers", true, []*model.Worker{svcWorker("w1", true, nil), svcWorker("w2", true, nil)},
			func(t *testing.T, st *SQLStore) { pauseWorker(t, st, "w1", true) }, false, waitNeutral},
		{"service, the worker with the dataset", true, []*model.Worker{svcWorker("w1", true, withDataset), svcWorker("w2", true, nil)},
			func(t *testing.T, st *SQLStore) { pauseWorker(t, st, "w1", true) }, true, takePaused},
		{"service, no worker has the dataset", true, []*model.Worker{svcWorker("w1", true, nil), svcWorker("w2", true, nil)},
			func(t *testing.T, st *SQLStore) { pauseWorker(t, st, "w1", true) }, true, fmt.Sprintf(waitNoDataset, svcGroup, "weights")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			st := testStore(t)
			for _, w := range tt.workers {
				mustCreateWorker(t, st, w)
			}
			tk := svcQueued("tk", tt.service, 0, 0, time.Minute)
			if tt.constrained && tt.service {
				tk.RuntimeHints.RequiredDatasets = []model.DatasetRequirement{{ID: "weights", Mode: "prestage"}}
			} else if tt.constrained {
				tk.RuntimeHints.Labels = "role=a"
			}
			ensureLiveSubmission(t, st, tk.SubmissionID)
			mustCreateTask(t, st, tk)
			tt.pause(t, st)

			got := ""
			if tt.service {
				list, err := st.ListServices(ctx, model.ServiceListOptions{})
				if err != nil || len(list) != 1 {
					t.Fatalf("services = %v, %v", list, err)
				}
				got = list[0].Reason
			} else {
				list, err := st.ListActiveTasks(ctx, model.ActiveTaskListOptions{})
				if err != nil || len(list.Tasks) != 1 {
					t.Fatalf("active tasks = %+v, %v", list, err)
				}
				got = list.Tasks[0].WaitReason
			}
			if got != tt.want {
				t.Errorf("reason = %q, want %q", got, tt.want)
			}
			// Cross-check: a task held by a pause goes to no worker.
			taken := ""
			for _, w := range tt.workers {
				if taken == "" {
					taken = checkoutGroupID(t, st, w.ID, svcGroup)
				}
			}
			if free := tt.want == "" || tt.want == waitNeutral; (taken != "") != free {
				t.Errorf("checkout gave %q with reason %q", taken, tt.want)
			}
		})
	}
}
