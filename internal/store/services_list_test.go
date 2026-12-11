package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// ListServices: one entry per service task, with its submission, workflow
// name, worker name and shown state.

// listSub stores a RUNNING submission id of workflow wfID by owner with
// labels.
func listSub(t *testing.T, st *SQLStore, id, wfID, owner string, labels map[string]string) {
	t.Helper()
	sub := sampleSubmission(wfID)
	sub.ID, sub.State, sub.SubmittedBy, sub.Labels = id, model.SubmissionStateRunning, owner, labels
	sub.WorkflowName = "sub-name-of-" + wfID
	if err := st.CreateSubmission(context.Background(), sub); err != nil {
		t.Fatalf("create submission %s: %v", id, err)
	}
}

// listSvc returns a service task id of submission subID in group, in state,
// created age ago; RUNNING ones run on workerID.
func listSvc(t *testing.T, id, subID, group string, state model.TaskState, workerID string, age time.Duration) *model.Task {
	t.Helper()
	tk := svcQueued(id, true, 0, 0, age)
	tk.SubmissionID = subID
	tk.RuntimeHints.WorkerGroup = group
	tk.RuntimeHints.InjectBVBRCToken = false
	tk.RuntimeHints.StagerOverrides = nil
	tk.State = state
	if state == model.TaskStateRunning || state.IsTerminal() {
		tk.ExternalID = workerID
		started := time.Now().UTC().Add(-age / 2)
		tk.StartedAt = &started
		tk.ChargedCores, tk.ChargedRamMB, tk.ChargedGPUs = intP(4), int64P(8192), intP(1)
	}
	if state.IsTerminal() {
		done := time.Now().UTC().Add(-time.Minute)
		tk.CompletedAt = &done
	}
	return tk
}

func listIDs(entries []model.ServiceListEntry) string {
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.TaskID
	}
	return strings.Join(ids, ",")
}

// seedServiceList stores: workflow wf_a (name "llm-a"), worker wrk_s (name
// "svc-node"), submissions sub_a (alice, project=alpha) and sub_b (bob,
// project=beta, team=alpha), and tasks
//
//	svc_new  sub_a group llm  RUNNING (newest)
//	svc_q    sub_b group gpu  QUEUED
//	svc_old  sub_a group llm  FAILED (ended)
//	plain    sub_a group llm  RUNNING, not a service
func seedServiceList(t *testing.T, st *SQLStore) {
	t.Helper()
	ctx := context.Background()
	wf := sampleWorkflow()
	wf.ID, wf.Name = "wf_a", "llm-a"
	if err := st.CreateWorkflow(ctx, wf); err != nil {
		t.Fatal(err)
	}
	mustCreateWorker(t, st, svcWorker("wrk_s", true, func(w *model.Worker) { w.Name = "svc-node" }))
	listSub(t, st, "sub_a", "wf_a", "alice", map[string]string{"project": "alpha"})
	listSub(t, st, "sub_b", "wf_gone", "bob", map[string]string{"project": "beta", "team": "alpha"})

	mustCreateTask(t, st, listSvc(t, "svc_new", "sub_a", "llm", model.TaskStateRunning, "wrk_s", time.Minute))
	mustCreateTask(t, st, listSvc(t, "svc_q", "sub_b", "gpu", model.TaskStateQueued, "", 2*time.Minute))
	old := listSvc(t, "svc_old", "sub_a", "llm", model.TaskStateFailed, "wrk_s", 3*time.Minute)
	old.Stderr = "INFO model server up\n  RuntimeError: CUDA out of memory\n"
	old.ExitCode = intP(1)
	mustCreateTask(t, st, old)
	plain := listSvc(t, "plain", "sub_a", "llm", model.TaskStateRunning, "wrk_s", 30*time.Second)
	plain.RuntimeHints.Service = nil
	mustCreateTask(t, st, plain)
}

func TestListServices_Filters(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	seedServiceList(t, st)

	tests := []struct {
		name string
		opts model.ServiceListOptions
		want string
	}{
		{"active only by default", model.ServiceListOptions{}, "svc_new,svc_q"},
		{"ended with IncludeEnded", model.ServiceListOptions{IncludeEnded: true}, "svc_new,svc_q,svc_old"},
		{"owner", model.ServiceListOptions{Owner: "alice", IncludeEnded: true}, "svc_new,svc_old"},
		{"owner other", model.ServiceListOptions{Owner: "carol"}, ""},
		{"group", model.ServiceListOptions{Groups: []string{"gpu"}}, "svc_q"},
		{"owner or group", model.ServiceListOptions{Owner: "bob", Groups: []string{"llm"}}, "svc_new,svc_q"},
		{"label key:value", model.ServiceListOptions{Labels: []string{"project:alpha"}}, "svc_new"},
		{"label value any key", model.ServiceListOptions{Labels: []string{"alpha"}}, "svc_new,svc_q"},
		{"labels all must match", model.ServiceListOptions{Labels: []string{"alpha", "project:beta"}}, "svc_q"},
		{"label no match", model.ServiceListOptions{Labels: []string{"project:gamma"}}, ""},
		{"limit", model.ServiceListOptions{IncludeEnded: true, Limit: 2}, "svc_new,svc_q"},
		{"limit clamped", model.ServiceListOptions{IncludeEnded: true, Limit: 100000}, "svc_new,svc_q,svc_old"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := st.ListServices(ctx, tt.opts)
			if err != nil {
				t.Fatalf("ListServices: %v", err)
			}
			if ids := listIDs(got); ids != tt.want {
				t.Errorf("ListServices(%+v) = %q, want %q", tt.opts, ids, tt.want)
			}
		})
	}
}

func TestListServices_Fields(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	seedServiceList(t, st)
	now := time.Now().UTC()
	rep := svcReport("svc_new", model.ServiceStateReady)
	rep.Host, rep.Port, rep.Scheme = "node1.example", 20001, "https"
	rep.GPUs = []model.ServiceGPU{{UUID: "GPU-x", Index: 3}}
	rep.ImageSHA256 = strings.Repeat("a", 64)
	mustUpdateStatuses(t, st, "wrk_s", now, rep)

	got, err := st.ListServices(ctx, model.ServiceListOptions{IncludeEnded: true})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]model.ServiceListEntry{}
	for _, e := range got {
		by[e.TaskID] = e
	}

	e := by["svc_new"]
	if e.SubmissionID != "sub_a" || e.WorkflowID != "wf_a" || e.WorkflowName != "llm-a" || e.Owner != "alice" ||
		e.WorkerGroup != "llm" || e.Labels["project"] != "alpha" || e.TaskState != model.TaskStateRunning {
		t.Errorf("svc_new identity = %+v", e)
	}
	if e.ServiceState != model.ServiceStateReady || e.URL != "https://node1.example:20001" ||
		len(e.GPUs) != 1 || e.GPUs[0].Index != 3 || e.ImageSHA256 != rep.ImageSHA256 {
		t.Errorf("svc_new status = %+v", e)
	}
	if e.WorkerID != "wrk_s" || e.WorkerName != "svc-node" || e.ChargedCores == nil || *e.ChargedCores != 4 ||
		e.ChargedRamMB == nil || *e.ChargedRamMB != 8192 || e.ChargedGPUs == nil || *e.ChargedGPUs != 1 {
		t.Errorf("svc_new worker/charges = %+v", e)
	}
	if e.ReadyAt == nil || e.UpdatedAt == nil || e.StartedAt == nil || e.SubmittedAt == nil || e.QueuedSince.IsZero() ||
		e.EndedAt != nil || e.StopRequested || e.Reason != "" {
		t.Errorf("svc_new times = %+v", e)
	}

	q := by["svc_q"]
	if q.ServiceState != "" || q.URL != "" || q.WorkerID != "" || q.QueuedSince.IsZero() || q.StartedAt != nil {
		t.Errorf("queued service = %+v", q)
	}
	if q.WorkflowName != "sub-name-of-wf_gone" {
		t.Errorf("workflow name without a workflow row = %q, want the submission's", q.WorkflowName)
	}

	old := by["svc_old"]
	if old.ServiceState != model.ServiceStateStopped || old.EndedAt == nil ||
		old.Reason != "exit code 1: RuntimeError: CUDA out of memory" {
		t.Errorf("ended service = %+v", old)
	}
}

// The shown state follows the task: lost while its worker is silent,
// stopping with a stop request, with or without a reported status.
func TestListServices_ShownState(t *testing.T) {
	setAt := func(t *testing.T, st *SQLStore, col, id string) {
		t.Helper()
		if _, err := st.db.ExecContext(context.Background(),
			`UPDATE tasks SET `+col+` = ? WHERE id = ?`, formatTime(time.Now().UTC()), id); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name       string
		col        string
		withStatus bool
		want       string
		stop       bool
	}{
		{"lost with status", "service_lost_at", true, model.ServiceStateLost, false},
		{"lost without status", "service_lost_at", false, model.ServiceStateLost, false},
		{"stop requested with status", "service_stop_requested_at", true, model.ServiceStateStopping, true},
		{"stop requested without status", "service_stop_requested_at", false, model.ServiceStateStopping, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			seedServiceList(t, st)
			if tt.withStatus {
				mustUpdateStatuses(t, st, "wrk_s", time.Now().UTC(), svcReport("svc_new", model.ServiceStateReady))
			}
			setAt(t, st, tt.col, "svc_new")
			got, err := st.ListServices(context.Background(), model.ServiceListOptions{Owner: "alice"})
			if err != nil || len(got) != 1 {
				t.Fatalf("ListServices = %+v, %v", got, err)
			}
			if got[0].ServiceState != tt.want || got[0].StopRequested != tt.stop {
				t.Errorf("state %q stop %v, want %q %v", got[0].ServiceState, got[0].StopRequested, tt.want, tt.stop)
			}
		})
	}
}

// The reason masks the task's credential and secrets and is cut.
func TestListServices_ReasonScrubbedAndCut(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	const userToken = "submitter-token-abcdef9876"
	sub := sampleSubmission("wf_x")
	sub.ID, sub.State, sub.SubmittedBy, sub.UserToken = "sub_s", model.SubmissionStateRunning, "alice", userToken
	if err := st.CreateSubmission(ctx, sub); err != nil {
		t.Fatal(err)
	}
	const token = "tok-very-secret-123456"
	tk := listSvc(t, "svc_s", "sub_s", "llm", model.TaskStateRunning, "wrk_s", time.Minute)
	tk.RuntimeHints.StagerOverrides = &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: token}}
	tk.RuntimeHints.Secrets = map[string]string{"HF_TOKEN": "hf_secret_value_42"}
	tk.Stderr = "auth with " + token + " and hf_secret_value_42 / " + userToken + " failed " + strings.Repeat("x", 400)
	mustCreateTask(t, st, tk)

	got, err := st.ListServices(ctx, model.ServiceListOptions{})
	if err != nil || len(got) != 1 {
		t.Fatalf("ListServices = %+v, %v", got, err)
	}
	r := got[0].Reason
	if strings.Contains(r, token) || strings.Contains(r, "hf_secret_value_42") || strings.Contains(r, userToken) ||
		strings.Count(r, "[REDACTED]") != 3 {
		t.Errorf("reason not scrubbed: %q", r)
	}
	if n := len([]rune(r)); n != model.MaxServiceReasonRunes || !strings.HasSuffix(r, "...") {
		t.Errorf("reason length %d (suffix %q), want %d ending in ...", n, r[len(r)-3:], model.MaxServiceReasonRunes)
	}
}

// execSQL runs one statement on the store's database.
func execSQL(t *testing.T, st *SQLStore, query string, args ...any) {
	t.Helper()
	if _, err := st.db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// Rows the services list must cope with: a cancelled submission whose
// service is stopping, a worker row or a submission row that is gone, equal
// creation times.
func TestListServices_EdgeRows(t *testing.T) {
	ctx := context.Background()
	list := func(t *testing.T, st *SQLStore, opts model.ServiceListOptions) map[string]model.ServiceListEntry {
		t.Helper()
		got, err := st.ListServices(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		by := map[string]model.ServiceListEntry{}
		for _, e := range got {
			by[e.TaskID] = e
		}
		return by
	}

	t.Run("cancelled submission, stop requested", func(t *testing.T) {
		st := testStore(t)
		seedServiceList(t, st)
		execSQL(t, st, `UPDATE submissions SET state = ? WHERE id = ?`, string(model.SubmissionStateCancelled), "sub_a")
		execSQL(t, st, `UPDATE tasks SET service_stop_requested_at = ? WHERE id = ?`, formatTime(time.Now().UTC()), "svc_new")
		e, ok := list(t, st, model.ServiceListOptions{})["svc_new"]
		if !ok || e.ServiceState != model.ServiceStateStopping || !e.StopRequested || e.TaskState != model.TaskStateRunning {
			t.Errorf("stopping service listed = %v, entry %+v", ok, e)
		}
	})

	t.Run("worker row gone", func(t *testing.T) {
		st := testStore(t)
		seedServiceList(t, st)
		execSQL(t, st, `DELETE FROM workers WHERE id = ?`, "wrk_s")
		e := list(t, st, model.ServiceListOptions{})["svc_new"]
		if e.WorkerID != "wrk_s" || e.WorkerName != "" {
			t.Errorf("worker id %q name %q, want wrk_s and empty", e.WorkerID, e.WorkerName)
		}
	})

	t.Run("submission row gone", func(t *testing.T) {
		st := testStore(t)
		seedServiceList(t, st)
		execSQL(t, st, `DELETE FROM submissions WHERE id = ?`, "sub_b")
		e, ok := list(t, st, model.ServiceListOptions{})["svc_q"]
		if !ok || e.Owner != "" || e.WorkflowID != "" || e.SubmittedAt != nil || e.Labels != nil {
			t.Errorf("unfiltered list: listed %v, entry %+v", ok, e)
		}
		if _, ok := list(t, st, model.ServiceListOptions{Owner: "bob"})["svc_q"]; ok {
			t.Error("the former owner still sees the service of a deleted submission")
		}
		if _, ok := list(t, st, model.ServiceListOptions{Groups: []string{"gpu"}})["svc_q"]; ok {
			t.Error("a group filter must not match a service whose submission is gone")
		}
	})

	t.Run("equal created_at ordered by task id", func(t *testing.T) {
		st := testStore(t)
		listSub(t, st, "sub_t", "wf_t", "alice", nil)
		at := time.Now().UTC().Truncate(time.Second)
		for _, id := range []string{"svc_b", "svc_c", "svc_a"} {
			tk := listSvc(t, id, "sub_t", "llm", model.TaskStateQueued, "", time.Minute)
			tk.CreatedAt = at
			mustCreateTask(t, st, tk)
		}
		for i := 0; i < 3; i++ {
			got, err := st.ListServices(ctx, model.ServiceListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if ids := listIDs(got); ids != "svc_c,svc_b,svc_a" {
				t.Fatalf("order = %q, want svc_c,svc_b,svc_a", ids)
			}
		}
	})
}

// A long stderr is read only at its start and end: the worker's message line
// and the last log line still make the reason, a line cut at either edge
// never does, and hints that cannot be parsed give no reason at all.
func TestListServices_ReasonFromLongStderr(t *testing.T) {
	ctx := context.Background()
	reasonOf := func(t *testing.T, st *SQLStore, id string) string {
		t.Helper()
		got, err := st.ListServices(ctx, model.ServiceListOptions{IncludeEnded: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range got {
			if e.TaskID == id {
				return e.Reason
			}
		}
		t.Fatalf("%s not listed", id)
		return ""
	}
	filler := strings.Repeat("INFO loading shard\n", 2000) // ~38 KB

	tests := []struct {
		name, stderr, want string
	}{
		{"start timeout, long tail",
			"service did not become ready within 600 s\nservice stderr (tail):\n... [truncated] ...\nx\n" + filler + "INFO last words\n",
			"exit code 143: service did not become ready within 600 s: INFO last words"},
		{"exited, long tail", "... [truncated] ...\nfrag\n" + filler + "FATAL: no GPU\n", "exit code 143: FATAL: no GPU"},
		{"one huge line", strings.Repeat("z", 20000), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			listSub(t, st, "sub_l", "wf_l", "alice", nil)
			tk := listSvc(t, "svc_l", "sub_l", "llm", model.TaskStateFailed, "wrk_s", time.Minute)
			tk.Stderr, tk.ExitCode = tt.stderr, intP(143)
			mustCreateTask(t, st, tk)
			if got := reasonOf(t, st, "svc_l"); got != tt.want {
				t.Errorf("reason = %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("unparsable hints: no reason", func(t *testing.T) {
		st := testStore(t)
		listSub(t, st, "sub_l", "wf_l", "alice", nil)
		tk := listSvc(t, "svc_l", "sub_l", "llm", model.TaskStateFailed, "wrk_s", time.Minute)
		tk.Stderr = "boom"
		mustCreateTask(t, st, tk)
		execSQL(t, st, `UPDATE tasks SET runtime_hints = ? WHERE id = ?`, `{"worker_group":"llm",`, "svc_l")
		if got := reasonOf(t, st, "svc_l"); got != "" {
			t.Errorf("reason = %q, want none", got)
		}
	})
}

// A NUL character in a submission label value must not break a
// label-filtered list (PostgreSQL cannot hold NUL in text, SQLSTATE 22P05).
func TestListServices_NULInLabel(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	listSub(t, st, "sub_n", "wf_n", "alice", map[string]string{"project": "a\x00b", "team": "x"})
	mustCreateTask(t, st, listSvc(t, "svc_n", "sub_n", "llm", model.TaskStateQueued, "", time.Minute))
	// Also through UpdateSubmission, the other writer of the column.
	sub, err := st.GetSubmission(ctx, "sub_n")
	if err != nil || sub == nil {
		t.Fatalf("GetSubmission: %v %v", sub, err)
	}
	sub.Labels["other"] = "c\x00d"
	if err := st.UpdateSubmission(ctx, sub); err != nil {
		t.Fatalf("UpdateSubmission: %v", err)
	}
	for _, labels := range [][]string{{"team:x"}, {"x"}, {"project:nope"}} {
		got, err := st.ListServices(ctx, model.ServiceListOptions{Labels: labels})
		if err != nil {
			t.Fatalf("ListServices(labels %v): %v", labels, err)
		}
		want := "svc_n"
		if labels[0] == "project:nope" {
			want = ""
		}
		if ids := listIDs(got); ids != want {
			t.Errorf("labels %v: %q, want %q", labels, ids, want)
		}
	}
}

func TestMigrate_ServicesIndexIdempotent(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := st.Migrate(ctx); err != nil {
			t.Fatalf("migrate #%d: %v", i+2, err)
		}
	}
	if !hasIndex(t, st, "idx_tasks_services") {
		t.Error("index idx_tasks_services missing")
	}
}
