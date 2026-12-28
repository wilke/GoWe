package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// newReportTestWorker builds a minimal Worker wired to the given server URL,
// enough to exercise the report path.
func newReportTestWorker(url string) *Worker {
	c := NewClient(url, nil)
	c.workerID = "wrk_test"
	return &Worker{
		client: c,
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// shrinkBackoff makes report retries near-instant for the duration of a test.
func shrinkBackoff(t *testing.T) {
	t.Helper()
	setHook(t, &reportRetryBackoff, time.Millisecond)
	setHook(t, &reportRetryMaxBackoff, 5*time.Millisecond)
}

func TestReportComplete_ConflictNotRetried(t *testing.T) {
	shrinkBackoff(t)
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"status":"error","error":{"code":"CONFLICT","message":"task is already terminal"}}`))
	}))
	defer ts.Close()

	w := newReportTestWorker(ts.URL)
	err := w.reportComplete(context.Background(), &model.Task{ID: "task_1"}, TaskResult{State: model.TaskStateSuccess})

	if !errors.Is(err, errReportDeclined) {
		t.Fatalf("err = %v, want errReportDeclined (callers must skip cleanup so the task dir is kept)", err)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("requests = %d, want 1 (a 409 must never be retried)", n)
	}
}

func TestReportComplete_ServerErrorRetriedUntilWindowEnds(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
	}{
		{"500 internal server error", http.StatusInternalServerError},
		{"429 too many requests", http.StatusTooManyRequests},
		{"408 request timeout", http.StatusRequestTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shrinkBackoff(t)
			var requests atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(tt.statusCode)
			}))
			defer ts.Close()

			w := newReportTestWorker(ts.URL)
			w.reportWindow = 100 * time.Millisecond
			start := time.Now()
			err := w.reportComplete(context.Background(), &model.Task{ID: "task_1"}, TaskResult{State: model.TaskStateSuccess})

			if d := time.Since(start); d < w.reportWindow || d > 3*time.Second {
				t.Errorf("gave up after %s, want at the end of the %s window", d, w.reportWindow)
			}
			var se *StatusError
			if !errors.As(err, &se) || se.StatusCode != tt.statusCode {
				t.Fatalf("err = %v, want the server's HTTP %d", err, tt.statusCode)
			}
			if errors.Is(err, errReportDeclined) {
				t.Fatalf("err = %v, must not be classified as declined", err)
			}
			if n := requests.Load(); n <= 3 {
				t.Errorf("requests = %d, want more than 3 within the window", n)
			}
		})
	}
}

func TestReportComplete_TransientErrorThenSuccess(t *testing.T) {
	shrinkBackoff(t)
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"status":"ok","data":{"task_id":"task_1","state":"SUCCESS"}}`))
	}))
	defer ts.Close()

	w := newReportTestWorker(ts.URL)
	if err := w.reportComplete(context.Background(), &model.Task{ID: "task_1"}, TaskResult{State: model.TaskStateSuccess}); err != nil {
		t.Fatalf("reportComplete: %v", err)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("requests = %d, want 2 (one retry after a 503)", n)
	}
}

func TestReportComplete_OtherClientErrorNotRetried(t *testing.T) {
	shrinkBackoff(t)
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"status":"error","error":{"code":"NOT_FOUND","message":"task not found"}}`))
	}))
	defer ts.Close()

	w := newReportTestWorker(ts.URL)
	err := w.reportComplete(context.Background(), &model.Task{ID: "task_1"}, TaskResult{State: model.TaskStateSuccess})

	if err == nil || errors.Is(err, errReportDeclined) {
		t.Fatalf("err = %v, want a plain error (404 is neither declined nor transient)", err)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("requests = %d, want 1 (4xx other than 409 not retried)", n)
	}
}

// TestReportCancelled_ConflictIsExpected: after a cancel fan-out the server
// has usually already SKIPPED the task; its 409 to the worker's SKIPPED
// report is the routine outcome and must not surface as an error.
func TestReportCancelled_ConflictIsExpected(t *testing.T) {
	shrinkBackoff(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"status":"error","error":{"code":"CONFLICT","message":"task is already terminal (SKIPPED)"}}`))
	}))
	defer ts.Close()

	w := newReportTestWorker(ts.URL)
	if err := w.reportCancelled(context.Background(), &model.Task{ID: "task_1"}); err != nil {
		t.Fatalf("reportCancelled: %v, want nil (routine 409 after cancel fan-out)", err)
	}
}

// dropConnection ends a request without an answer, as a server that goes away.
func dropConnection(t *testing.T, w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return
	}
	conn.Close()
}

// An outage longer than three attempts: the result is delivered once the
// server is back, with one WARN at the start and one INFO at the end.
func TestReportComplete_SucceedsAfterOutage(t *testing.T) {
	shrinkBackoff(t)
	const failures = 12
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n := requests.Add(1); n <= failures {
			if n%2 == 0 {
				w.WriteHeader(http.StatusBadGateway)
			} else {
				dropConnection(t, w)
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	logs := &syncBuffer{}
	w := newReportTestWorker(ts.URL)
	w.logger = slog.New(slog.NewTextHandler(logs, nil))
	if err := w.reportComplete(context.Background(), &model.Task{ID: "task_1"}, TaskResult{State: model.TaskStateSuccess}); err != nil {
		t.Fatalf("reportComplete: %v", err)
	}
	if n := requests.Load(); n != failures+1 {
		t.Errorf("requests = %d, want %d", n, failures+1)
	}
	if n := strings.Count(logs.String(), "report failed, will retry"); n != 1 {
		t.Errorf("%d WARNs within the log interval, want 1:\n%s", n, logs)
	}
	if n := strings.Count(logs.String(), "result reported after retries"); n != 1 {
		t.Errorf("%d success lines, want 1:\n%s", n, logs)
	}
}

// Each attempt has its own timeout: one that hangs does not use up the window.
func TestReportComplete_HungAttemptTimesOut(t *testing.T) {
	shrinkBackoff(t)
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}
	}))
	defer ts.Close()

	w := newReportTestWorker(ts.URL)
	w.client.httpClient.Timeout = 50 * time.Millisecond
	if err := w.reportComplete(context.Background(), &model.Task{ID: "task_1"}, TaskResult{State: model.TaskStateSuccess}); err != nil {
		t.Fatalf("reportComplete: %v", err)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("requests = %d, want 2", n)
	}
}

// A result that cannot be encoded never reaches the server: not retried.
func TestReportComplete_UnencodableResultNotRetried(t *testing.T) {
	w := newReportTestWorker("http://127.0.0.1:1")
	start := time.Now()
	err := w.reportComplete(context.Background(), &model.Task{ID: "task_1"},
		TaskResult{State: model.TaskStateSuccess, Outputs: map[string]any{"x": math.Inf(1)}})
	if err == nil || time.Since(start) > 200*time.Millisecond {
		t.Errorf("err = %v after %s, want an error at once", err, time.Since(start))
	}
}

// A shutdown while a report is retried: reportShutdownAttempts more attempts,
// and an attempt in flight is cut after reportShutdownWait.
func TestReportComplete_ShutdownIsBounded(t *testing.T) {
	tests := []struct {
		name string
		hang bool
	}{
		{"server refuses", false},
		{"attempt in flight hangs", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setHook(t, &reportRetryBackoff, 300*time.Millisecond)
			if tt.hang {
				setHook(t, &reportShutdownWait, 100*time.Millisecond)
			}
			var requests atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if tt.hang {
					_, _ = io.Copy(io.Discard, r.Body)
					<-r.Context().Done()
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer ts.Close()

			w := newReportTestWorker(ts.URL)
			stopping := make(chan struct{})
			w.stopping = stopping
			done := make(chan error, 1)
			go func() {
				done <- w.reportComplete(context.Background(), &model.Task{ID: "task_1"}, TaskResult{State: model.TaskStateSuccess})
			}()
			waitFor(t, "the first attempt", func() bool { return requests.Load() == 1 })
			settle()
			close(stopping) // during the first delay, or the attempt in flight
			select {
			case err := <-done:
				if err == nil || errors.Is(err, errReportDeclined) {
					t.Errorf("err = %v, want a plain error", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the report did not end after the shutdown")
			}
			want := int32(1 + reportShutdownAttempts)
			if tt.hang {
				want = 1
			}
			if n := requests.Load(); n != want {
				t.Errorf("requests = %d, want %d", n, want)
			}
		})
	}
}

// The server stored the result but its answer was lost: the next attempt gets
// a 409, which ends the report; the task dir stays, without a kept-dir marker
// (the stored result may name files in it).
func TestReport_LostAnswerThenConflict(t *testing.T) {
	shrinkBackoff(t)
	var reports atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/complete") {
			return
		}
		if reports.Add(1) == 1 {
			_, _ = io.Copy(io.Discard, r.Body) // stored
			dropConnection(t, w)
			return
		}
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"status":"error","error":{"code":"CONFLICT","message":"task task_lost is already terminal (SUCCESS)"}}`)
	}))
	defer ts.Close()

	w := newKeptTestWorker(t, ts.URL, NewBareRuntime())
	err := w.executeTask(context.Background(), keptLegacyTask("task_lost", "true"))
	if !errors.Is(err, errReportDeclined) {
		t.Fatalf("err = %v, want errReportDeclined", err)
	}
	if n := reports.Load(); n != 2 {
		t.Errorf("reports = %d, want 2", n)
	}
	if _, err := os.Stat(filepath.Join(w.workDir, "task_lost")); err != nil {
		t.Errorf("task dir: %v, want kept", err)
	}
	if _, ok := readTestMarker(t, w.workDir, "task_lost"); ok {
		t.Error("marker written: the kept-dir sweep could remove outputs the server names")
	}
	if ids := w.active.ids(); len(ids) != 0 {
		t.Errorf("still active: %v", ids)
	}
}

// heartbeatLists waits for a heartbeat received from now on and checks that
// it lists taskID in running_tasks.
func heartbeatLists(t *testing.T, fs *fakeServer, taskID string) {
	t.Helper()
	fs.mu.Lock()
	fs.lastHB = nil
	fs.mu.Unlock()
	var body []byte
	waitFor(t, "a heartbeat", func() bool {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		body = fs.lastHB
		return body != nil
	})
	if !strings.Contains(string(body), `"running_tasks"`) || !strings.Contains(string(body), `"`+taskID+`"`) {
		t.Errorf("heartbeat %s does not list %s", body, taskID)
	}
}

// While a report is retried the task keeps its slot and stays in the
// heartbeats; the slot is free again once the server took the result.
func TestTaskLoop_SlotHeldWhileReportRetried(t *testing.T) {
	shrinkBackoff(t)
	fs := newFakeServer(t, regRespCharging, loopTask("task_1", true), loopTask("task_2", true))
	fs.completeDown.Store(true)
	rt := newBlockingRuntime()
	w := newLoopTestWorker(t, fs.srv.URL, rt, 1, nil)
	run := startWorker(t, w)

	waitFor(t, "task_1 running", func() bool { return rt.isRunning("task_1") })
	rt.release("task_1")
	waitFor(t, "more than 3 failed reports", func() bool { return fs.failedReports.Load() > 3 })
	heartbeatLists(t, fs, "task_1")
	if n := fs.checkouts(); n != 1 {
		t.Errorf("checkouts = %d while the report is retried, want 1", n)
	}

	fs.completeDown.Store(false)
	waitFor(t, "task_2 running", func() bool { return rt.isRunning("task_2") })
	if res, ok := fs.result("task_1"); !ok || res.State != model.TaskStateSuccess {
		t.Errorf("task_1 result = %v (%v), want SUCCESS", res.State, ok)
	}
	rt.release("task_2")
	_ = run.stop()
}

// SIGTERM while a finished task's report is retried: the worker gives up
// after a few attempts, without waiting for the window or shutdownTaskWait,
// and deregisters (the server requeues the task).
func TestTaskLoop_ShutdownWhileReportRetried(t *testing.T) {
	shrinkBackoff(t)
	fs := newFakeServer(t, regRespCharging, loopTask("task_1", true))
	fs.completeDown.Store(true)
	rt := newBlockingRuntime()
	logs := &syncBuffer{}
	w := newLoopTestWorker(t, fs.srv.URL, rt, 1, logs)
	run := startWorker(t, w)

	waitFor(t, "task_1 running", func() bool { return rt.isRunning("task_1") })
	rt.release("task_1")
	waitFor(t, "failed reports", func() bool { return fs.failedReports.Load() > 3 })
	start := time.Now()
	if err := run.stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("shutdown took %s", d)
	}
	if indexOf(fs.eventLog(), "deregister") < 0 {
		t.Errorf("no deregister: %v", fs.eventLog())
	}
	if n := strings.Count(logs.String(), "giving up after"); n != 1 {
		t.Errorf("%d give-up lines, want 1:\n%s", n, logs)
	}
	if strings.Contains(logs.String(), "tasks still running after the shutdown wait") {
		t.Errorf("the shutdown wait expired:\n%s", logs)
	}
}

// A service that ended stays in both heartbeat lists while its report is
// retried, launched by this worker or not.
func TestService_ListedWhileReportRetried(t *testing.T) {
	shrinkServiceTimers(t)
	shrinkBackoff(t)
	fs := newFakeServer(t, regRespService, serviceTask("svc_r", "exits-with-3", nil))
	installFakeModelApptainer(t)
	fs.completeDown.Store(true)
	w := serviceTestWorker(t, fs, 1, &syncBuffer{})
	run := startWorker(t, w)

	waitLong(t, "more than 3 failed reports", func() bool { return fs.failedReports.Load() > 3 })
	heartbeatLists(t, fs, "svc_r")
	if !slices.ContainsFunc(fs.lastServices(), func(s model.ServiceReport) bool { return s.TaskID == "svc_r" }) {
		t.Error("services does not list svc_r")
	}
	fs.completeDown.Store(false)
	waitLong(t, "report", func() bool { _, ok := fs.result("svc_r"); return ok })
	if res, _ := fs.result("svc_r"); res.State != model.TaskStateFailed {
		t.Errorf("result = %s, want FAILED", res.State)
	}
	_ = run.stop()
}

func TestValidateReportRetryWindow(t *testing.T) {
	for d, ok := range map[time.Duration]bool{
		DefaultReportRetryWindow: true, 30 * time.Second: true,
		29 * time.Second: false, 0: false, -time.Minute: false,
	} {
		if err := ValidateReportRetryWindow(d); (err == nil) != ok {
			t.Errorf("%s: err = %v, want ok = %v", d, err, ok)
		}
	}
}
