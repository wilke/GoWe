package server

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// startTestReaper runs the reaper loop until the test ends.
func startTestReaper(t *testing.T, srv *Server, interval, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.reapWorkers(ctx, interval, timeout)
	}()
	t.Cleanup(func() { cancel(); <-done })
}

func workerState(t *testing.T, st store.Store, id string) model.WorkerState {
	t.Helper()
	w, err := st.GetWorker(context.Background(), id)
	if err != nil || w == nil {
		t.Fatalf("worker %s: %v, %v", id, w, err)
	}
	return w.State
}

func taskState(t *testing.T, st store.Store, id string) model.TaskState {
	t.Helper()
	task, err := st.GetTask(context.Background(), id)
	if err != nil || task == nil {
		t.Fatalf("task %s: %v, %v", id, task, err)
	}
	return task.State
}

func waitReaped(t *testing.T, st store.Store, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for workerState(t, st, id) != model.WorkerStateOffline {
		if time.Now().After(deadline) {
			t.Fatalf("worker %s was not reaped after the grace", id)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// After an outage every worker looks silent. The reaper leaves them one
// timeout after the start: a report that arrives in it is accepted; a worker
// that stays silent is reaped after it, its task requeued.
func TestReapWorkers_StartUpGrace(t *testing.T) {
	const timeout = 600 * time.Millisecond
	srv, st := testServerWithStore()
	long := time.Now().UTC().Add(-time.Hour)
	seedWorker(t, st, "wrk_back", "back", "default", model.WorkerStateOnline, long, "", "")
	seedWorker(t, st, "wrk_gone", "gone", "default", model.WorkerStateOnline, long, "", "")
	seedRunningTask(t, srv, "sub_back", "task_back", "wrk_back")
	seedRunningTask(t, srv, "sub_gone", "task_gone", "wrk_gone")

	start := time.Now()
	startTestReaper(t, srv, 5*time.Millisecond, timeout)
	time.Sleep(timeout / 4) // many ticks
	stBack, stGone := taskState(t, st, "task_back"), taskState(t, st, "task_gone")
	if d := time.Since(start); d < timeout && (stBack != model.TaskStateRunning || stGone != model.TaskStateRunning) {
		t.Fatalf("within the grace (%s): tasks %s, %s, want both RUNNING", d, stBack, stGone)
	}
	w, _ := doPut(t, srv, "/api/v1/workers/wrk_back/tasks/task_back/complete", `{"state":"SUCCESS","exit_code":0}`)
	if w.Code != http.StatusOK {
		t.Fatalf("late report: %d %s, want 200", w.Code, w.Body)
	}

	waitReaped(t, st, "wrk_gone")
	if d := time.Since(start); d < timeout {
		t.Errorf("reaped after %s, within the grace of %s", d, timeout)
	}
	if s := taskState(t, st, "task_gone"); s != model.TaskStateQueued {
		t.Errorf("task of the silent worker = %s, want QUEUED", s)
	}
	if s := taskState(t, st, "task_back"); s != model.TaskStateSuccess {
		t.Errorf("reported task = %s, want SUCCESS", s)
	}
}

// failingReapStore fails ReapStaleWorkers while down is set.
type failingReapStore struct {
	store.Store
	down   atomic.Bool
	failed atomic.Int64 // UnixNano of the last failure
}

func (s *failingReapStore) ReapStaleWorkers(ctx context.Context, timeout time.Duration) ([]store.ReapedWorker, int, error) {
	if s.down.Load() {
		s.failed.Store(time.Now().UnixNano())
		return nil, 0, errors.New("database is away")
	}
	return s.Store.ReapStaleWorkers(ctx, timeout)
}

// A pass that fails (the database was away: no heartbeat was stored either)
// starts the grace again, for one timeout and not one interval more.
func TestReapWorkers_GraceAfterFailedPass(t *testing.T) {
	const interval, timeout = 500 * time.Millisecond, time.Second
	srv, st := testServerWithStore()
	fst := &failingReapStore{Store: st}
	fst.down.Store(true)
	srv.store = fst
	seedWorker(t, st, "wrk_gone", "gone", "default", model.WorkerStateOnline, time.Now().UTC().Add(-time.Hour), "", "")

	startTestReaper(t, srv, interval, timeout)
	for deadline := time.Now().Add(5 * time.Second); fst.failed.Load() == 0; {
		if time.Now().After(deadline) {
			t.Fatal("no failed pass")
		}
		time.Sleep(time.Millisecond)
	}
	fst.down.Store(false)
	waitReaped(t, st, "wrk_gone")
	if d := time.Since(time.Unix(0, fst.failed.Load())); d < timeout || d > timeout+interval*4/5 {
		t.Errorf("reaped %s after the failed pass, want %s", d, timeout)
	}
}
