package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Registration never resolves a reference to a file on the server: a
// workflow whose step runs a local path is refused with 400 and the file's
// content appears nowhere in the answer.
func TestCreateWorkflow_RefusesLocalFileReference(t *testing.T) {
	const secret = "server-local-tool-secret-91c"
	dir := t.TempDir()
	tool := filepath.Join(dir, "clt.cwl")
	if err := os.WriteFile(tool, []byte("cwlVersion: v1.2\nclass: CommandLineTool\nbaseCommand: "+secret+"\ninputs: {}\noutputs: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cwl := "cwlVersion: v1.2\nclass: Workflow\ninputs: {}\noutputs: {}\nsteps:\n  s:\n    run: " + tool + "\n    in: {}\n    out: []\n"
	body, _ := json.Marshal(map[string]string{"name": "local-ref", "cwl": cwl})
	w, _ := doPost(t, testServer(), "/api/v1/workflows/", string(body))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "self-contained") || strings.Contains(w.Body.String(), secret) {
		t.Errorf("body = %s, want the refusal and not the file's content", w.Body.String())
	}
}
