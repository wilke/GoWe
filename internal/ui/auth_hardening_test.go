package ui

import (
	"bytes"
	"context"
	"fmt"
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

// fakeDenylist denies the listed usernames and token ids.
type fakeDenylist struct {
	users, tokenIDs map[string]bool
}

func (d fakeDenylist) Denied(username, tokenID string) bool {
	return d.users[username] || d.tokenIDs[tokenID]
}

// testProviderToken is a token of username with token id tokenID, valid for
// an hour.
func testProviderToken(username, tokenID string) string {
	return fmt.Sprintf("un=%s|tokenid=%s|expiry=%d|sig=x", username, tokenID, time.Now().Add(time.Hour).Unix())
}

// postLogin posts the login form through the UI's routes with same-origin
// headers and returns the answer.
func postLogin(r http.Handler, username string) *httptest.ResponseRecorder {
	form := url.Values{"username": {username}, "password": {"pw"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func sessionCookieOf(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == SessionCookieName && c.Value != "" {
			return c
		}
	}
	return nil
}

// A user or token on the auth denylist cannot log in; anyone else can, and
// the log of the login never carries the session id.
func TestLogin_AuthDenylist(t *testing.T) {
	cases := []struct {
		name, username, tokenID string
		denied                  bool
	}{
		{"denylisted user", "bad@bvbrc", "t-ok", true},
		{"denylisted token id", "good@bvbrc", "t-bad", true},
		{"not denylisted", "good@bvbrc", "t-ok", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := setupTestStore(t)
			defer st.Close()
			var logs bytes.Buffer
			u := New(st, slog.New(slog.NewTextHandler(&logs, nil)), Config{
				AuthDenylist: fakeDenylist{users: map[string]bool{"bad@bvbrc": true}, tokenIDs: map[string]bool{"t-bad": true}},
			})
			u.authenticate = func(context.Context, string, string) (string, error) {
				return testProviderToken(c.username, c.tokenID), nil
			}
			r := chi.NewRouter()
			u.RegisterRoutes(r)

			rec := postLogin(r, "someone")
			cookie := sessionCookieOf(rec)
			if c.denied {
				if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "error=Invalid+credentials") || cookie != nil {
					t.Fatalf("status %d, Location %q, cookie %v; want the login error and no session", rec.Code, rec.Header().Get("Location"), cookie)
				}
				return
			}
			if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" || cookie == nil {
				t.Fatalf("status %d, Location %q, cookie %v; want a session", rec.Code, rec.Header().Get("Location"), cookie)
			}
			if strings.Contains(logs.String(), cookie.Value) {
				t.Errorf("the log carries the session id:\n%s", logs.String())
			}
			if !strings.Contains(logs.String(), "session="+sessionLogID(cookie.Value)) {
				t.Errorf("the log does not name the session by its short hash:\n%s", logs.String())
			}
		})
	}
}

// A session of a user or token put on the denylist after login is refused
// on its next request and deleted.
func TestAuthMiddleware_AuthDenylistEndsSession(t *testing.T) {
	for _, c := range []struct{ name, username, tokenID string }{
		{"user", "bad@bvbrc", "t-ok"},
		{"token id", "good@bvbrc", "t-bad"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := setupTestStore(t)
			defer st.Close()
			u := New(st, slog.Default(), Config{
				AuthDenylist: fakeDenylist{users: map[string]bool{"bad@bvbrc": true}, tokenIDs: map[string]bool{"t-bad": true}},
			})
			r := chi.NewRouter()
			u.RegisterRoutes(r)
			sess, err := u.sessions.CreateSession(context.Background(), c.username, c.username, string(model.RoleUser),
				testProviderToken(c.username, c.tokenID), time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest(http.MethodGet, "/workflows/", nil)
			req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sess.ID})
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
				t.Errorf("status %d, Location %q; want the login page", rec.Code, rec.Header().Get("Location"))
			}
			if got, err := u.sessions.GetSession(context.Background(), sess.ID); err != nil || got != nil {
				t.Errorf("the session was not deleted: %+v, %v", got, err)
			}
		})
	}
}

// A session whose role at login was admin, of a user who is no longer one,
// does not act as an admin on the submission pages.
func TestSubmissionPages_UseCurrentRole(t *testing.T) {
	st := setupTestStore(t)
	defer st.Close()
	u := New(st, slog.Default(), Config{})
	r := chi.NewRouter()
	u.RegisterRoutes(r)

	setStoredRole(t, u, "former", model.RoleUser)
	sess, err := u.sessions.CreateSession(context.Background(), "former", "former", string(model.RoleAdmin), "tok", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	sub := &model.Submission{
		ID: "sub_other", WorkflowID: "wf_x", WorkflowName: "wf", State: model.SubmissionStatePending,
		Inputs: map[string]any{}, Outputs: map[string]any{}, Labels: map[string]string{},
		SubmittedBy: "someone-else", CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateSubmission(context.Background(), sub); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/submissions/"+sub.ID+"/", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sess.ID})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("status %d; want 403 for another user's submission", rec.Code)
	}
}

// The login form is refused when a browser sent it from another site, and
// passes when sent from the page itself, also behind a proxy that rewrites
// the host.
func TestLogin_SameOrigin(t *testing.T) {
	cases := []struct {
		name        string
		behindProxy bool
		headers     map[string]string
		allowed     bool
	}{
		{"cross-site", false, map[string]string{"Sec-Fetch-Site": "cross-site"}, false},
		{"Origin of another host", false, map[string]string{"Origin": "https://evil.example"}, false},
		{"same-origin", false, map[string]string{"Sec-Fetch-Site": "same-origin"}, true},
		{"behind proxy, Origin is the public host", true, map[string]string{"Origin": "https://gowe.example.org", "X-Forwarded-Host": "gowe.example.org"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := setupTestStore(t)
			defer st.Close()
			u := New(st, slog.Default(), Config{BehindProxy: c.behindProxy})
			called := false
			u.authenticate = func(context.Context, string, string) (string, error) {
				called = true
				return testProviderToken("alice@bvbrc", "t1"), nil
			}
			r := chi.NewRouter()
			u.RegisterRoutes(r)

			form := url.Values{"username": {"alice"}, "password": {"pw"}}
			req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			for k, v := range c.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if c.allowed {
				if rec.Code != http.StatusSeeOther || sessionCookieOf(rec) == nil || !called {
					t.Errorf("status %d, signed in %v; want a session", rec.Code, sessionCookieOf(rec) != nil)
				}
			} else if rec.Code != http.StatusForbidden || called || sessionCookieOf(rec) != nil {
				t.Errorf("status %d, credentials checked %v; want 403 before any check", rec.Code, called)
			}
		})
	}
}
