package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// retryAndCheckout does to a FAILED worker task what the scheduler's retry
// and the next checkout by workerID do.
func retryAndCheckout(t *testing.T, st store.Store, id, workerID string) {
	t.Helper()
	ctx := context.Background()
	task, err := st.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	task.State, task.ExternalID, task.StartedAt = model.TaskStateRunning, workerID, &now
	task.RetryCount++
	task.CompletedAt, task.ExitCode, task.Stderr = nil, nil, ""
	if err := st.UpdateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
}

// A report repeated after its answer was lost is declined once the task was
// retried and checked out again by the same worker; one without retry_count
// (older worker) is accepted as before, and so is the new attempt's.
func TestWorkerTaskComplete_ReportOfAnotherAttempt(t *testing.T) {
	const failed = `{"state":"FAILED","exit_code":1,"stderr":"attempt 1"`
	tests := []struct {
		name, body string
		want       int
	}{
		{"of the earlier attempt", failed + `,"retry_count":0}`, http.StatusConflict},
		{"of the current attempt", failed + `,"retry_count":1}`, http.StatusOK},
		{"older worker, no retry_count", failed + `}`, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, st := testServerWithStore()
			seedWorker(t, st, "wrk_a", "a", "default", model.WorkerStateOnline, time.Now().UTC(), "", "")
			seedRunningTask(t, srv, "sub_x", "task_x", "wrk_a")
			const path = "/api/v1/workers/wrk_a/tasks/task_x/complete"
			if w, _ := doPut(t, srv, path, failed+`,"retry_count":0}`); w.Code != http.StatusOK {
				t.Fatalf("first report: %d %s", w.Code, w.Body)
			}
			retryAndCheckout(t, st, "task_x", "wrk_a")

			if w, _ := doPut(t, srv, path, tt.body); w.Code != tt.want {
				t.Fatalf("report: %d %s, want %d", w.Code, w.Body, tt.want)
			}
			wantState := model.TaskStateFailed
			if tt.want == http.StatusConflict {
				wantState = model.TaskStateRunning
			}
			if s := taskState(t, st, "task_x"); s != wantState {
				t.Errorf("task = %s, want %s", s, wantState)
			}
		})
	}
}

// retryBetweenStore lets the task fail, be retried and be checked out again
// between the handler's read and its write.
type retryBetweenStore struct {
	store.Store
	t *testing.T
}

func (s *retryBetweenStore) TerminalizeTaskAttempt(ctx context.Context, task *model.Task) (bool, error) {
	retryAndCheckout(s.t, s.Store, task.ID, task.ExternalID)
	return s.Store.TerminalizeTaskAttempt(ctx, task)
}

func TestWorkerTaskComplete_RetriedBetweenReadAndWrite(t *testing.T) {
	srv, st := testServerWithStore()
	seedWorker(t, st, "wrk_a", "a", "default", model.WorkerStateOnline, time.Now().UTC(), "", "")
	seedRunningTask(t, srv, "sub_x", "task_x", "wrk_a")
	srv.store = &retryBetweenStore{Store: st, t: t}

	w, _ := doPut(t, srv, "/api/v1/workers/wrk_a/tasks/task_x/complete", `{"state":"FAILED","exit_code":1,"retry_count":0}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("report: %d %s, want 409", w.Code, w.Body)
	}
	task, err := st.GetTask(context.Background(), "task_x")
	if err != nil || task.State != model.TaskStateRunning || task.RetryCount != 1 {
		t.Errorf("task = %+v, %v, want RUNNING with retry_count 1", task, err)
	}
}
