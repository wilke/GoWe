package ui

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/me/gowe/pkg/model"
)

// The /services page renders what GroupAdmin.ListServices returns for the
// session user (who sees what is tested in internal/server, against the real
// function); the nav tab is shown to every signed-in user.
func TestServicesPage(t *testing.T) {
	st := setupTestStore(t)
	defer st.Close()
	u := New(st, slog.New(slog.NewTextHandler(io.Discard, nil)), Config{GroupAdmin: fakeGroupAdmin{}})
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

	tests := []struct {
		name, user, role string
		path             string
		want, notWant    []string
	}{
		{"plain user", "alice", string(model.RoleUser), "/services",
			[]string{`href="/services"`, "llm-service", `href="/submissions/sub_svc"`, "alice", ">g<",
				"http://node1.example:20000", "3,5", "8 / 32768 MiB", "on-node", "ready", "Show ended"},
			[]string{"old-service", "g-admin"}},
		{"admin", "boss", string(model.RoleAdmin), "/services",
			[]string{"llm-service", "boss", "g-admin"}, []string{"old-service"}},
		{"show ended", "alice", string(model.RoleUser), "/services?all=true&label=project:x",
			[]string{"old-service", "stopped", "exit code 1: &lt;boom&gt;", "7 (8192 MiB each)", `href="/services?label=project%3Ax"`},
			[]string{"<boom>"}},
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
			for _, w := range tt.notWant {
				if strings.Contains(body, w) {
					t.Errorf("page shows %q", w)
				}
			}
		})
	}

	t.Run("toggle without a label filter", func(t *testing.T) {
		_, cookie := newTestSession(t, u, "alice", string(model.RoleUser))
		for _, path := range []string{"/services", "/services?all=true"} {
			body := get(t, path, cookie).Body.String()
			if !strings.Contains(body, `href="/services?all=true"`) {
				t.Errorf("%s: no Show ended link without labels", path)
			}
			// The nav tab and the Active toggle.
			if n := strings.Count(body, `href="/services"`); n != 2 {
				t.Errorf("%s: %d links to /services, want the nav tab and the Active toggle", path, n)
			}
			if strings.Contains(body, "?label=") || strings.Contains(body, "&amp;label=") {
				t.Errorf("%s: a label parameter appears without a label filter", path)
			}
		}
	})

	t.Run("bad query", func(t *testing.T) {
		_, cookie := newTestSession(t, u, "alice", string(model.RoleUser))
		if rec := get(t, "/services?limit=0", cookie); rec.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", rec.Code)
		}
	})
	t.Run("not signed in", func(t *testing.T) {
		rec := get(t, "/services", nil)
		if rec.Code != http.StatusFound && rec.Code != http.StatusSeeOther {
			t.Fatalf("status = %d, want a redirect to the login page", rec.Code)
		}
		if loc := rec.Header().Get("Location"); !strings.Contains(loc, "/login") {
			t.Errorf("redirect to %q, want the login page", loc)
		}
	})
}

func TestParseServiceQuery(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		want    ServiceQuery
		wantErr bool
	}{
		{"empty", "", ServiceQuery{}, false},
		{"all", "all=true&limit=7", ServiceQuery{IncludeEnded: true, Limit: 7}, false},
		{"labels", "label=a:b&label=c", ServiceQuery{Labels: []string{"a:b", "c"}}, false},
		{"limit max", "limit=500", ServiceQuery{Limit: 500}, false},
		{"limit over", "limit=501", ServiceQuery{}, true},
		{"limit negative", "limit=-1", ServiceQuery{}, true},
		{"all bad", "all=yes", ServiceQuery{}, true},
		{"label blank", "label=%20", ServiceQuery{}, true},
		{"label empty value", "label=a:", ServiceQuery{}, true},
		{"too many labels", strings.Repeat("label=x&", maxServiceLabelFilters+1), ServiceQuery{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := url.ParseQuery(tt.query)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ParseServiceQuery(v)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}
