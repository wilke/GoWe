package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/me/gowe/internal/config"
	"github.com/me/gowe/internal/server"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// exitOneRuntime counts the tool runs; each ends with exit code 1.
type exitOneRuntime struct{ runs atomic.Int32 }

func (r *exitOneRuntime) Run(context.Context, RunSpec) (RunResult, error) {
	r.runs.Add(1)
	return RunResult{ExitCode: 1}, nil
}

// Against the real server: it stores FAILED but the answer is lost, the task
// is retried under the same id and this worker checks it out again while its
// report is still retried. The repeated report must not end the new attempt:
// it is declined, the task leaves w.active and the heartbeats, the reconcile
// puts it back in the queue and the tool runs again.
func TestReport_LostAnswerThenRetriedTaskRunsAgain(t *testing.T) {
	shrinkBackoff(t)
	ctx := context.Background()
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.NewSQLiteStore(":memory:", lg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const id = "task_again"
	if err := st.CreateTask(ctx, &model.Task{
		ID: id, SubmissionID: "sub_1", StepID: "s", State: model.TaskStateQueued, ExecutorType: model.ExecutorTypeWorker,
		MaxRetries: 1, Inputs: map[string]any{"_base_command": []any{"false"}}, Outputs: map[string]any{}, ScatterIndex: -1,
	}); err != nil {
		t.Fatal(err)
	}
	srv := server.New(config.DefaultServerConfig(), st, nil, lg)

	var mu sync.Mutex
	var answers []int                     // of /complete, in order
	secondCheckout := make(chan struct{}) // closed when the retried task was handed out
	checkouts := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, r)
		switch {
		case strings.HasSuffix(r.URL.Path, "/work") && rec.Code == http.StatusOK:
			mu.Lock()
			checkouts++
			if checkouts == 2 {
				close(secondCheckout)
			}
			mu.Unlock()
		case strings.HasSuffix(r.URL.Path, "/complete"):
			mu.Lock()
			answers = append(answers, rec.Code)
			first := len(answers) == 1
			mu.Unlock()
			if first {
				// What the scheduler's retry writes; then the answer is lost.
				task, err := st.GetTask(ctx, id)
				if err != nil || task.State != model.TaskStateFailed {
					t.Errorf("after the first report: %+v, %v, want FAILED", task, err)
					return
				}
				task.State, task.ExternalID, task.StartedAt, task.CompletedAt = model.TaskStateQueued, "", nil, nil
				task.RetryCount++
				if ok, err := st.ArchiveAndResetTask(ctx, task, model.TaskStateFailed, model.AttemptReasonRetry); err != nil || !ok {
					t.Errorf("reset: %v, %v", ok, err)
				}
				select {
				case <-secondCheckout:
				case <-time.After(5 * time.Second):
					t.Error("the retried task was not checked out while its report was retried")
				}
				dropConnection(t, w)
				return
			}
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	defer ts.Close()

	rt := &exitOneRuntime{}
	w := newLoopTestWorker(t, ts.URL, rt, 2, nil)
	w.allowHostTools = true
	w.resources = ResourceWorkerConfig{MaxCPUs: 4, MaxMemMB: 1000}
	w.shareCores, w.shareRamMB = 1, 100
	run := startWorker(t, w)

	waitFor(t, "the repeated report declined", func() bool { mu.Lock(); defer mu.Unlock(); return len(answers) == 2 })
	waitFor(t, "the task out of w.active", func() bool { return !w.active.has(id) })
	task, err := st.GetTask(ctx, id)
	if err != nil || task.State != model.TaskStateRunning || task.RetryCount != 1 {
		t.Fatalf("after the repeated report: %+v, %v, want RUNNING with retry_count 1", task, err)
	}
	// The heartbeats no longer list it: requeued once past the reconcile's
	// grace (30 s after its checkout), which is not waited for here.
	old := time.Now().UTC().Add(-time.Hour)
	task.StartedAt = &old
	if err := st.UpdateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the second attempt's result", func() bool {
		task, err := st.GetTask(ctx, id)
		return err == nil && task.State == model.TaskStateFailed
	})
	_ = run.stop()
	mu.Lock()
	defer mu.Unlock()
	if n := rt.runs.Load(); n != 2 {
		t.Errorf("tool runs = %d, want 2", n)
	}
	if got := fmt.Sprint(answers); got != "[200 409 200]" {
		t.Errorf("answers to the reports = %s, want [200 409 200]", got)
	}
}

// credentialProbe is a transport that looks at the task's credentials at
// each report (on the goroutine that sends it) and fails the first one.
type credentialProbe struct {
	task    *model.Task
	reports int
	held    bool
	body    string
}

func (p *credentialProbe) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	p.body = string(b)
	p.reports++
	h := p.task.RuntimeHints
	p.held = p.held || taskCredentialMask(h) != nil || len(h.Secrets) > 0
	if p.reports == 1 {
		return nil, errors.New("server away")
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
}

// No credential is held while a report is under way, on every kind of end,
// and what is reported is still redacted.
func TestReport_CredentialsScrubbedBeforeReport(t *testing.T) {
	echo := func(tail string) map[string]any {
		return map[string]any{
			"class": "CommandLineTool", "cwlVersion": "v1.2",
			"baseCommand": []any{"sh", "-c", "echo tool says " + testToken + " >&2" + tail},
			"inputs":      map[string]any{}, "outputs": map[string]any{},
		}
	}
	tests := []struct {
		name  string
		tool  map[string]any
		stage func(w *Worker, task *model.Task) // before the run
		want  model.TaskState
	}{
		{"success", echo(""), nil, model.TaskStateSuccess},
		{"failure", echo("; exit 3"), nil, model.TaskStateFailed},
		{"refused before the run", echo(""), func(_ *Worker, task *model.Task) {
			task.RuntimeHints.OutputDestination = "shock://shock.example.org" // no --shock-host
		}, model.TaskStateFailed},
		{"cancelled", echo("; sleep 60"), func(w *Worker, task *model.Task) {
			go func() {
				for !w.active.cancel(task.ID) {
					time.Sleep(time.Millisecond)
				}
			}()
		}, model.TaskStateSkipped},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shrinkBackoff(t)
			w := newCWLTestWorker(t, "", io.Discard)
			w.client = NewClient("http://gowe.invalid", nil)
			w.containerRuntime = "none"
			task := &model.Task{ID: "task_cred", Job: map[string]any{}, Tool: tt.tool, RuntimeHints: &model.RuntimeHints{
				StagerOverrides: shockCred(), Secrets: map[string]string{"S": "secret-value-0123456789"}}}
			if tt.stage != nil {
				tt.stage(w, task)
			}
			probe := &credentialProbe{task: task}
			w.client.httpClient.Transport = probe
			_ = w.executeTask(context.Background(), task)

			if probe.reports != 2 || !strings.Contains(probe.body, `"state":"`+string(tt.want)+`"`) {
				t.Fatalf("%d reports, last %s; want 2, state %s", probe.reports, probe.body, tt.want)
			}
			if probe.held {
				t.Error("the task still held its credentials during the report")
			}
			if tt.want == model.TaskStateSuccess && !strings.Contains(probe.body, "tool says ***") {
				t.Errorf("the tool's stderr is not reported masked: %s", probe.body)
			}
			if strings.Contains(probe.body, testToken) {
				t.Errorf("the token was reported: %s", probe.body)
			}
			if !strings.Contains(probe.body, `"retry_count":0`) {
				t.Errorf("no retry_count in the report: %s", probe.body)
			}
		})
	}
}

// A service's reports carry the retry_count too, taken up after a restart or
// not (reportComplete takes it from the task as checked out or assigned).
func TestReportComplete_SendsRetryCount(t *testing.T) {
	fs := newFakeServer(t, regRespService)
	w := newReportTestWorker(fs.srv.URL)
	task := &model.Task{ID: "svc_n", RetryCount: 3}
	_ = w.reportFailure(context.Background(), task, errors.New("x"))
	w.failTakenUpService(context.Background(), &model.Task{ID: "svc_t"}, "gone")()
	for id, want := range map[string]int{"svc_n": 3, "svc_t": 0} {
		if res, ok := fs.result(id); !ok || res.RetryCount == nil || *res.RetryCount != want {
			t.Errorf("%s: result %+v (%v), want retry_count %d", id, res, ok, want)
		}
	}
}
