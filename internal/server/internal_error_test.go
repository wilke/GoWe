package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// failingGetSubmissionStore fails GetSubmission with a detailed error.
type failingGetSubmissionStore struct {
	store.Store
}

const storeErrorDetail = "driver: table submissions at /var/lib/gowe/gowe.db is locked"

func (failingGetSubmissionStore) GetSubmission(context.Context, string) (*model.Submission, error) {
	return nil, errors.New(storeErrorDetail)
}

// A 500 shows its message to a server admin only; any other caller gets the
// neutral text with the request id, and the full message is logged with it.
func TestRespondInternal_DetailOnlyForAdmins(t *testing.T) {
	srv, st, _ := newWorkerGroupServer(t)
	srv.store = failingGetSubmissionStore{Store: st}
	logs := captureLogs(srv)

	for _, c := range []struct {
		name, token string
		admin       bool
	}{
		{"user", secretsTestToken, false},
		{"admin", adminAuthToken, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs.Reset()
			w, env := doGetAs(t, srv, "/api/v1/submissions/sub_x", c.token)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status %d, want 500: %s", w.Code, w.Body.String())
			}
			if env.Error == nil || env.Error.Code != model.ErrInternal {
				t.Fatalf("error = %+v", env.Error)
			}
			shown := strings.Contains(w.Body.String(), storeErrorDetail)
			if shown != c.admin {
				t.Errorf("detail in the answer = %v, want %v: %s", shown, c.admin, w.Body.String())
			}
			if !c.admin {
				want := internalErrorMessage + " (request " + env.RequestID + ")"
				if env.RequestID == "" || env.Error.Message != want {
					t.Errorf("message = %q, want %q", env.Error.Message, want)
				}
			}
			if l := logs.String(); !strings.Contains(l, storeErrorDetail) || !strings.Contains(l, env.RequestID) {
				t.Errorf("log lacks the detail or the request id %q: %s", env.RequestID, l)
			}
		})
	}
}

// Every REST handler answers a 500 through respondInternal: no direct
// respondError with status 500 is left (auth.go answers a fixed neutral text
// before any handler runs).
func TestNoDirectInternalErrorResponses(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	direct := regexp.MustCompile(`respondError\([^)]*http\.StatusInternalServerError`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == "auth.go" || f == "response.go" {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if loc := direct.FindIndex(data); loc != nil {
			line := 1 + strings.Count(string(data[:loc[0]]), "\n")
			t.Errorf("%s:%d answers 500 with respondError; use s.respondInternal", f, line)
		}
	}
}

// failingLabelVocabularyStore fails ListLabelVocabulary with a detailed error.
type failingLabelVocabularyStore struct {
	store.Store
}

func (failingLabelVocabularyStore) ListLabelVocabulary(context.Context) ([]*model.LabelVocabulary, error) {
	return nil, errors.New(storeErrorDetail)
}

// A store failure while checking labels on PATCH .../labels follows the
// internal error rule: detail for admins only.
func TestPatchWorkflowLabels_StoreErrorDetailOnlyForAdmins(t *testing.T) {
	srv, st, _ := newWorkerGroupServer(t)
	w, env := wgDo(t, srv, http.MethodPost, "/api/v1/workflows/",
		`{"name":"labels-wf","cwl":`+jsonString(cwltoolSecretsCWL)+`}`, secretsTestToken)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: status %d: %s", w.Code, w.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(env.Data, &created); err != nil || created.ID == "" {
		t.Fatalf("create: no id in %s", env.Data)
	}
	id := created.ID
	srv.store = failingLabelVocabularyStore{Store: st}

	for _, c := range []struct {
		name, token string
		admin       bool
	}{
		{"user", secretsTestToken, false},
		{"admin", adminAuthToken, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, env := wgDo(t, srv, http.MethodPatch, "/api/v1/workflows/"+id+"/labels",
				`{"labels":{"tier":"gold"}}`, c.token)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status %d, want 500: %s", w.Code, w.Body.String())
			}
			if env.Error == nil || env.Error.Code != model.ErrInternal {
				t.Fatalf("error = %+v", env.Error)
			}
			if shown := strings.Contains(w.Body.String(), storeErrorDetail); shown != c.admin {
				t.Errorf("detail in the answer = %v, want %v: %s", shown, c.admin, w.Body.String())
			}
		})
	}
}

// A ToModel failure comes from the submitted document: every caller gets the
// message as a 400.
func TestCreateWorkflow_ToModelErrorIsCallerError(t *testing.T) {
	srv, _, _ := newWorkerGroupServer(t)
	cwlText := strings.Replace(cwltoolSecretsCWL, "secrets: [password]", "secrets: [nosuch]", 1)
	w, env := wgDo(t, srv, http.MethodPost, "/api/v1/workflows/",
		`{"name":"bad-secrets","cwl":`+jsonString(cwlText)+`}`, secretsTestToken)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", w.Code, w.Body.String())
	}
	if env.Error == nil || !strings.Contains(env.Error.Message, `cwltool:Secrets: unknown input "nosuch"`) {
		t.Errorf("error = %+v, want the parser message", env.Error)
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
