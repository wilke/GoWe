package server

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// GET /api/v1/tasks/active: who sees which active tasks (ListActiveTasks),
// and that every caller gets the hand-picked entry only.

const activeTasksPath = "/api/v1/tasks/active"

// Markers of task content no entry may carry.
const (
	activeOutputDest = "ws:///marker-output-destination/"
	activeExprLib    = "function markerExpressionLib() {}"
	activeHeader     = "X-Marker-Header-Value"
	activeEnvName    = "MARKER_SECRET_ENV_NAME"
	activeInputDoc   = "marker-input-doc"
	activeJobDoc     = "marker-job-doc"
)

// seedActiveTask stores a RUNNING submission subID by owner (a child of
// parentTask when set) unless it exists, and a task id of it of executor
// exec in state and worker group group (RUNNING: on workerID), carrying
// documents, a secret, a credential, headers, an output destination and an
// expression library. service makes it a gowe:Service task.
func seedActiveTask(t *testing.T, st store.Store, subID, parentTask, id, owner, group string,
	exec model.ExecutorType, state model.TaskState, workerID string, service bool) {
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
	tk := &model.Task{
		ID: id, SubmissionID: subID, StepID: "s", State: state, ExecutorType: exec,
		Inputs: map[string]any{"in": activeInputDoc}, Outputs: map[string]any{}, Job: map[string]any{"j": activeJobDoc},
		ScatterIndex: -1, CreatedAt: time.Now().UTC(),
		RuntimeHints: &model.RuntimeHints{
			WorkerGroup:       group,
			OutputDestination: activeOutputDest,
			ExpressionLib:     []string{activeExprLib},
			SecretEnvNames:    []string{activeEnvName},
			Secrets:           map[string]string{activeEnvName: leakTestSecretValue},
			StagerOverrides: &model.StagerOverrides{
				HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: leakTestBearerValue},
				HTTPHeaders:    map[string]string{"X-Marker": activeHeader},
			},
		},
	}
	if service {
		tk.RuntimeHints.Service = &model.ServiceSpec{PortInput: "port"}
	}
	if state == model.TaskStateRunning {
		started := time.Now().UTC().Add(-time.Minute)
		tk.StartedAt, tk.ExternalID = &started, workerID
	}
	if err := st.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}
}

// entryKeys are the JSON keys an entry may have.
var entryKeys = map[string]bool{
	"task_id": true, "submission_id": true, "step_id": true, "scatter_index": true, "state": true,
	"executor_type": true, "worker_group": true, "submission_priority": true, "priority": true, "created_at": true, "started_at": true,
	"owner": true, "workflow_name": true, "worker_name": true,
	"charged_cores": true, "charged_ram_mb": true, "charged_gpus": true, "wait_reason": true,
}

// checkEntryKeys fails when an entry of the answer has a key outside
// entryKeys, or the answer one outside its own.
func checkEntryKeys(t *testing.T, raw json.RawMessage) {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	for k := range top {
		if k != "tasks" && k != "total" && k != "truncated" && k != "counts" {
			t.Errorf("unexpected answer key %q", k)
		}
	}
	var tasks []map[string]json.RawMessage
	if err := json.Unmarshal(top["tasks"], &tasks); err != nil {
		t.Fatal(err)
	}
	for _, e := range tasks {
		for k := range e {
			if !entryKeys[k] {
				t.Errorf("unexpected entry key %q", k)
			}
		}
	}
}

// The visibility matrix: admin all; a user their own submissions' tasks
// (a child submission's included) plus the worker tasks of the groups they
// manage; a service identity only its own; anonymous 401. Totals count only
// what is seen. Every caller, admins included, gets entry fields only: no
// documents, hints, secrets or credentials.
func TestListVisibleActiveTasks(t *testing.T) {
	srv, st, _ := newManagedGroupServer(t) // g: manager mgr; h: no manager
	ctx := context.Background()
	now := time.Now().UTC()
	if err := st.CreateWorker(ctx, &model.Worker{
		ID: "wrk_svc", Name: "svc-node", Hostname: "svc.example", Group: "g", State: model.WorkerStateOnline,
		Runtime: model.RuntimeNone, LastSeen: now, RegisteredAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	robotToken, _ := mintServiceToken(t, st, "robot", nil)
	robot := model.ServiceUsername("robot")
	q, run, sched := model.TaskStateQueued, model.TaskStateRunning, model.TaskStateScheduled
	worker, local := model.ExecutorTypeWorker, model.ExecutorTypeLocal
	seedActiveTask(t, st, "sub_own", "", "t_own", "plain", "h", worker, run, "wrk_svc", false)
	seedActiveTask(t, st, "sub_own", "", "t_proxy", "plain", "", model.ExecutorTypeSubworkflow, run, "", false)
	seedActiveTask(t, st, "sub_own_child", "t_proxy", "t_child", "plain", "", local, sched, "", false)
	seedActiveTask(t, st, "sub_g", "", "t_g", "alice", "g", worker, q, "", false)
	seedActiveTask(t, st, "sub_g", "", "t_g_svc", "alice", "g", worker, run, "wrk_svc", true)
	seedActiveTask(t, st, "sub_g", "", "t_g_local", "alice", "g", local, q, "", false)
	seedActiveTask(t, st, "sub_robot", "", "t_robot", robot, "g", worker, q, "", false)
	seedActiveTask(t, st, "sub_other", "", "t_other", "bob", "h", worker, q, "", false)
	seedActiveTask(t, st, "sub_plain2", "", "t_plain2", "plain2", "h", worker, q, "", false)
	seedActiveTask(t, st, "sub_Plain", "", "t_Plain", "Plain", "h", worker, q, "", false)

	tests := []struct {
		name   string
		token  string
		code   int
		want   string
		counts map[model.TaskState]int
	}{
		{"admin", adminAuthToken, http.StatusOK, "t_Plain,t_child,t_g,t_g_local,t_g_svc,t_other,t_own,t_plain2,t_robot",
			map[model.TaskState]int{sched: 1, q: 6, run: 2}},
		{"owner incl. child submission, not plain2 or Plain", plainToken, http.StatusOK, "t_child,t_own",
			map[model.TaskState]int{sched: 1, run: 1}},
		{"group manager", mgrToken, http.StatusOK, "t_g,t_g_svc,t_robot", map[model.TaskState]int{q: 2, run: 1}},
		{"other user", "un=carol|tokenid=t-carol|expiry=4102444800|sig=c", http.StatusOK, "", nil},
		{"service identity", robotToken, http.StatusOK, "t_robot", map[model.TaskState]int{q: 1}},
		{"anonymous", "", http.StatusUnauthorized, "", nil},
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
			raw := string(env.Data)
			for _, s := range []string{leakTestSecretValue, leakTestBearerValue, activeOutputDest, activeExprLib,
				activeHeader, activeEnvName, activeInputDoc, activeJobDoc, "runtime_hints", "external_id"} {
				if strings.Contains(raw, s) {
					t.Errorf("answer contains %q: %s", s, raw)
				}
			}
			checkEntryKeys(t, env.Data)
			body := decode[model.ActiveTaskList](t, env)
			ids := make([]string, len(body.Tasks))
			for i, e := range body.Tasks {
				ids[i] = e.TaskID
				if e.TaskID == "t_g_svc" && e.WorkerName != "svc-node" {
					t.Errorf("t_g_svc worker = %q, want svc-node", e.WorkerName)
				}
			}
			sort.Strings(ids)
			if got := strings.Join(ids, ","); got != tt.want {
				t.Errorf("tasks = %q, want %q", got, tt.want)
			}
			if body.Total != len(ids) || body.Truncated {
				t.Errorf("total = %d, truncated = %v, want %d", body.Total, body.Truncated, len(ids))
			}
			for _, s := range model.ActiveTaskStates {
				if body.Counts[s] != tt.counts[s] {
					t.Errorf("counts[%s] = %d, want %d", s, body.Counts[s], tt.counts[s])
				}
			}
		})
	}

	t.Run("state filter", func(t *testing.T) {
		for _, c := range []struct {
			query string
			code  int
			want  string
		}{
			{"?state=queued", http.StatusOK, "t_child"},
			{"?state=running", http.StatusOK, "t_own"},
			{"?state=all", http.StatusOK, "t_child,t_own"},
			{"?state=done", http.StatusBadRequest, ""},
		} {
			w, env := mgDo(t, srv, "GET", activeTasksPath+c.query, "", plainToken)
			if w.Code != c.code {
				t.Fatalf("%s: GET = %d %s", c.query, w.Code, w.Body.String())
			}
			if c.code != http.StatusOK {
				continue
			}
			got := decode[model.ActiveTaskList](t, env)
			ids := make([]string, len(got.Tasks))
			for i, e := range got.Tasks {
				ids[i] = e.TaskID
			}
			sort.Strings(ids)
			if s := strings.Join(ids, ","); s != c.want || got.Total != len(ids) {
				t.Errorf("%s: tasks %q total %d, want %q", c.query, s, got.Total, c.want)
			}
		}
	})
}

// A task whose submission row is gone is listed to server admins only: not
// to its former owner, not to a manager of its group.
func TestListVisibleActiveTasks_SubmissionRowGone(t *testing.T) {
	srv, st, raw := newFileManagedGroupServer(t) // g: manager mgr
	seedActiveTask(t, st, "sub_gone", "", "t_gone", "plain", "g", model.ExecutorTypeWorker, model.TaskStateQueued, "", false)
	if _, err := raw.ExecContext(context.Background(), `DELETE FROM submissions WHERE id = ?`, "sub_gone"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, token string
		n           int
	}{
		{"admin", adminAuthToken, 1},
		{"former owner", plainToken, 0},
		{"manager of its group", mgrToken, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, env := mgDo(t, srv, "GET", activeTasksPath, "", c.token)
			if w.Code != http.StatusOK {
				t.Fatalf("GET = %d %s", w.Code, w.Body.String())
			}
			if got := decode[model.ActiveTaskList](t, env); len(got.Tasks) != c.n || got.Total != c.n {
				t.Errorf("%d tasks, total %d, want %d", len(got.Tasks), got.Total, c.n)
			}
		})
	}
}
