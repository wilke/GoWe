package tokencheck

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/pkg/model"
)

const fetchEntryYAML = `          - id: weights
            mode: fetch
            source: "shock://shock.example.org/node/` + svcImgNode + `"
            sha256: a528d9390e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f80910000
            size_bytes: 1024
            format: squashfs
            path: /models/hub
`

// fetchWorkflow parses a one-step workflow whose tool (python.sif) has the
// datasets entries (YAML, indented as fetchEntryYAML) under its hints;
// service makes it a service workflow.
func fetchWorkflow(t *testing.T, entries string, service bool) *model.Workflow {
	t.Helper()
	svc, port, portIn, portWf := "", "", "", "    inputs: []\n"
	if service {
		svc = "      gowe:Execution:\n        worker_group: llm\n      gowe:Service:\n        port_input: port\n"
		port = "    inputs:\n      port:\n        type: int\n"
		portIn = "        in:\n          port: port\n"
		portWf = "    inputs:\n      port: int\n"
	} else {
		port = "    inputs: []\n"
		portIn = "        in: []\n"
	}
	raw := `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
$graph:
  - id: tool
    class: CommandLineTool
    baseCommand: [serve]
` + port + `    outputs: []
    requirements:
      DockerRequirement:
        dockerPull: python.sif
    hints:
` + svc + `      gowe:ResourceData:
        datasets:
` + entries + `  - id: main
    class: Workflow
` + portWf + `    outputs: []
    steps:
      s:
        run: "#tool"
` + portIn + `        out: []
`
	p := parser.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	graph, err := p.ParseGraph([]byte(raw))
	if err != nil {
		t.Fatalf("ParseGraph: %v", err)
	}
	wf, err := p.ToModel(graph, "fetch")
	if err != nil {
		t.Fatalf("ToModel: %v", err)
	}
	wf.RawCWL = raw
	return wf
}

// A job cwl:requirements entry of class gowe:ResourceData is refused when it
// holds a fetch entry, or when a tool of the workflow has one; any other
// is left alone.
func TestJobResourceDataRequirement(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := &Checker{Parser: parser.New(logger), Logger: logger}
	withFetch := fetchWorkflow(t, fetchEntryYAML, false)
	plain := fetchWorkflow(t, "          - id: ref\n            mode: prestage\n", false)
	rd := func(mode string) map[string]any {
		return map[string]any{"cwl:requirements": []any{map[string]any{"class": "gowe:ResourceData",
			"datasets": []any{map[string]any{"id": "x", "mode": mode}}}}}
	}
	tests := []struct {
		name    string
		wf      *model.Workflow
		inputs  map[string]any
		refused bool
	}{
		{"fetch entry in the job", plain, rd(" FETCH "), true},
		{"cache entry, tool has a fetch dataset", withFetch, rd("cache"), true},
		{"cache entry, no fetch dataset", plain, rd("cache"), false},
		{"other class, tool has a fetch dataset", withFetch, map[string]any{"cwl:requirements": []any{map[string]any{"class": "ResourceRequirement"}}}, false},
		{"no requirements", withFetch, map[string]any{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiErr, _ := c.Check(context.Background(), tt.wf, tt.inputs, nil, false)
			refused := apiErr != nil && apiErr.Message == JobResourceDataRequirementRefused
			if refused != tt.refused {
				t.Fatalf("Check = %+v, want refused %v", apiErr, tt.refused)
			}
			if refused && apiErr.Code != model.ErrValidation {
				t.Errorf("code = %s, want VALIDATION", apiErr.Code)
			}
		})
	}
}

// A service identity's service workflow with a fetch dataset is refused
// whatever the token; a user's service, and a service identity's batch
// workflow, are not.
func TestServiceFetchDataset(t *testing.T) {
	svc := fetchWorkflow(t, fetchEntryYAML, true)
	if _, isService, err := model.ValidateServiceWorkflow(svc); !isService || err != nil {
		t.Fatalf("not a valid service workflow: %v %v", isService, err)
	}
	plainSvc := fetchWorkflow(t, "          - id: ref\n            mode: prestage\n", true)
	batch := fetchWorkflow(t, fetchEntryYAML, false)
	tests := []struct {
		name            string
		wf              *model.Workflow
		serviceIdentity bool
		refused         bool
	}{
		{"service identity, fetch dataset", svc, true, true},
		{"user, fetch dataset", svc, false, false},
		{"service identity, no fetch dataset", plainSvc, true, false},
		{"service identity, batch workflow", batch, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ServiceFetchDataset(tt.wf, tt.serviceIdentity)
			if (got != nil) != tt.refused {
				t.Fatalf("ServiceFetchDataset = %+v, want refused %v", got, tt.refused)
			}
			if got != nil && (got.Code != model.ErrValidation || !strings.Contains(got.Message, "fetch dataset")) {
				t.Errorf("error = %+v, want VALIDATION %q", got, model.ServiceFetchDatasetRefused)
			}
		})
	}
}
