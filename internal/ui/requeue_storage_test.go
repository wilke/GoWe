package ui

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/executor"
	"github.com/me/gowe/internal/scheduler"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

const (
	uiStorageToken = "shocksvc_ui-requeue-SECRET-5"
	uiStorageHost  = "shock.example.org"
)

// seedStorageSubmission stores a FAILED submission of a service identity
// with a shock:// output destination and a storage token, its workflow, and
// a FAILED worker task of it with nothing attached (scrubbed when it failed).
func seedStorageSubmission(t *testing.T, st *store.SQLiteStore, subID, taskID string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	wf := &model.Workflow{ID: "wf_" + subID, Name: "ui-storage", Class: "Workflow", CWLVersion: "v1.2",
		RawCWL: "cwlVersion: v1.2\n", Steps: []model.Step{{ID: "step1"}}, CreatedAt: now, UpdatedAt: now}
	if err := st.CreateWorkflow(ctx, wf); err != nil {
		t.Fatal(err)
	}
	sub := &model.Submission{ID: subID, WorkflowID: wf.ID, WorkflowName: wf.Name, State: model.SubmissionStateFailed,
		SubmittedBy: model.ServiceUsername("router"), Inputs: map[string]any{}, Outputs: map[string]any{}, Labels: map[string]string{},
		OutputDestination: "shock://" + uiStorageHost, StorageToken: uiStorageToken, StorageHost: uiStorageHost,
		CreatedAt: now.Add(-time.Minute), CompletedAt: &now}
	if err := st.CreateSubmission(ctx, sub); err != nil {
		t.Fatal(err)
	}
	seedFailedTaskIn(t, st, taskID, subID, model.ExecutorTypeWorker, "default")
}

// The web UI's resume and recompute run the scheduler's real credential
// policy (Loop.AttachRequeueCredentials): a service identity's Shock task
// gets the storage credential and its host again, and once the storage
// token was purged the requeue is refused with the missing-credential
// reason and the task stays FAILED.
func TestRequeueHandlers_StorageCredential(t *testing.T) {
	admin := &model.Session{ID: "s1", Username: "ui-admin", Role: string(model.RoleAdmin)}
	// A service identity uses only groups whose rule lists it.
	routerPolicy := loadUIGroupPolicy(t, &model.WorkerGroupPolicy{Group: "default", Users: []string{model.ServiceUsername("router")}})
	for _, handler := range []string{"resume", "recompute-failed", "task-recompute"} {
		t.Run(handler+": attached again", func(t *testing.T) {
			st := setupTestStore(t)
			defer st.Close()
			seedStorageSubmission(t, st, "sub_rqs", "task_rqs")
			loop := scheduler.NewLoop(st, executor.NewRegistry(quietLogger()), scheduler.DefaultConfig(), quietLogger())
			u := New(st, quietLogger(), Config{Credentials: loop, GroupPolicy: routerPolicy})

			w := callRequeue(t, u, handler, "sub_rqs", "task_rqs", admin)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
			}
			got, err := st.GetTask(context.Background(), "task_rqs")
			if err != nil {
				t.Fatal(err)
			}
			so := got.RuntimeHints.StagerOverrides
			if got.State != model.TaskStateQueued || so == nil || so.StorageCredential != uiStorageToken || so.StorageCredentialHost != uiStorageHost {
				t.Errorf("requeued task: state %s, hints %+v", got.State, got.RuntimeHints)
			}
			if strings.Contains(w.Body.String(), uiStorageToken) {
				t.Error("the answer contains the storage token")
			}
		})
		t.Run(handler+": refused after the purge", func(t *testing.T) {
			st := setupTestStore(t)
			defer st.Close()
			seedStorageSubmission(t, st, "sub_rqs", "task_rqs")
			if err := st.PurgeSubmissionSecrets(context.Background(), "sub_rqs", time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			loop := scheduler.NewLoop(st, executor.NewRegistry(quietLogger()), scheduler.DefaultConfig(), quietLogger())
			u := New(st, quietLogger(), Config{Credentials: loop, GroupPolicy: routerPolicy})

			w := callRequeue(t, u, handler, "sub_rqs", "task_rqs", admin)
			if w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403, body=%s", w.Code, w.Body.String())
			}
			if body := w.Body.String(); !strings.Contains(body, "no storage credential") {
				t.Errorf("body = %q, want the missing storage credential reason", body)
			}
			if got := taskStateOf(t, st, "task_rqs"); got != model.TaskStateFailed {
				t.Errorf("task state = %s, want unchanged FAILED", got)
			}
		})
	}
}
