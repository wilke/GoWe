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
	"github.com/me/gowe/pkg/model"
)

// priorityRecorder is fakeGroupAdmin recording SetSubmissionPriority calls
// (the rule itself is tested in internal/server).
type priorityRecorder struct {
	fakeGroupAdmin
	calls *[]string
}

func (g priorityRecorder) SetSubmissionPriority(ctx context.Context, actor GroupActor, id string, priority int) (*SubmissionPriorityChange, error) {
	*g.calls = append(*g.calls, actor.Username)
	return g.fakeGroupAdmin.SetSubmissionPriority(ctx, actor, id, priority)
}

// The submission page shows the priority control to a server admin (now)
// on a top-level submission only; the form posts through GroupAdmin, is
// refused for a non-admin and for a cross-site request, and redirects (303)
// back to the page.
func TestSubmissionPriorityControl(t *testing.T) {
	st := setupTestStore(t)
	t.Cleanup(func() { st.Close() })
	var calls []string
	u := New(st, slog.New(slog.NewTextHandler(io.Discard, nil)), Config{GroupAdmin: priorityRecorder{calls: &calls}})
	r := chi.NewRouter()
	u.RegisterRoutes(r)
	ctx := context.Background()
	for _, sub := range []*model.Submission{
		{ID: "sub_top", WorkflowName: "wf", State: model.SubmissionStateRunning, SubmittedBy: "alice", CreatedAt: time.Now().UTC()},
		{ID: "sub_child", WorkflowName: "wf", State: model.SubmissionStateRunning, SubmittedBy: "alice", ParentTaskID: "t_proxy", CreatedAt: time.Now().UTC()},
	} {
		sub.Inputs, sub.Outputs = map[string]any{}, map[string]any{}
		if err := st.CreateSubmission(ctx, sub); err != nil {
			t.Fatal(err)
		}
	}
	_, adminCookie := newTestSession(t, u, "root", string(model.RoleAdmin))
	_, aliceCookie := newTestSession(t, u, "alice", string(model.RoleUser))
	serve := func(cookie *http.Cookie, method, path string, form url.Values, origin string) *httptest.ResponseRecorder {
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req := httptest.NewRequest(method, path, body)
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	const control = `action="/submissions/sub_top/priority"`

	if rec := serve(adminCookie, "GET", "/submissions/sub_top", nil, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), control) {
		t.Errorf("admin page: %d, control shown = %v", rec.Code, strings.Contains(rec.Body.String(), control))
	}
	if rec := serve(aliceCookie, "GET", "/submissions/sub_top", nil, ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "/priority\"") {
		t.Errorf("owner page: %d, control shown = %v", rec.Code, strings.Contains(rec.Body.String(), "/priority\""))
	}
	if rec := serve(adminCookie, "GET", "/submissions/sub_child", nil, ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "/priority\"") {
		t.Errorf("child page: %d, control shown = %v", rec.Code, strings.Contains(rec.Body.String(), "/priority\""))
	}

	form := url.Values{"priority": {"7"}}
	if rec := serve(adminCookie, "POST", "/submissions/sub_top/priority", form, "https://evil.example"); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site POST = %d, want 403", rec.Code)
	}
	if rec := serve(adminCookie, "POST", "/submissions/sub_top/priority", url.Values{"priority": {"high"}}, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("non-integer POST = %d, want 400", rec.Code)
	}
	if len(calls) != 0 {
		t.Fatalf("refused requests reached GroupAdmin: %v", calls)
	}
	if rec := serve(aliceCookie, "POST", "/submissions/sub_top/priority", form, ""); rec.Code != http.StatusForbidden {
		t.Errorf("non-admin POST = %d, want 403", rec.Code)
	}
	rec := serve(adminCookie, "POST", "/submissions/sub_top/priority", form, "")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/submissions/sub_top" {
		t.Errorf("admin POST = %d to %q, want 303 to /submissions/sub_top", rec.Code, rec.Header().Get("Location"))
	}
	if strings.Join(calls, ",") != "alice,root" {
		t.Errorf("GroupAdmin calls by %v, want alice then root", calls)
	}
}
