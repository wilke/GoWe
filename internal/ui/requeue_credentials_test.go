package ui

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

// fakeRequeueCreds stands in for the scheduler's credential policy: it
// attaches a credential, or refuses with refuse.
type fakeRequeueCreds struct {
	refuse string
	calls  int
}

func (f *fakeRequeueCreds) AttachRequeueCredentials(_ context.Context, task *model.Task, sub *model.Submission) error {
	f.calls++
	if sub == nil || sub.ID != task.SubmissionID {
		return errors.New("wrong submission")
	}
	if f.refuse != "" {
		return errors.New(f.refuse)
	}
	if task.RuntimeHints == nil {
		task.RuntimeHints = &model.RuntimeHints{}
	}
	task.RuntimeHints.StagerOverrides = &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: "tok-requeued-0123456789"}}
	return nil
}

// Resume and recompute put a FAILED task back in the queue through the
// credential policy: it gets its credential again, or, refused (e.g. an
// expired token), stays FAILED with the reason reported.
func TestRequeueHandlers_ReattachCredentials(t *testing.T) {
	owner := &model.Session{ID: "s1", Username: testWSUser, Role: "user"}
	const refusal = "submission token expired at 2026-12-09T11:00:00Z"
	for _, handler := range []string{"resume", "recompute-failed", "task-recompute"} {
		t.Run(handler+": credential attached", func(t *testing.T) {
			st := setupTestStore(t)
			defer st.Close()
			sub := seedRecomputeTestSubmission(t, st, "sub_rq", model.SubmissionStateFailed, testWSUser)
			seedFailedTaskIn(t, st, "task_rq", sub.ID, model.ExecutorTypeWorker, "default")
			creds := &fakeRequeueCreds{}
			u := New(st, quietLogger(), Config{Credentials: creds})

			w := callRequeue(t, u, handler, sub.ID, "task_rq", owner)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
			}
			got, err := st.GetTask(context.Background(), "task_rq")
			if err != nil {
				t.Fatal(err)
			}
			if got.State != model.TaskStateQueued || creds.calls != 1 {
				t.Fatalf("state = %s, policy calls = %d", got.State, creds.calls)
			}
			h := got.RuntimeHints
			if h == nil || h.StagerOverrides == nil || h.StagerOverrides.HTTPCredential == nil || h.StagerOverrides.HTTPCredential.Token != "tok-requeued-0123456789" {
				t.Errorf("requeued task has no credential: %+v", h)
			}
		})
		t.Run(handler+": refused", func(t *testing.T) {
			st := setupTestStore(t)
			defer st.Close()
			sub := seedRecomputeTestSubmission(t, st, "sub_rq", model.SubmissionStateFailed, testWSUser)
			seedFailedTaskIn(t, st, "task_rq", sub.ID, model.ExecutorTypeWorker, "default")
			u := New(st, quietLogger(), Config{Credentials: &fakeRequeueCreds{refuse: refusal}})

			w := callRequeue(t, u, handler, sub.ID, "task_rq", owner)
			if w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
			}
			if body := w.Body.String(); !strings.Contains(body, refusal) {
				t.Errorf("body = %q, want the reason", body)
			}
			if got := taskStateOf(t, st, "task_rq"); got != model.TaskStateFailed {
				t.Errorf("task state = %s, want unchanged FAILED", got)
			}
			if got := submissionStateOf(t, st, sub.ID); got != model.SubmissionStateFailed {
				t.Errorf("submission state = %s, want unchanged FAILED", got)
			}
		})
	}
}
