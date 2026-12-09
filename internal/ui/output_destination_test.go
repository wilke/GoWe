package ui

import (
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/validate"
	"github.com/me/gowe/pkg/model"
)

// The UI form checks output_destination like the REST API: its form, and a
// shock:// destination only for a submitter with a provider token (not
// anonymous, not a service identity).
func TestHandleSubmissionCreatePost_OutputDestination(t *testing.T) {
	const token = "un=tester|tokenid=t|expiry=4102444800|sig=s"
	user := &model.Session{ID: "s1", Username: "tester", Role: "user", Token: token}
	tokenless := &model.Session{ID: "s2", Username: "tester", Role: "user"}
	service := &model.Session{ID: "s3", Username: model.ServiceUsername("router"), Role: "user", Token: token}
	tests := []struct {
		name      string
		sess      *model.Session
		dest      string
		wantError string // "" = created; else a substring of the error shown
	}{
		{"shock destination with a token", user, "shock://shock.example.org", ""},
		{"shock destination with a path", user, "shock://shock.example.org/results", "VALIDATION"},
		{"shock scheme not lower case", user, "SHOCK://shock.example.org", "lower case"},
		{"shock destination without a token", tokenless, "shock://shock.example.org", "service identities are not supported yet"},
		{"shock destination for a service identity", service, "shock://shock.example.org", "provider token"},
		{"ws destination without a token", tokenless, "ws:///tester@bvbrc/home/out/", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := setupTestStore(t)
			defer st.Close()
			u := New(st, slog.Default(), Config{InputValidation: validate.ModeOff})
			now := time.Now().UTC()
			wf := &model.Workflow{ID: "wf_dest", Name: "dest-wf", Class: "Workflow", CWLVersion: "v1.2",
				Steps: []model.Step{{ID: "s"}}, CreatedAt: now, UpdatedAt: now}
			if err := st.CreateWorkflow(t.Context(), wf); err != nil {
				t.Fatal(err)
			}
			form := url.Values{}
			form.Set("workflow_id", wf.ID)
			form.Set("output_destination", tt.dest)
			rec := postSubmissionCreate(t, u, tt.sess, form)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("status %d", rec.Code)
			}
			loc := rec.Header().Get("Location")
			if tt.wantError == "" {
				if !strings.HasPrefix(loc, "/submissions/sub_") {
					t.Fatalf("must accept: %s", loc)
				}
				sub, err := st.GetSubmission(t.Context(), locationSubmissionID(t, loc))
				if err != nil || sub == nil || sub.OutputDestination != tt.dest {
					t.Errorf("stored submission = %+v (%v), want destination %s", sub, err, tt.dest)
				}
				return
			}
			q, err := url.Parse(loc)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(loc, "/submissions/new") || !strings.Contains(q.Query().Get("error"), tt.wantError) {
				t.Fatalf("must refuse with %q: %s", tt.wantError, loc)
			}
			if !strings.Contains(q.Query().Get("error"), "output_destination") {
				t.Errorf("error %q does not name output_destination", q.Query().Get("error"))
			}
		})
	}
}
