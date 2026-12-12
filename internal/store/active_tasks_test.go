package store

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// ListActiveTasks: the visibility filter, the state filter, the cap and the
// totals, the worker name and the workflow name.

// activeTask returns a task of subID of executor exec in state, of worker
// group group, created age ago; a RUNNING worker task runs on workerID.
func activeTask(id, subID string, exec model.ExecutorType, state model.TaskState, group, workerID string, age time.Duration) *model.Task {
	tk := sampleTask(subID)
	tk.ID, tk.ExecutorType, tk.State, tk.BVBRCAppID, tk.ScatterIndex = id, exec, state, "", -1
	tk.CreatedAt = time.Now().UTC().Add(-age).Truncate(time.Millisecond)
	tk.RuntimeHints = &model.RuntimeHints{WorkerGroup: group}
	if state == model.TaskStateRunning {
		started := tk.CreatedAt.Add(time.Second)
		tk.StartedAt = &started
		tk.ExternalID = workerID
	}
	if state.IsTerminal() {
		done := time.Now().UTC()
		tk.CompletedAt = &done
	}
	return tk
}

// seedActiveTasks stores workflow wf_a ("wf-alpha"), worker wrk_1
// ("node-1"), submissions sub_a (alice, of wf_a), its child sub_a_child
// (alice, as the scheduler sets it), sub_b (bob), sub_c (carol), and tasks
//
//	a_run       sub_a       worker      RUNNING   g1  on wrk_1
//	a_proxy     sub_a       subworkflow RUNNING        (never listed)
//	a_child_q   sub_a_child local       QUEUED
//	b_q         sub_b       worker      QUEUED    g1
//	b_local     sub_b       local       PENDING   g1  (not a worker task)
//	c_sched     sub_c       worker      SCHEDULED g2
//	c_done      sub_c       worker      SUCCESS   g1  (never listed)
func seedActiveTasks(t *testing.T, st *SQLStore) {
	t.Helper()
	ctx := context.Background()
	wf := sampleWorkflow()
	wf.ID, wf.Name = "wf_a", "wf-alpha"
	if err := st.CreateWorkflow(ctx, wf); err != nil {
		t.Fatal(err)
	}
	mustCreateWorker(t, st, chargeWorker("wrk_1", func(w *model.Worker) { w.Name = "node-1" }))
	for _, s := range []struct{ id, wf, owner, parent string }{
		{"sub_a", "wf_a", "alice", ""},
		{"sub_a_child", "wf_child", "alice", "a_proxy"},
		{"sub_b", "wf_b", "bob", ""},
		{"sub_c", "wf_c", "carol", ""},
	} {
		sub := sampleSubmission(s.wf)
		sub.ID, sub.State, sub.SubmittedBy, sub.ParentTaskID = s.id, model.SubmissionStateRunning, s.owner, s.parent
		sub.WorkflowName = "name-of-" + s.id
		if err := st.CreateSubmission(ctx, sub); err != nil {
			t.Fatal(err)
		}
	}
	for _, tk := range []*model.Task{
		activeTask("a_run", "sub_a", model.ExecutorTypeWorker, model.TaskStateRunning, "g1", "wrk_1", 7*time.Minute),
		activeTask("a_proxy", "sub_a", model.ExecutorTypeSubworkflow, model.TaskStateRunning, "", "", 6*time.Minute),
		activeTask("a_child_q", "sub_a_child", model.ExecutorTypeLocal, model.TaskStateQueued, "", "", 5*time.Minute),
		activeTask("b_q", "sub_b", model.ExecutorTypeWorker, model.TaskStateQueued, "g1", "", 4*time.Minute),
		activeTask("b_local", "sub_b", model.ExecutorTypeLocal, model.TaskStatePending, "g1", "", 3*time.Minute),
		activeTask("c_sched", "sub_c", model.ExecutorTypeWorker, model.TaskStateScheduled, "g2", "", 2*time.Minute),
		activeTask("c_done", "sub_c", model.ExecutorTypeWorker, model.TaskStateSuccess, "g1", "wrk_1", time.Minute),
	} {
		mustCreateTask(t, st, tk)
	}
}

// activeIDs returns the listed task ids, sorted unless ordered.
func activeIDs(l *model.ActiveTaskList, ordered bool) string {
	ids := make([]string, len(l.Tasks))
	for i, e := range l.Tasks {
		ids[i] = e.TaskID
	}
	if !ordered {
		sort.Strings(ids)
	}
	return strings.Join(ids, ",")
}

func TestListActiveTasks_Filters(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	seedActiveTasks(t, st)

	tests := []struct {
		name      string
		opts      model.ActiveTaskListOptions
		want      string
		total     int
		truncated bool
		counts    [4]int // PENDING, SCHEDULED, QUEUED, RUNNING
		ordered   bool   // want is in queue order
	}{
		{"admin all", model.ActiveTaskListOptions{}, "a_child_q,a_run,b_local,b_q,c_sched", 5, false, [4]int{1, 1, 2, 1}, false},
		{"owner incl. child submission", model.ActiveTaskListOptions{Owner: "alice"}, "a_child_q,a_run", 2, false, [4]int{0, 0, 1, 1}, false},
		{"manager of g1 (worker tasks only)", model.ActiveTaskListOptions{Owner: "mgr", Groups: []string{"g1"}}, "a_run,b_q", 2, false, [4]int{0, 0, 1, 1}, false},
		{"owner or group", model.ActiveTaskListOptions{Owner: "carol", Groups: []string{"g1"}}, "a_run,b_q,c_sched", 3, false, [4]int{0, 1, 1, 1}, false},
		{"other user sees none", model.ActiveTaskListOptions{Owner: "dave"}, "", 0, false, [4]int{}, false},
		{"running", model.ActiveTaskListOptions{State: "running"}, "a_run", 1, false, [4]int{1, 1, 2, 1}, false},
		{"queued", model.ActiveTaskListOptions{State: "queued"}, "a_child_q,b_local,b_q,c_sched", 4, false, [4]int{1, 1, 2, 1}, false},
		{"all", model.ActiveTaskListOptions{State: "all", Owner: "bob"}, "b_local,b_q", 2, false, [4]int{1, 0, 1, 0}, false},
		// The first rows in queue order (oldest first) are the ones kept.
		{"cap", model.ActiveTaskListOptions{Limit: 2}, "a_run,a_child_q", 5, true, [4]int{1, 1, 2, 1}, true},
		{"cap queued", model.ActiveTaskListOptions{State: "queued", Limit: 3}, "a_child_q,b_q,b_local", 4, true, [4]int{1, 1, 2, 1}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := st.ListActiveTasks(ctx, tt.opts)
			if err != nil {
				t.Fatalf("ListActiveTasks: %v", err)
			}
			if ids := activeIDs(got, tt.ordered); ids != tt.want {
				t.Errorf("tasks = %q, want %q", ids, tt.want)
			}
			if got.Total != tt.total || got.Truncated != tt.truncated {
				t.Errorf("total = %d truncated = %v, want %d %v", got.Total, got.Truncated, tt.total, tt.truncated)
			}
			for i, s := range model.ActiveTaskStates {
				if n, ok := got.Counts[s]; !ok || n != tt.counts[i] {
					t.Errorf("counts[%s] = %d (present %v), want %d", s, n, ok, tt.counts[i])
				}
			}
		})
	}

	t.Run("unknown state", func(t *testing.T) {
		if _, err := st.ListActiveTasks(ctx, model.ActiveTaskListOptions{State: "done"}); err == nil {
			t.Error("want an error for an unknown state filter")
		}
	})
}

// Oldest first (equal priority), with the entry's fields: owner, workflow
// name (the workflow row's, else the submission's), worker name of a RUNNING
// worker task, group ("default" when the hint is empty).
func TestListActiveTasks_Fields(t *testing.T) {
	st := testStore(t)
	seedActiveTasks(t, st)
	got, err := st.ListActiveTasks(context.Background(), model.ActiveTaskListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if o := activeIDs(got, true); o != "a_run,a_child_q,b_q,b_local,c_sched" {
		t.Errorf("order = %s", o)
	}
	by := map[string]model.ActiveTaskEntry{}
	for _, e := range got.Tasks {
		by[e.TaskID] = e
	}
	if e := by["a_run"]; e.Owner != "alice" || e.WorkflowName != "wf-alpha" || e.WorkerName != "node-1" ||
		e.WorkerGroup != "g1" || e.State != model.TaskStateRunning || e.ExecutorType != model.ExecutorTypeWorker ||
		e.StartedAt == nil || e.CreatedAt.IsZero() || e.ScatterIndex != -1 || e.StepID != "assemble" || e.SubmissionID != "sub_a" {
		t.Errorf("a_run = %+v", e)
	}
	if e := by["a_child_q"]; e.WorkerGroup != "default" || e.StartedAt != nil || e.WorkerName != "" {
		t.Errorf("a_child_q = %+v", e)
	}
	if e := by["b_q"]; e.Owner != "bob" || e.WorkflowName != "name-of-sub_b" || e.WorkerName != "" {
		t.Errorf("b_q = %+v", e)
	}
}

// Edges: exact username match, a submission row gone, unreadable or empty
// hints (group "default", the list still answers), a RUNNING service's
// worker name.
func TestListActiveTasks_Edges(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	mustCreateWorker(t, st, svcWorker("wrk_s", true, func(w *model.Worker) { w.Name = "svc-node" }))
	for _, s := range []struct{ id, owner string }{
		{"sub_al", "alice"}, {"sub_al2", "alice2"}, {"sub_AL", "Alice"}, {"sub_gone", "alice"}, {"sub_x", "xavier"},
	} {
		listSub(t, st, s.id, "wf_x", s.owner, nil)
	}
	for _, tk := range []*model.Task{
		activeTask("t_al", "sub_al", model.ExecutorTypeWorker, model.TaskStateQueued, "g1", "", 6*time.Minute),
		activeTask("t_al2", "sub_al2", model.ExecutorTypeWorker, model.TaskStateQueued, "g1", "", 5*time.Minute),
		activeTask("t_AL", "sub_AL", model.ExecutorTypeWorker, model.TaskStateQueued, "g1", "", 4*time.Minute),
		activeTask("t_gone", "sub_gone", model.ExecutorTypeWorker, model.TaskStateQueued, "g1", "", 3*time.Minute),
		activeTask("t_bad", "sub_x", model.ExecutorTypeWorker, model.TaskStateQueued, "g1", "", 2*time.Minute),
		activeTask("t_empty", "sub_x", model.ExecutorTypeWorker, model.TaskStateQueued, "g1", "", time.Minute),
		listSvc(t, "svc_run", "sub_x", "llm", model.TaskStateRunning, "wrk_s", 30*time.Second),
	} {
		mustCreateTask(t, st, tk)
	}
	for _, c := range []struct {
		q string
		a []any
	}{
		{`UPDATE tasks SET runtime_hints = ? WHERE id = ?`, []any{`{"worker_group": "g1"`, "t_bad"}},
		{`UPDATE tasks SET runtime_hints = ? WHERE id = ?`, []any{``, "t_empty"}},
		{`DELETE FROM submissions WHERE id = ?`, []any{"sub_gone"}},
	} {
		if _, err := st.db.ExecContext(ctx, c.q, c.a...); err != nil {
			t.Fatalf("%s: %v", c.q, err)
		}
	}

	tests := []struct {
		name string
		opts model.ActiveTaskListOptions
		want string
	}{
		{"admin sees all", model.ActiveTaskListOptions{}, "svc_run,t_AL,t_al,t_al2,t_bad,t_empty,t_gone"},
		{"alice: exact name, not alice2 or Alice, not a gone submission", model.ActiveTaskListOptions{Owner: "alice"}, "t_al"},
		{"manager of g1: not a gone submission", model.ActiveTaskListOptions{Owner: "mgr", Groups: []string{"g1"}}, "t_AL,t_al,t_al2"},
		{"unreadable or empty hints: group default", model.ActiveTaskListOptions{Owner: "mgr", Groups: []string{"default"}}, "t_bad,t_empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := st.ListActiveTasks(ctx, tt.opts)
			if err != nil {
				t.Fatalf("ListActiveTasks: %v", err)
			}
			if ids := activeIDs(got, false); ids != tt.want {
				t.Errorf("tasks = %q, want %q", ids, tt.want)
			}
		})
	}

	got, err := st.ListActiveTasks(ctx, model.ActiveTaskListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range got.Tasks {
		switch e.TaskID {
		case "svc_run":
			if e.WorkerName != "svc-node" || e.WorkerGroup != "llm" || e.Owner != "xavier" {
				t.Errorf("svc_run = %+v", e)
			}
		case "t_bad", "t_empty":
			if e.WorkerGroup != "default" {
				t.Errorf("%s group = %q, want default", e.TaskID, e.WorkerGroup)
			}
		case "t_gone":
			if e.Owner != "" || e.WorkflowName != "" {
				t.Errorf("t_gone = %+v", e)
			}
		}
	}
}
