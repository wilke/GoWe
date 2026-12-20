package tokencheck

import (
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/pkg/model"
)

const (
	svcImgNode = "0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f"
	svcImgSHA  = "4c3f1d5e6a7b8c9d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f"
)

// serviceWorkflow parses a one-step service workflow whose tool runs image
// (a dockerPull; a shock:// one gets its gowe:Image pin).
func serviceWorkflow(t *testing.T, image string) *model.Workflow {
	t.Helper()
	pin := ""
	if strings.HasPrefix(image, "shock://") {
		pin = "      gowe:Image:\n        sha256: " + svcImgSHA + "\n        size_bytes: 1024\n"
	}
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
        dockerPull: "` + image + `"
    hints:
` + pin + `      gowe:Execution:
        worker_group: llm
      gowe:Service:
        port_input: port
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
	wf, err := p.ToModel(graph, "svc")
	if err != nil {
		t.Fatalf("ToModel: %v", err)
	}
	wf.RawCWL = raw
	if _, isService, err := model.ValidateServiceWorkflow(wf); !isService || err != nil {
		t.Fatalf("not a valid service workflow: %v %v", isService, err)
	}
	return wf
}

// A service workflow accepts a storage_token only when its tool's image is
// a Shock node on storage_host (normalised by the caller); any other service
// workflow is refused, every other workflow is not looked at.
func TestServiceStorageToken_ShockImage(t *testing.T) {
	const host = "shock.example.org"
	shockSvc := serviceWorkflow(t, "shock://Shock.Example.org/node/"+svcImgNode)
	otherHostSvc := serviceWorkflow(t, "shock://other.example.org/node/"+svcImgNode)
	sifSvc := serviceWorkflow(t, "vllm.sif")
	noRaw := *shockSvc
	noRaw.RawCWL = ""
	ordinary := &model.Workflow{Steps: []model.Step{{ID: "s", Hints: &model.StepHints{WorkerGroup: "llm"}}}}
	tests := []struct {
		name    string
		wf      *model.Workflow
		has     bool
		host    string
		refused bool
	}{
		{"Shock image on the storage host", shockSvc, true, host, false},
		{"Shock image, storage host with the default port", shockSvc, true, host + ":443", false},
		{"Shock image on another host", otherHostSvc, true, host, true},
		{"Shock image, storage host of another port", shockSvc, true, host + ":7445", true},
		{"Shock image, empty storage host", shockSvc, true, "", true},
		{"no Shock image", sifSvc, true, host, true},
		{"no stored CWL", &noRaw, true, host, true},
		{"service, no storage token", sifSvc, false, "", false},
		{"ordinary workflow, storage token", ordinary, true, host, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ServiceStorageToken(tt.wf, tt.has, tt.host)
			if (got != nil) != tt.refused {
				t.Fatalf("ServiceStorageToken = %+v, want refused %v", got, tt.refused)
			}
			if got != nil && (got.Code != model.ErrValidation || got.Message != model.ServiceStorageCredentialRefused) {
				t.Errorf("error = %+v", got)
			}
		})
	}
}

// A service identity's service workflow is refused with any shock://
// location or path in its inputs (any letter case, any depth) or a shock://
// output destination, whatever the storage token; a user's service and a
// service identity's batch workflow are not looked at.
func TestServiceShockStaging(t *testing.T) {
	svc := serviceWorkflow(t, "shock://shock.example.org/node/"+svcImgNode)
	batch := &model.Workflow{Steps: []model.Step{{ID: "s", Hints: &model.StepHints{WorkerGroup: "llm"}}}}
	shockFile := map[string]any{"class": "File", "location": "shock://shock.example.org/node/" + svcImgNode}
	tests := []struct {
		name     string
		wf       *model.Workflow
		inputs   map[string]any
		dest     string
		identity bool
		field    string // "" = accepted
	}{
		{"no Shock", svc, map[string]any{"port": 8000}, "", true, ""},
		{"ws destination", svc, map[string]any{"port": 8000}, "ws:///u@bvbrc/home/out/", true, ""},
		{"shock input", svc, map[string]any{"in": shockFile}, "", true, "inputs"},
		{"SHOCK:// path in a nested record", svc, map[string]any{"r": map[string]any{"x": []any{map[string]any{"class": "File", "path": "SHOCK://h/node/" + svcImgNode}}}}, "", true, "inputs"},
		{"shock secondaryFile", svc, map[string]any{"in": map[string]any{"class": "File", "location": "file:///x", "secondaryFiles": []any{shockFile}}}, "", true, "inputs"},
		{"shock destination", svc, map[string]any{"port": 8000}, "shock://shock.example.org", true, "output_destination"},
		{"Shock destination, any case", svc, map[string]any{"port": 8000}, "Shock://shock.example.org", true, "output_destination"},
		{"user's service, shock input", svc, map[string]any{"in": shockFile}, "shock://shock.example.org", false, ""},
		{"service identity's batch workflow, shock input", batch, map[string]any{"in": shockFile}, "shock://shock.example.org", true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ServiceShockStaging(tt.wf, tt.inputs, tt.dest, tt.identity)
			if (got != nil) != (tt.field != "") {
				t.Fatalf("ServiceShockStaging = %+v, want refused %v", got, tt.field != "")
			}
			if got != nil && (got.Code != model.ErrValidation || got.Message != model.ServiceShockStagingRefused ||
				len(got.Details) != 1 || got.Details[0].Field != tt.field) {
				t.Errorf("error = %+v, want %q on %s", got, model.ServiceShockStagingRefused, tt.field)
			}
		})
	}
}

// A service identity's service workflow with a Shock image and no
// storage_token is refused; with one, a user's service, a non-Shock image
// and a batch workflow are not.
func TestServiceShockImage(t *testing.T) {
	shockSvc := serviceWorkflow(t, "shock://shock.example.org/node/"+svcImgNode)
	sifSvc := serviceWorkflow(t, "vllm.sif")
	batch := &model.Workflow{Steps: []model.Step{{ID: "s", Hints: &model.StepHints{WorkerGroup: "llm"}}}}
	tests := []struct {
		name            string
		wf              *model.Workflow
		hasStorageToken bool
		serviceIdentity bool
		refused         bool
	}{
		{"service identity, Shock image, no storage token", shockSvc, false, true, true},
		{"service identity, Shock image, storage token", shockSvc, true, true, false},
		{"user, Shock image, no storage token", shockSvc, false, false, false},
		{"service identity, sif image", sifSvc, false, true, false},
		{"service identity, batch workflow", batch, false, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ServiceShockImage(tt.wf, tt.hasStorageToken, tt.serviceIdentity)
			if (got != nil) != tt.refused {
				t.Fatalf("ServiceShockImage = %+v, want refused %v", got, tt.refused)
			}
			if got != nil && (got.Code != model.ErrValidation || got.Message != model.ServiceShockImageRefused) {
				t.Errorf("error = %+v", got)
			}
		})
	}
}
