package server

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// GET /api/v1/tasks/active: who sees which active tasks (ListActiveTasks).

const activeTasksPath = "/api/v1/tasks/active"

// seedActiveTask stores a RUNNING submission subID by owner (a child of
// parentTask when set) unless it exists, and a QUEUED task id of it of
// executor exec in worker group group, carrying a secret and a credential.
func seedActiveTask(t *testing.T, st store.Store, subID, parentTask, id, owner, group string, exec model.ExecutorType) {
	t.Helper()
	ctx := context.Background()
	if got, _ := st.GetSubmission(ctx, subID); got == nil {
		if err := st.CreateSubmission(ctx, &model.Submission{
			ID: subID, WorkflowID: "wf_" + subID, WorkflowName: "wf-" + subID, State: model.SubmissionStateRunning,
			Inputs: map[string]any{}, Outputs: map[string]any{}, SubmittedBy: owner, ParentTaskID: parentTask,
			CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.CreateTask(ctx, &model.Task{
		ID: id, SubmissionID: subID, StepID: "s", State: model.TaskStateQueued, ExecutorType: exec,
		Inputs: map[string]any{"in": "input-doc"}, Outputs: map[string]any{}, Job: map[string]any{"j": "job-doc"},
		ScatterIndex: -1, CreatedAt: time.Now().UTC(),
		RuntimeHints: &model.RuntimeHints{
			WorkerGroup: group,
			Secrets:     map[string]string{"HF_TOKEN": leakTestSecretValue},
			StagerOverrides: &model.StagerOverrides{
				HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: leakTestBearerValue},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
}

// The visibility matrix: admin all; a user their own submissions' tasks
// (a child submission's included) plus the worker tasks of the groups they
// manage; a service identity only its own; anonymous 401. Totals count only
// what is seen; credentials are scrubbed for everyone; documents are left
// out for non-admins.
func TestListVisibleActiveTasks(t *testing.T) {
	srv, st, _ := newManagedGroupServer(t) // g: manager mgr; h: no manager
	robotToken, _ := mintServiceToken(t, st, "robot", nil)
	robot := model.ServiceUsername("robot")
	seedActiveTask(t, st, "sub_own", "", "t_own", "plain", "h", model.ExecutorTypeWorker)
	seedActiveTask(t, st, "sub_own", "", "t_proxy", "plain", "", model.ExecutorTypeSubworkflow)
	seedActiveTask(t, st, "sub_own_child", "t_proxy", "t_child", "plain", "", model.ExecutorTypeLocal)
	seedActiveTask(t, st, "sub_g", "", "t_g", "alice", "g", model.ExecutorTypeWorker)
	seedActiveTask(t, st, "sub_g", "", "t_g_local", "alice", "g", model.ExecutorTypeLocal)
	seedActiveTask(t, st, "sub_robot", "", "t_robot", robot, "g", model.ExecutorTypeWorker)
	seedActiveTask(t, st, "sub_other", "", "t_other", "bob", "h", model.ExecutorTypeWorker)

	tests := []struct {
		name  string
		token string
		code  int
		want  string
		docs  bool
	}{
		{"admin", adminAuthToken, http.StatusOK, "t_child,t_g,t_g_local,t_other,t_own,t_robot", true},
		{"owner incl. child submission", plainToken, http.StatusOK, "t_child,t_own", false},
		{"group manager", mgrToken, http.StatusOK, "t_g,t_robot", false},
		{"other user", "un=carol|tokenid=t-carol|expiry=4102444800|sig=c", http.StatusOK, "", false},
		{"service identity", robotToken, http.StatusOK, "t_robot", false},
		{"anonymous", "", http.StatusUnauthorized, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, env := mgDo(t, srv, "GET", activeTasksPath, "", tt.token)
			if w.Code != tt.code {
				t.Fatalf("GET = %d %s, want %d", w.Code, w.Body.String(), tt.code)
			}
			if tt.code != http.StatusOK {
				return
			}
			assertNoSecretLeak(t, w.Body.Bytes(), tt.name)
			body := decode[model.ActiveTaskList](t, env)
			ids := make([]string, len(body.Tasks))
			for i, e := range body.Tasks {
				ids[i] = e.ID
			}
			sort.Strings(ids)
			if got := strings.Join(ids, ","); got != tt.want {
				t.Errorf("tasks = %q, want %q", got, tt.want)
			}
			if n := len(body.Tasks); body.Total != n || body.Counts[model.TaskStateQueued] != n || body.Truncated {
				t.Errorf("total = %d, counts = %v, truncated = %v, want %d listed", body.Total, body.Counts, body.Truncated, n)
			}
			raw := string(env.Data)
			if hasDocs := strings.Contains(raw, "job-doc") && strings.Contains(raw, "input-doc"); hasDocs != (tt.docs && len(ids) > 0) {
				t.Errorf("documents in the answer = %v, want %v: %s", hasDocs, tt.docs, raw)
			}
		})
	}

	t.Run("state filter", func(t *testing.T) {
		for _, c := range []struct {
			query string
			code  int
			n     int
		}{
			{"?state=queued", http.StatusOK, 2},
			{"?state=running", http.StatusOK, 0},
			{"?state=all", http.StatusOK, 2},
			{"?state=done", http.StatusBadRequest, 0},
		} {
			w, env := mgDo(t, srv, "GET", activeTasksPath+c.query, "", plainToken)
			if w.Code != c.code {
				t.Fatalf("%s: GET = %d %s", c.query, w.Code, w.Body.String())
			}
			if c.code == http.StatusOK {
				if got := decode[model.ActiveTaskList](t, env); len(got.Tasks) != c.n || got.Total != c.n {
					t.Errorf("%s: %d tasks, total %d, want %d", c.query, len(got.Tasks), got.Total, c.n)
				}
			}
		}
	})
}
