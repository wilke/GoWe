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
	old.Stderr = "\n  model server exited with code 1\nsecond line"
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
		old.Reason != "model server exited with code 1" {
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
