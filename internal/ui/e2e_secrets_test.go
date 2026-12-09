package ui

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/me/gowe/pkg/model"
)

// TestSubmissionDetailPage_SecretsNeverEchoed is the #260 acceptance
// battery's group-1 "UI submission page HTML" non-echo check: the web UI's
// submission detail page (GET /submissions/{id}) must show only secrets
// metadata (names, state, retention, purged_at — see
// internal/ui/templates.go's "Secrets" panel), never a value.
//
// Seeds the submission directly through the store (mirroring
// internal/server/handler_submissions.go's own secrets handling: the real
// value lives only in Submission.Secrets, json:"-" and never echoed) rather
// than driving real execution — this test is purely about template
// rendering, not delivery, so it deliberately doesn't need a worker.
func TestSubmissionDetailPage_SecretsNeverEchoed(t *testing.T) {
	st := setupTestStore(t)
	defer st.Close()
	u := New(st, slog.Default(), Config{})

	r := chi.NewRouter()
	u.RegisterRoutes(r)

	_, cookie := newTestSession(t, u, "secrets-ui-tester", string(model.RoleUser))

	const secretValue = "s3cr3t-VALUE-9f2a-ui"
	now := time.Now().UTC()
	wf := &model.Workflow{
		ID:         "wf_ui_secrets",
		Name:       "ui-secrets-test",
		CWLVersion: "v1.2",
		RawCWL:     "test",
		CreatedBy:  "secrets-ui-tester",
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := st.CreateWorkflow(context.Background(), wf); err != nil {
		t.Fatalf("create workflow: %v", err)
	}

	sub := &model.Submission{
		ID:               "sub_ui_secrets",
		WorkflowID:       wf.ID,
		WorkflowName:     wf.Name,
		State:            model.SubmissionStateCompleted,
		SubmittedBy:      "secrets-ui-tester",
		Inputs:           map[string]any{"pw": model.SecretInputPlaceholder},
		Outputs:          map[string]any{},
		Labels:           map[string]string{},
		CreatedAt:        now,
		CompletedAt:      &now,
		Secrets:          map[string]string{"INPUT_PW": secretValue},
		SecretNames:      []string{"INPUT_PW"},
		SecretsRetention: "keep",
	}
	if err := st.CreateSubmission(context.Background(), sub); err != nil {
		t.Fatalf("create submission: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/submissions/"+sub.ID, nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /submissions/%s: status = %d, want 200, body: %s", sub.ID, rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, secretValue) {
		t.Fatalf("submission detail page leaks the secret value:\n%s", body)
	}
	// Metadata must still render: this proves the panel actually rendered
	// (not just that the HTML is empty/erroring), so the non-echo assertion
	// above is meaningful.
	if !strings.Contains(body, "INPUT_PW") {
		t.Errorf("submission detail page = missing secret name INPUT_PW in metadata panel:\n%s", body)
	}
	if !strings.Contains(body, "present") {
		t.Errorf("submission detail page = missing secrets_state (present) in metadata panel:\n%s", body)
	}
}

// The detail page embeds the submission's tasks as JSON (DAG view): a live
// task's credentials (a service identity's storage credential, a delegated
// token, delivered secrets) must never be part of it, whoever looks (here an
// admin viewing a service identity's submission).
func TestSubmissionDetailPage_TaskCredentialsNeverEchoed(t *testing.T) {
	st := setupTestStore(t)
	defer st.Close()
	u := New(st, slog.Default(), Config{})
	r := chi.NewRouter()
	u.RegisterRoutes(r)
	_, cookie := newTestSession(t, u, "ui-admin", string(model.RoleAdmin))

	const (
		storageCred = "shocksvc_ui-storage-SECRET-1"
		bearer      = "bearer-ui-SECRET-2"
		secret      = "secret-ui-VALUE-3"
		header      = "header-ui-VALUE-4"
	)
	ctx := context.Background()
	now := time.Now().UTC()
	wf := &model.Workflow{ID: "wf_ui_creds", Name: "ui-creds", Class: "Workflow", CWLVersion: "v1.2",
		Steps: []model.Step{{ID: "s"}}, CreatedAt: now, UpdatedAt: now}
	if err := st.CreateWorkflow(ctx, wf); err != nil {
		t.Fatal(err)
	}
	sub := &model.Submission{ID: "sub_ui_creds", WorkflowID: wf.ID, WorkflowName: wf.Name, State: model.SubmissionStateRunning,
		SubmittedBy: model.ServiceUsername("router"), Inputs: map[string]any{}, Outputs: map[string]any{},
		Labels: map[string]string{}, StorageToken: storageCred, StorageHost: "shock.example.org", CreatedAt: now}
	if err := st.CreateSubmission(ctx, sub); err != nil {
		t.Fatal(err)
	}
	task := &model.Task{ID: "task_ui_creds", SubmissionID: sub.ID, StepID: "s", State: model.TaskStateRunning,
		ExecutorType: model.ExecutorTypeWorker, Inputs: map[string]any{}, Outputs: map[string]any{}, ScatterIndex: -1, CreatedAt: now,
		RuntimeHints: &model.RuntimeHints{
			OutputDestination: "shock://shock.example.org",
			Secrets:           map[string]string{"A": secret},
			StagerOverrides: &model.StagerOverrides{
				StorageCredential:     storageCred,
				StorageCredentialHost: "shock.example.org",
				HTTPCredential:        &model.HTTPCredential{Type: "bearer", Token: bearer},
				HTTPHeaders:           map[string]string{"X-Api-Key": header},
			},
		}}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/submissions/"+sub.ID, nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "submission-dag-container") || !strings.Contains(body, task.ID) {
		t.Fatal("the page did not render the tasks; the check below would prove nothing")
	}
	for _, v := range []string{storageCred, bearer, secret, header} {
		if strings.Contains(body, v) {
			t.Errorf("submission detail page contains a credential (%.12s...)", v)
		}
	}
	// The store's copy is untouched.
	got, err := st.GetTask(ctx, task.ID)
	if err != nil || got.RuntimeHints.StagerOverrides.StorageCredential != storageCred ||
		got.RuntimeHints.StagerOverrides.HTTPHeaders["X-Api-Key"] != header {
		t.Errorf("stored task changed by the page: %v", err)
	}
}

// scrubTasksForView drops every credential-bearing field of a copy of the
// hints, the per-task HTTP headers included, and leaves the input alone.
func TestScrubTasksForView(t *testing.T) {
	in := []model.Task{{ID: "t1", RuntimeHints: &model.RuntimeHints{
		WorkerGroup: "g",
		Secrets:     map[string]string{"A": "v"},
		StagerOverrides: &model.StagerOverrides{
			HTTPHeaders:           map[string]string{"Authorization": "Bearer x"},
			HTTPCredential:        &model.HTTPCredential{Type: "bearer", Token: "tok"},
			StorageCredential:     "shocksvc_view-secret",
			StorageCredentialHost: "shock.example.org",
		},
	}}, {ID: "t2"}}
	out := scrubTasksForView(in)
	so := out[0].RuntimeHints.StagerOverrides
	if so.HTTPHeaders != nil || so.HTTPCredential != nil || so.StorageCredential != "" || so.StorageCredentialHost != "" ||
		out[0].RuntimeHints.Secrets != nil {
		t.Errorf("credentials survive scrubTasksForView: %+v", so)
	}
	if out[0].RuntimeHints.WorkerGroup != "g" || out[1].RuntimeHints != nil {
		t.Errorf("non-secret fields changed: %+v", out)
	}
	if in[0].RuntimeHints.StagerOverrides.HTTPHeaders == nil || in[0].RuntimeHints.StagerOverrides.StorageCredential == "" {
		t.Error("scrubTasksForView changed its input")
	}
}
