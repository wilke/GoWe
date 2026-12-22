package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/pkg/model"
)

// storeFetchServiceWorkflow stores (as registered) a one-step service
// workflow whose tool runs vllm.sif with a fetch dataset on the storage
// host, and returns its id.
func storeFetchServiceWorkflow(t *testing.T, srv *Server, id string) string {
	t.Helper()
	raw := `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
$graph:
  - id: srv
    class: CommandLineTool
    baseCommand: [serve]
    inputs:
      port:
        type: int
    outputs: []
    requirements:
      DockerRequirement:
        dockerPull: vllm.sif
    hints:
      gowe:Execution:
        worker_group: llm
      gowe:Service:
        port_input: port
      gowe:ResourceData:
        datasets:
          - id: weights
            mode: fetch
            source: "shock://` + storageAPIHost + `/node/0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f"
            sha256: a528d9390e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f80910000
            size_bytes: 1024
            format: squashfs
            path: /models/hub
  - id: main
    class: Workflow
    inputs:
      port: int
    outputs: []
    steps:
      s:
        run: "#srv"
        in:
          port: port
        out: []
`
	p := parser.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	graph, err := p.ParseGraph([]byte(raw))
	if err != nil {
		t.Fatalf("ParseGraph: %v", err)
	}
	wf, err := p.ToModel(graph, id)
	if err != nil {
		t.Fatalf("ToModel: %v", err)
	}
	now := time.Now().UTC()
	wf.ID, wf.Name, wf.RawCWL, wf.Class, wf.CreatedAt, wf.UpdatedAt = id, id, raw, "Workflow", now, now
	if err := srv.store.CreateWorkflow(context.Background(), wf); err != nil {
		t.Fatal(err)
	}
	return id
}

// A service identity's service workflow with a local image and a fetch
// dataset is accepted with a storage token for the dataset's host and
// refused (400) without one or with one for another host; a user's is
// accepted.
func TestCreateSubmission_FetchDatasetService(t *testing.T) {
	tests := []struct {
		name     string
		storage  bool
		host     string
		user     bool
		wantCode int
		wantMsg  string
	}{
		{name: "service identity with a storage token", storage: true, host: storageAPIHost, wantCode: http.StatusCreated},
		{name: "service identity, storage token for another host", storage: true, host: "other.example.org", wantCode: http.StatusBadRequest, wantMsg: model.ServiceStorageCredentialRefused},
		{name: "service identity without a storage token", wantCode: http.StatusBadRequest, wantMsg: model.ServiceShockImageRefused},
		{name: "user", user: true, wantCode: http.StatusCreated},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, st, _ := storageAPIServer(t, WithGroupPolicy(svcGroupPolicy(t, "llm")))
			svcRaw, _ := mintServiceToken(t, st, svcTestName, nil)
			wfID := storeFetchServiceWorkflow(t, srv, "wf_svc_fetch_"+string(rune('a'+i)))
			req := map[string]any{"workflow_id": wfID, "inputs": map[string]any{"port": 8000}}
			if tt.storage {
				req["storage_token"], req["storage_host"] = storageAPIToken, tt.host
			}
			body, _ := json.Marshal(req)
			caller := svcRaw
			if tt.user {
				caller = userAuthToken
			}
			w, env := doPostAs(t, srv, "/api/v1/submissions", string(body), caller)
			if w.Code != tt.wantCode {
				t.Fatalf("status %d, want %d: %s", w.Code, tt.wantCode, w.Body.String())
			}
			if tt.wantMsg != "" && (env.Error == nil || env.Error.Message != tt.wantMsg) {
				t.Errorf("error = %+v, want %q", env.Error, tt.wantMsg)
			}
		})
	}
}
