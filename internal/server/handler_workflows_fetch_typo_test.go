package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/parser"
)

// typoDatasetCWL has a cache dataset carrying a fetch-only key (sha256):
// refused at registration as a probable misspelt mode, but a stored
// workflow with it (registered before that rule) still parses.
const typoDatasetCWL = `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
$graph:
  - id: tool
    class: CommandLineTool
    baseCommand: ["true"]
    inputs: []
    outputs: []
    requirements:
      DockerRequirement:
        dockerPull: python.sif
    hints:
      gowe:ResourceData:
        datasets:
          - id: ref
            mode: cache
            sha256: a528d9390e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f80910000
  - id: main
    class: Workflow
    inputs: []
    outputs: []
    steps:
      s:
        run: "#tool"
        in: []
        out: []
`

// The registration-only rules of gowe:ResourceData apply to create and
// replace, never to a stored workflow at submission.
func TestFetchDatasetTypo_RegistrationOnly(t *testing.T) {
	srv, _, _ := storageAPIServer(t)
	p := parser.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	graph, err := p.ParseGraph([]byte(typoDatasetCWL))
	if err != nil {
		t.Fatalf("ParseGraph: %v", err)
	}
	wf, err := p.ToModel(graph, "typo")
	if err != nil {
		t.Fatalf("ToModel: %v", err)
	}
	now := time.Now().UTC()
	wf.ID, wf.Name, wf.RawCWL, wf.Class, wf.CreatedAt, wf.UpdatedAt = "wf_typo", "typo", typoDatasetCWL, "Workflow", now, now
	wf.CreatedBy = "tester"
	if err := srv.store.CreateWorkflow(context.Background(), wf); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]any{"workflow_id": "wf_typo", "inputs": map[string]any{}})
	if w, _ := doPostAs(t, srv, "/api/v1/submissions", string(body), userAuthToken); w.Code != http.StatusCreated {
		t.Fatalf("submit stored workflow: %d %s, want 201", w.Code, w.Body.String())
	}

	reg, _ := json.Marshal(map[string]any{"name": "typo2", "cwl": typoDatasetCWL})
	w, _ := doPostAs(t, srv, "/api/v1/workflows/", string(reg), userAuthToken)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "only a mode: fetch entry has") {
		t.Fatalf("register: %d %s, want 400 naming the misspelt mode", w.Code, w.Body.String())
	}
	w, _ = doPutAs(t, srv, "/api/v1/workflows/wf_typo/", string(reg), userAuthToken)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "only a mode: fetch entry has") {
		t.Fatalf("replace: %d %s, want 400 naming the misspelt mode", w.Code, w.Body.String())
	}
}
