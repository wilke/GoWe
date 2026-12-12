package ui

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// storeTasksGroupAdmin is fakeGroupAdmin whose ListActiveTasks applies the
// rule against the real store (admins all, anyone else their own, and "mgr"
// manages group g-mgr), so the page is rendered from what the SQL filter
// returns. The full rule is tested against the real function in
// internal/server.
type storeTasksGroupAdmin struct {
	fakeGroupAdmin
	st store.Store
}

func (g storeTasksGroupAdmin) ListActiveTasks(ctx context.Context, actor GroupActor, q ActiveTaskQuery) (*model.ActiveTaskList, error) {
	opts := model.ActiveTaskListOptions{State: q.State}
	if !actor.IsAdmin {
		opts.Owner = actor.Username
		if actor.Username == "mgr" {
			opts.Groups = []string{"g-mgr"}
		}
	}
	return g.st.ListActiveTasks(ctx, opts)
}

func seedPageTask(t *testing.T, st store.Store, subID, owner, taskID, group string, state model.TaskState) {
	t.Helper()
	ctx := context.Background()
	if err := st.CreateSubmission(ctx, &model.Submission{
		ID: subID, WorkflowID: "wf_" + subID, WorkflowName: "wf-" + owner, State: model.SubmissionStateRunning,
		Inputs: map[string]any{}, Outputs: map[string]any{}, SubmittedBy: owner, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	tk := &model.Task{
		ID: taskID, SubmissionID: subID, StepID: "step-" + owner, State: state, ExecutorType: model.ExecutorTypeWorker,
		Inputs: map[string]any{"secret_input": "input-value-" + owner}, Outputs: map[string]any{},
		Job: map[string]any{"job_key": "job-value-" + owner}, ScatterIndex: -1,
		RuntimeHints: &model.RuntimeHints{WorkerGroup: group, Secrets: map[string]string{"HF_TOKEN": "hint-secret-" + owner}}, CreatedAt: time.Now().UTC().Add(-5 * time.Minute),
	}
	if err := st.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}
}

// The /tasks page: a user sees their own tasks only, without the User
// column; an admin sees all with it; inputs, job and hints never appear;
// /admin/tasks redirects to /tasks; the nav has the Tasks tab.
func TestTasksPage(t *testing.T) {
	st := setupTestStore(t)
	defer st.Close()
	seedPageTask(t, st, "sub_alice", "alice", "task_alice", "g-alice", model.TaskStateQueued)
	seedPageTask(t, st, "sub_bob", "bob", "task_bob", "g-mgr", model.TaskStateRunning)
	u := New(st, slog.New(slog.NewTextHandler(io.Discard, nil)), Config{GroupAdmin: storeTasksGroupAdmin{st: st}})
	r := chi.NewRouter()
	u.RegisterRoutes(r)

	get := func(t *testing.T, path string, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	never := []string{"input-value", "job-value", "hint-secret", "secret_input", "job_key"}

	tests := []struct {
		name, user, role, path string
		want, notWant          []string
	}{
		{"plain user", "alice", string(model.RoleUser), "/tasks",
			[]string{`href="/tasks"`, "task_alice", `href="/submissions/sub_alice"`, "wf-alice", "1 active task", "waiting 5m"},
			[]string{"task_bob", "wf-bob", "step-bob", ">User<", ">bob<"}},
		{"plain user running filter", "alice", string(model.RoleUser), "/tasks?state=running",
			[]string{"No active tasks"}, []string{"task_alice", "task_bob"}},
		{"manager sees another user's group task, unlinked", "mgr", string(model.RoleUser), "/tasks",
			[]string{"task_bob", ">sub_bob<", "1 active task"},
			[]string{`href="/submissions/sub_bob"`, "task_alice", ">User<", ">bob<"}},
		{"admin", "boss", string(model.RoleAdmin), "/tasks",
			[]string{"task_alice", "task_bob", ">User<", "alice", "bob", "2 active tasks", "running",
				`href="/submissions/sub_alice"`, `href="/submissions/sub_bob"`}, nil},
		{"admin queued filter", "boss", string(model.RoleAdmin), "/tasks?state=queued",
			[]string{"task_alice", "QUEUED 1", "RUNNING 1"}, []string{"task_bob"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, cookie := newTestSession(t, u, tt.user, tt.role)
			rec := get(t, tt.path, cookie)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			for _, w := range tt.want {
				if !strings.Contains(body, w) {
					t.Errorf("page lacks %q", w)
				}
			}
			for _, w := range append(tt.notWant, never...) {
				if strings.Contains(body, w) {
					t.Errorf("page shows %q", w)
				}
			}
		})
	}

	t.Run("bad state", func(t *testing.T) {
		_, cookie := newTestSession(t, u, "alice", string(model.RoleUser))
		if rec := get(t, "/tasks?state=done", cookie); rec.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", rec.Code)
		}
	})
	t.Run("admin/tasks redirects", func(t *testing.T) {
		_, cookie := newTestSession(t, u, "boss", string(model.RoleAdmin))
		rec := get(t, "/admin/tasks", cookie)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/tasks" {
			t.Errorf("status = %d, Location = %q, want 303 to /tasks", rec.Code, rec.Header().Get("Location"))
		}
		if rec := get(t, "/admin/tasks?state=queued", cookie); rec.Header().Get("Location") != "/tasks?state=queued" {
			t.Errorf("Location = %q, want the query kept", rec.Header().Get("Location"))
		}
		if strings.Contains(get(t, "/admin/health", cookie).Body.String(), "/admin/tasks") {
			t.Error("the admin navigation still links to /admin/tasks")
		}
		_, userCookie := newTestSession(t, u, "alice", string(model.RoleUser))
		if rec := get(t, "/admin/tasks", userCookie); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/tasks" {
			t.Errorf("non-admin: status = %d, Location = %q, want 303 to /tasks", rec.Code, rec.Header().Get("Location"))
		}
		if rec := get(t, "/admin/health", userCookie); rec.Code == http.StatusOK {
			t.Error("the other admin pages must stay admin-only")
		}
	})
	t.Run("not signed in", func(t *testing.T) {
		rec := get(t, "/tasks", nil)
		if loc := rec.Header().Get("Location"); !strings.Contains(loc, "/login") {
			t.Errorf("status %d, redirect to %q, want the login page", rec.Code, loc)
		}
	})
}

func TestParseActiveTaskQuery(t *testing.T) {
	tests := []struct {
		query   string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"state=all", "", false},
		{"state=running", "running", false},
		{"state=queued", "queued", false},
		{"state=RUNNING", "", true},
		{"state=done", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			v, err := url.ParseQuery(tt.query)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ParseActiveTaskQuery(v)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got.State != tt.want {
				t.Errorf("State = %q, want %q", got.State, tt.want)
			}
		})
	}
}

func TestCompactDuration(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{-time.Second, "0s"},
		{45 * time.Second, "45s"},
		{7*time.Minute + 12*time.Second, "7m 12s"},
		{3*time.Hour + 5*time.Minute + 9*time.Second, "3h 5m"},
		{50 * time.Hour, "2d 2h"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			if got := compactDuration(tt.d); got != tt.want {
				t.Errorf("compactDuration(%v) = %q, want %q", tt.d, got, tt.want)
			}
		})
	}
}
