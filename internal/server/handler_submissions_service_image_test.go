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
	"github.com/me/gowe/pkg/model"
)

// storeServiceImageWorkflow stores (as registered) a one-step service
// workflow whose tool runs the Shock image shock://<imageHost>/node/<id>,
// with an int port and an optional File data input, and returns its id.
func storeServiceImageWorkflow(t *testing.T, srv *Server, id, imageHost string) string {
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
      data:
        type: File?
    outputs: []
    requirements:
      DockerRequirement:
        dockerPull: "shock://` + imageHost + `/node/0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f"
    hints:
      gowe:Image:
        sha256: 4c3f1d5e6a7b8c9d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f
        size_bytes: 1024
      gowe:Execution:
        worker_group: llm
      gowe:Service:
        port_input: port
  - id: main
    class: Workflow
    inputs:
      port: int
      data: File?
    outputs: []
    steps:
      s:
        run: "#srv"
        in:
          port: port
          data: data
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

// A service identity may submit a service workflow with a storage_token
// only when its tool's image is a Shock node on storage_host, never with a
// shock:// input or output destination (with or without one), and needs one
// for a Shock image; a user's service with a Shock image is accepted.
func TestCreateSubmission_ServiceImageStorageToken(t *testing.T) {
	shockInput := map[string]any{"class": "File", "location": "shock://" + storageAPIHost + "/node/0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f"}
	tests := []struct {
		name      string
		imageHost string
		storage   bool
		host      string
		data      any
		dest      string
		user      bool // submit as a user instead of the service identity
		wantCode  int
		wantMsg   string
	}{
		{name: "image on the storage host", imageHost: storageAPIHost, storage: true, host: storageAPIHost, wantCode: http.StatusCreated},
		{name: "image on the storage host, storage host in another form", imageHost: storageAPIHost, storage: true, host: "SHOCK.example.org:443", wantCode: http.StatusCreated},
		{name: "image on another host", imageHost: "other.example.org", storage: true, host: storageAPIHost,
			wantCode: http.StatusBadRequest, wantMsg: model.ServiceStorageCredentialRefused},
		{name: "shock:// input", imageHost: storageAPIHost, storage: true, host: storageAPIHost, data: shockInput,
			wantCode: http.StatusBadRequest, wantMsg: model.ServiceShockStagingRefused},
		{name: "shock:// destination", imageHost: storageAPIHost, storage: true, host: storageAPIHost, dest: storageAPIDest,
			wantCode: http.StatusBadRequest, wantMsg: model.ServiceShockStagingRefused},
		{name: "shock:// input, no storage token", imageHost: storageAPIHost, data: shockInput,
			wantCode: http.StatusBadRequest, wantMsg: model.ServiceShockStagingRefused},
		{name: "Shock image, no storage token", imageHost: storageAPIHost,
			wantCode: http.StatusBadRequest, wantMsg: model.ServiceShockImageRefused},
		{name: "user's service, Shock image, no storage token", imageHost: storageAPIHost, user: true,
			wantCode: http.StatusCreated},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, st, logs := storageAPIServer(t, WithGroupPolicy(svcGroupPolicy(t, "llm")))
			svcRaw, _ := mintServiceToken(t, st, svcTestName, nil)
			wfID := storeServiceImageWorkflow(t, srv, "wf_svc_img_"+string(rune('a'+i)), tt.imageHost)
			inputs := map[string]any{"port": 8000}
			if tt.data != nil {
				inputs["data"] = tt.data
			}
			req := map[string]any{"workflow_id": wfID, "inputs": inputs}
			if tt.storage {
				req["storage_token"], req["storage_host"] = storageAPIToken, tt.host
			}
			if tt.dest != "" {
				req["output_destination"] = tt.dest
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
			if strings.Contains(w.Body.String(), storageAPIToken) || strings.Contains(logs.String(), storageAPIToken) {
				t.Error("the answer or the log contains the storage token")
			}
			subs, _, err := st.ListSubmissions(context.Background(), model.ListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if want := map[bool]int{true: 1, false: 0}[tt.wantCode == http.StatusCreated]; len(subs) != want {
				t.Errorf("submissions stored: %d, want %d", len(subs), want)
			}
		})
	}
}
