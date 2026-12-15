package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// TestStaticHandler_Revalidates checks that static assets are served with
// Cache-Control: no-cache, so a browser revalidates app.js after an upgrade
// instead of running a cached copy that does not match the templates.
func TestStaticHandler_Revalidates(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "js"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "js", "app.js"), []byte("// app"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	StaticHandler(dir).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/js/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("Cache-Control = %q, want %q", got, "no-cache")
	}
}
