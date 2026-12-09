package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A shock:// output_destination is accepted only as shock://<host>[/];
// other schemes keep today's behaviour. The caller has a provider token
// (a shock:// destination needs one, see below).
func TestHandleCreateSubmission_ShockOutputDestination(t *testing.T) {
	tests := []struct {
		dest     string
		wantCode int
	}{
		{"shock://shock.example.org", http.StatusCreated},
		{"shock://127.0.0.1:7445/", http.StatusCreated},
		{"shock://shock.example.org/results", http.StatusBadRequest},
		{"shock://shock.example.org?x=1", http.StatusBadRequest},
		{"shock://user@shock.example.org", http.StatusBadRequest},
		{"SHOCK://shock.example.org", http.StatusBadRequest},
		{"shock://", http.StatusBadRequest},
		{"s3://bucket/prefix", http.StatusCreated},
	}
	for _, tt := range tests {
		t.Run(tt.dest, func(t *testing.T) {
			srv := testServer()
			wfID := createTestWorkflow(t, srv)
			bodyJSON, _ := json.Marshal(map[string]any{
				"workflow_id":        wfID,
				"inputs":             map[string]any{"reads_r1": map[string]any{"class": "File", "location": "ws:///user@bvbrc/home/genome.fasta"}},
				"output_destination": tt.dest,
			})
			w, env := doPostAs(t, srv, "/api/v1/submissions/", string(bodyJSON), secretsTestToken)
			if w.Code != tt.wantCode {
				t.Fatalf("status=%d, want %d, body=%s", w.Code, tt.wantCode, w.Body.String())
			}
			if tt.wantCode == http.StatusBadRequest {
				if env.Error == nil || !strings.Contains(env.Error.Message, "output_destination") {
					t.Errorf("error = %+v, want it to name output_destination", env.Error)
				}
				if strings.Contains(env.Error.Message, "x=1") {
					t.Errorf("error repeats the query: %q", env.Error.Message)
				}
			}
		})
	}
}

// A shock:// output_destination needs the submitter's own provider token:
// an anonymous caller is refused (4xx) with a message saying so (and that
// service identities are not supported yet); other destinations are not
// affected.
func TestHandleCreateSubmission_ShockDestinationNeedsToken(t *testing.T) {
	tests := []struct {
		name     string
		dest     string
		token    string
		wantCode int
	}{
		{"anonymous, shock destination", "shock://shock.example.org", "", http.StatusForbidden},
		{"with a token, shock destination", "shock://shock.example.org", secretsTestToken, http.StatusCreated},
		{"anonymous, s3 destination", "s3://bucket/prefix", "", http.StatusCreated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := testServer()
			wfID := createTestWorkflow(t, srv)
			bodyJSON, _ := json.Marshal(map[string]any{
				"workflow_id":        wfID,
				"inputs":             map[string]any{"reads_r1": map[string]any{"class": "File", "location": "ws:///user@bvbrc/home/genome.fasta"}},
				"output_destination": tt.dest,
			})
			var w *httptest.ResponseRecorder
			var env envelope
			if tt.token == "" {
				w, env = doPost(t, srv, "/api/v1/submissions/", string(bodyJSON))
			} else {
				w, env = doPostAs(t, srv, "/api/v1/submissions/", string(bodyJSON), tt.token)
			}
			if w.Code != tt.wantCode {
				t.Fatalf("status=%d, want %d, body=%s", w.Code, tt.wantCode, w.Body.String())
			}
			if tt.wantCode == http.StatusForbidden {
				if env.Error == nil {
					t.Fatal("no error in the reply")
				}
				for _, want := range []string{"output_destination", "provider token", "service identities are not supported yet"} {
					if !strings.Contains(env.Error.Message, want) {
						t.Errorf("message %q lacks %q", env.Error.Message, want)
					}
				}
			}
		})
	}
}
