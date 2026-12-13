package ui

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/validate"
	"github.com/me/gowe/pkg/model"
)

// fakeHostExecutors refuses every server host executor to everyone but
// "root" (the server's policy is tested in internal/server).
type fakeHostExecutors struct{}

func (fakeHostExecutors) HostExecutorAllowed(username string, t model.ExecutorType) bool {
	return !model.IsServerHostExecutor(t) || username == "root"
}

func (f fakeHostExecutors) CheckHostExecutors(username string, wf *model.Workflow) error {
	for _, s := range wf.Steps {
		exec := model.ExecutorTypeLocal
		if s.Hints != nil && s.Hints.ExecutorType != "" {
			exec = s.Hints.ExecutorType
		}
		if !f.HostExecutorAllowed(username, exec) {
			return errors.New(model.HostExecutorDenied)
		}
	}
	return nil
}

// The UI submission path refuses a server host executor like the REST API.
func TestHandleSubmissionCreatePost_HostExecutors(t *testing.T) {
	tests := []struct {
		name     string
		user     string
		exec     model.ExecutorType
		wantDeny bool
	}{
		{"plain user, local: refused", "mallory", model.ExecutorTypeLocal, true},
		{"admin, local: accepted", "root", model.ExecutorTypeLocal, false},
		{"plain user, worker: accepted", "mallory", model.ExecutorTypeWorker, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := setupTestStore(t)
			defer st.Close()
			u := New(st, slog.Default(), Config{InputValidation: validate.ModeOff, HostExecutors: fakeHostExecutors{}})
			now := time.Now().UTC()
			wf := &model.Workflow{ID: "wf_host", Name: "host-wf", Class: "Workflow", CWLVersion: "v1.2",
				Steps:     []model.Step{{ID: "s", Hints: &model.StepHints{ExecutorType: tt.exec}}},
				CreatedAt: now, UpdatedAt: now}
			if err := st.CreateWorkflow(t.Context(), wf); err != nil {
				t.Fatal(err)
			}
			sess := &model.Session{ID: "s1", Username: tt.user, Role: "user"}
			form := url.Values{}
			form.Set("workflow_id", wf.ID)
			rec := postSubmissionCreate(t, u, sess, form)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("status %d", rec.Code)
			}
			loc := rec.Header().Get("Location")
			if !tt.wantDeny {
				if !strings.HasPrefix(loc, "/submissions/sub_") {
					t.Errorf("must accept: %s", loc)
				}
				return
			}
			q, err := url.Parse(loc)
			if err != nil {
				t.Fatal(err)
			}
			want := string(model.ErrForbidden) + ": " + model.HostExecutorDenied
			if got := q.Query().Get("error"); !strings.Contains(loc, "/submissions/new") || got != want {
				t.Errorf("redirect %s: error = %q, want %q", loc, got, want)
			}
		})
	}
}

// Resume and recompute (requeueGroupDenied) refuse a server host executor
// task of a submitter who may not use it.
func TestRequeueGroupDenied_HostExecutors(t *testing.T) {
	tests := []struct {
		name string
		user string
		exec model.ExecutorType
		want string
	}{
		{"plain user, local: refused", "mallory", model.ExecutorTypeLocal, model.HostExecutorDenied},
		{"plain user, apptainer: refused", "mallory", model.ExecutorTypeApptainer, model.HostExecutorDenied},
		{"admin, local: allowed", "root", model.ExecutorTypeLocal, ""},
		{"plain user, worker: allowed", "mallory", model.ExecutorTypeWorker, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := setupTestStore(t)
			defer st.Close()
			u := New(st, slog.Default(), Config{HostExecutors: fakeHostExecutors{}})
			sub := &model.Submission{ID: "sub_h", SubmittedBy: tt.user}
			task := &model.Task{ID: "task_h", ExecutorType: tt.exec}
			if got := u.requeueGroupDenied(sub, task); got != tt.want {
				t.Errorf("requeueGroupDenied = %q, want %q", got, tt.want)
			}
		})
	}
}
