package server

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/me/gowe/internal/ui"
	"github.com/me/gowe/pkg/model"
)

// PUT /api/v1/admin/submissions/{id}/priority (#419): server admins only,
// top-level submissions only, -100..100; the change is logged.
func TestSetSubmissionPriority_Handler(t *testing.T) {
	srv, st, _ := newManagedGroupServer(t) // g: manager mgr
	var logs bytes.Buffer
	srv.logger = slog.New(slog.NewTextHandler(&logs, nil))
	ctx := context.Background()
	robotToken, _ := mintServiceToken(t, st, "robot", nil)
	worker, q := model.ExecutorTypeWorker, model.TaskStateQueued
	seedActiveTask(t, st, "sub_top", "", "t_proxy", "plain", "", model.ExecutorTypeSubworkflow, model.TaskStateRunning, "", false)
	seedActiveTask(t, st, "sub_child", "t_proxy", "t_child", "plain", "g", worker, q, "", false)
	seedActiveTask(t, st, "sub_top", "", "t_top", "plain", "g", worker, q, "", false)
	path := func(id string) string { return "/api/v1/admin/submissions/" + id + "/priority" }

	// Refused before anything changes.
	for _, c := range []struct {
		name, token, id, body string
		code                  int
		msg                   string
	}{
		{"anonymous", "", "sub_top", `{"priority":5}`, http.StatusForbidden, ""},
		{"owner", plainToken, "sub_top", `{"priority":5}`, http.StatusForbidden, ""},
		{"group manager", mgrToken, "sub_top", `{"priority":5}`, http.StatusForbidden, ""},
		{"service identity", robotToken, "sub_top", `{"priority":5}`, http.StatusForbidden, ""},
		{"child", adminAuthToken, "sub_child", `{"priority":5}`, http.StatusBadRequest, "top-level submission sub_top"},
		{"unknown", adminAuthToken, "sub_nope", `{"priority":5}`, http.StatusNotFound, ""},
		{"too high", adminAuthToken, "sub_top", `{"priority":101}`, http.StatusBadRequest, "between -100 and 100"},
		{"too low", adminAuthToken, "sub_top", `{"priority":-101}`, http.StatusBadRequest, "between -100 and 100"},
		{"missing", adminAuthToken, "sub_top", `{}`, http.StatusBadRequest, "priority"},
		{"not a number", adminAuthToken, "sub_top", `{"priority":"high"}`, http.StatusBadRequest, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, _ := mgDo(t, srv, "PUT", path(c.id), c.body, c.token)
			if w.Code != c.code || !strings.Contains(w.Body.String(), c.msg) {
				t.Errorf("PUT = %d %s, want %d containing %q", w.Code, w.Body.String(), c.code, c.msg)
			}
		})
	}
	for _, id := range []string{"sub_top", "sub_child"} {
		if sub, err := st.GetSubmission(ctx, id); err != nil || sub.Priority != 0 {
			t.Fatalf("%s after refusals: %+v, %v; want priority 0", id, sub, err)
		}
	}

	w, env := mgDo(t, srv, "PUT", path("sub_top"), `{"priority":42}`, adminAuthToken)
	if w.Code != http.StatusOK {
		t.Fatalf("admin PUT = %d %s", w.Code, w.Body.String())
	}
	if got := decode[ui.SubmissionPriorityChange](t, env); got != (ui.SubmissionPriorityChange{SubmissionID: "sub_top", OldPriority: 0, Priority: 42}) {
		t.Errorf("answer = %+v", got)
	}
	for _, id := range []string{"sub_top", "sub_child"} {
		if sub, err := st.GetSubmission(ctx, id); err != nil || sub.Priority != 42 {
			t.Errorf("%s: %+v, %v; want priority 42", id, sub, err)
		}
	}
	if tk, _ := st.GetTask(ctx, "t_child"); tk == nil || tk.SubmissionPriority != 42 {
		t.Errorf("child task: %+v, want submission priority 42", tk)
	}
	log := logs.String()
	if !strings.Contains(log, "submission priority changed") || !strings.Contains(log, "submission_id=sub_top") ||
		!strings.Contains(log, "by=admin") || !strings.Contains(log, "old=0") || !strings.Contains(log, "new=42") {
		t.Errorf("log does not record who, old and new: %s", log)
	}

	// The submission JSON and the active tasks list show it.
	w, env = mgDo(t, srv, "GET", "/api/v1/submissions/sub_top", "", adminAuthToken)
	if w.Code != http.StatusOK || !strings.Contains(string(env.Data), `"priority":42`) {
		t.Errorf("GET submission = %d %s, want priority 42", w.Code, env.Data)
	}
	w, env = mgDo(t, srv, "GET", activeTasksPath, "", adminAuthToken)
	body := decode[model.ActiveTaskList](t, env)
	for _, e := range body.Tasks {
		if (e.TaskID == "t_top" || e.TaskID == "t_child") && e.SubmissionPriority != 42 {
			t.Errorf("active entry %s submission_priority = %d, want 42", e.TaskID, e.SubmissionPriority)
		}
	}
}
