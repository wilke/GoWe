package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/pkg/model"
)

// The UI delete of a top-level submission removes its server staging
// directories.
func TestHandleSubmissionDelete_RemovesStagingDirs(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	st := setupTestStore(t)
	defer st.Close()
	sub := seedCancelTestSubmission(t, st, testWSUser)
	dir, err := serverfs.LiteralDir(sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lit.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/submissions/"+sub.ID, nil)
	req.SetPathValue("id", sub.ID)
	req = withSession(req, &model.Session{ID: "s1", Username: sub.SubmittedBy, Role: "user"})
	rec := httptest.NewRecorder()
	newTestUI(st).HandleSubmissionDelete(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %q, want 200", rec.Code, rec.Body.String())
	}
	if _, err := os.Lstat(dir); err == nil {
		t.Errorf("%s still there after the delete", dir)
	}
}
