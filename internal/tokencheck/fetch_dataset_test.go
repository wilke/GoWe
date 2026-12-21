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

// artifactServiceWorkflow parses a one-step service workflow whose tool
// runs image (a dockerPull; a shock:// one gets its gowe:Image pin) and has
// the datasets entries (YAML, indented as fetchEntryYAML; "" for none).
// The parser refuses a Shock image and a dataset on different hosts
// (ToModel), so that case is tested in the scheduler, store and worker.
func artifactServiceWorkflow(t *testing.T, image, entries string) *model.Workflow {
	t.Helper()
	pin, rd := "", ""
	if strings.HasPrefix(image, "shock://") {
		pin = "      gowe:Image:\n        sha256: " + svcImgSHA + "\n        size_bytes: 1024\n"
	}
	if entries != "" {
		rd = "      gowe:ResourceData:\n        datasets:\n" + entries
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
` + rd + `  - id: main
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

// fetchEntryOn is fetchEntryYAML with its source on host.
func fetchEntryOn(host string) string {
	return strings.Replace(fetchEntryYAML, "shock.example.org", host, 1)
}

// A service workflow with a storage_token is accepted when its tool has at
// least one Shock artifact (Shock image, fetch dataset) and every one is on
// storage_host; without a storage token a service identity's service with
// any Shock artifact is refused, a user's is not.
func TestServiceArtifacts_FetchDataset(t *testing.T) {
	const host = "shock.example.org"
	localDS := artifactServiceWorkflow(t, "vllm.sif", fetchEntryOn(host))
	shockDS := artifactServiceWorkflow(t, "shock://"+host+"/node/"+svcImgNode, fetchEntryOn(host))
	localOtherDS := artifactServiceWorkflow(t, "vllm.sif", fetchEntryOn("other.example.org"))
	none := artifactServiceWorkflow(t, "vllm.sif", "")
	tests := []struct {
		name            string
		wf              *model.Workflow
		hasStorageToken bool
		serviceIdentity bool
		want            string // "" = accepted
	}{
		{"local image + dataset on the host", localDS, true, true, ""},
		{"Shock image + dataset on the host", shockDS, true, true, ""},
		{"dataset on another host", localOtherDS, true, true, model.ServiceStorageCredentialRefused},
		{"storage token, no Shock artifact", none, true, true, model.ServiceStorageCredentialRefused},
		{"dataset, no storage token", localDS, false, true, model.ServiceShockImageRefused},
		{"Shock image + dataset, no storage token", shockDS, false, true, model.ServiceShockImageRefused},
		{"no artifact, no storage token", none, false, true, ""},
		{"user's service, dataset, no storage token", localDS, false, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ServiceStorageToken(tt.wf, tt.hasStorageToken, host)
			if got == nil {
				got = ServiceShockImage(tt.wf, tt.hasStorageToken, tt.serviceIdentity)
			}
			if tt.want == "" {
				if got != nil {
					t.Fatalf("refused: %+v", got)
				}
				return
			}
			if got == nil || got.Code != model.ErrValidation || got.Message != tt.want {
				t.Fatalf("error = %+v, want VALIDATION %q", got, tt.want)
			}
		})
	}
}

// A shock:// job location or destination refuses a service identity's
// service with a fetch dataset, with or without a storage token.
func TestServiceShockStaging_FetchDataset(t *testing.T) {
	wf := artifactServiceWorkflow(t, "vllm.sif", fetchEntryOn("shock.example.org"))
	shockFile := map[string]any{"class": "File", "location": "shock://shock.example.org/node/" + svcImgNode}
	if got := ServiceShockStaging(wf, map[string]any{"in": shockFile}, "", true); got == nil || got.Message != model.ServiceShockStagingRefused {
		t.Errorf("shock:// input: %+v", got)
	}
	if got := ServiceShockStaging(wf, map[string]any{"port": 8000}, "shock://shock.example.org", true); got == nil || got.Message != model.ServiceShockStagingRefused {
		t.Errorf("shock:// destination: %+v", got)
	}
}
