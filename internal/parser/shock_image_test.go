package parser

import (
	"errors"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

const (
	testShockNode  = "0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f"
	testShockImage = "shock://Shock.Example.org:443/node/" + testShockNode
	testImageSHA   = "4c3f1d5e6a7b8c9d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f"
)

// TestToModel_ShockImage checks the registration rules of a container image
// stored as a Shock node (DockerRequirement.dockerPull shock://... with
// gowe:Image): every refusal is ErrInvalidContainerImage (HTTP 400).
func TestToModel_ShockImage(t *testing.T) {
	tool := func(block string) string {
		return `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
class: CommandLineTool
baseCommand: [echo]
inputs: []
outputs: []
` + block
	}
	pull := "requirements:\n  DockerRequirement:\n    dockerPull: \"" + testShockImage + "\"\n"
	pin := "hints:\n  gowe:Image:\n    sha256: " + testImageSHA + "\n"
	tests := []struct {
		name    string
		block   string
		wantErr string // "" = accepted
	}{
		{"shock image with gowe:Image", pull + pin, ""},
		{"with size_bytes", pull + pin + "    size_bytes: 5094096896\n", ""},
		{"gowe:Image under requirements", "requirements:\n  DockerRequirement:\n    dockerPull: \"" + testShockImage + "\"\n  gowe:Image:\n    sha256: " + testImageSHA + "\n", ""},
		{"same reference in hints and requirements", pull + pin + "  DockerRequirement:\n    dockerPull: \"" + testShockImage + "\"\n", ""},
		{"list-form class key", pull + pin + "    class: gowe:Image\n", ""},

		{"shock image without gowe:Image", pull, "must declare gowe:Image"},
		{"gowe:Image without shock image", "requirements:\n  DockerRequirement:\n    dockerPull: alpine\n" + pin, "not a Shock image reference"},
		{"gowe:Image without any image", pin, "not a Shock image reference"},
		{"upper-case scheme", strings.Replace(pull, "shock://", "SHOCK://", 1) + pin, "lower case"},
		{"no host", "requirements:\n  DockerRequirement:\n    dockerPull: \"shock://" + testShockNode + "\"\n" + pin, "host is required"},
		{"query", "requirements:\n  DockerRequirement:\n    dockerPull: \"" + testShockImage + "?download\"\n" + pin, "not allowed"},
		{"userinfo", "requirements:\n  DockerRequirement:\n    dockerPull: \"shock://u@shock.example.org/node/" + testShockNode + "\"\n" + pin, "not allowed"},
		{"missing sha256", pull + "hints:\n  gowe:Image:\n    size_bytes: 10\n", "sha256 is required"},
		{"upper-case sha256", pull + "hints:\n  gowe:Image:\n    sha256: " + strings.ToUpper(testImageSHA) + "\n", "64 lower-case hex"},
		{"short sha256", pull + "hints:\n  gowe:Image:\n    sha256: abc\n", "64 lower-case hex"},
		{"zero size", pull + pin + "    size_bytes: 0\n", "size_bytes"},
		{"fractional size", pull + pin + "    size_bytes: 1.5\n", "size_bytes"},
		{"string size", pull + pin + "    size_bytes: \"10\"\n", "size_bytes"},
		{"name is not a key", pull + pin + "    name: x.sif\n", `unknown key "name"`},
		{"unknown key", pull + pin + "    sha265: x\n", `unknown key "sha265"`},
		{"not a mapping", pull + "hints:\n  gowe:Image: " + testImageSHA + "\n", "must be a mapping"},
		{"both hints and requirements", "requirements:\n  DockerRequirement:\n    dockerPull: \"" + testShockImage + "\"\n  gowe:Image:\n    sha256: " + testImageSHA + "\n" + pin, "both hints and requirements"},
		{"shock reference in docker_image", "hints:\n  gowe:Execution:\n    docker_image: \"" + testShockImage + "\"\n", "gowe:Execution.docker_image"},
		{"shock reference in dockerImageId", "requirements:\n  DockerRequirement:\n    dockerPull: alpine\n    dockerImageId: \"" + testShockImage + "\"\n", "dockerImageId"},
		{"docker_image next to a shock image", pull + pin + "  gowe:Execution:\n    docker_image: alpine\n", "cannot be combined"},
		{"dockerImageId next to a shock image", "requirements:\n  DockerRequirement:\n    dockerPull: \"" + testShockImage + "\"\n    dockerImageId: x\n" + pin, "cannot be combined"},
		{"another dockerPull in hints", pull + pin + "  DockerRequirement:\n    dockerPull: alpine\n", "only image"},
		{"token injection", pull + pin + "  gowe:Execution:\n    inject_bvbrc_token: true\n", "inject_bvbrc_token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := testParser()
			graph, err := p.ParseGraph([]byte(tool(tt.block)))
			if err != nil {
				t.Fatalf("ParseGraph: %v", err)
			}
			_, err = p.ToModel(graph, "w")
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ToModel: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidContainerImage) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want ErrInvalidContainerImage containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestToModel_ShockImagePlacement checks that gowe:Image is read from a
// tool document only: on a workflow, a step (hints or requirements) or an
// ExpressionTool it is refused, and a step cannot bring a Shock image.
func TestToModel_ShockImagePlacement(t *testing.T) {
	wf := func(wfBlock, stepBlock string) string {
		return `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
$graph:
- id: tool
  class: CommandLineTool
  baseCommand: [echo]
  requirements:
    DockerRequirement:
      dockerPull: "` + testShockImage + `"
  hints:
    gowe:Image:
      sha256: ` + testImageSHA + `
  inputs: []
  outputs: []
- id: main
  class: Workflow
  inputs: []
  outputs: []
` + wfBlock + `  steps:
    s1:
      run: "#tool"
      in: []
      out: []
` + stepBlock
	}
	img := "        gowe:Image:\n          sha256: " + testImageSHA + "\n"
	tests := []struct {
		name, wfBlock, stepBlock, wantErr string
	}{
		{"tool only", "", "", ""},
		{"on the workflow", "  hints:\n    gowe:Image:\n      sha256: " + testImageSHA + "\n", "", "workflow"},
		{"on a step's hints", "", "      hints:\n" + img, "step s1"},
		{"on a step's requirements", "", "      requirements:\n" + img, "step s1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := testParser()
			graph, err := p.ParseGraph([]byte(wf(tt.wfBlock, tt.stepBlock)))
			if err != nil {
				t.Fatalf("ParseGraph: %v", err)
			}
			_, err = p.ToModel(graph, "w")
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ToModel: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidContainerImage) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want ErrInvalidContainerImage containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestImageSpecFromDocument checks the spec built from a (merged) tool's
// maps: host normalised, node id and pin taken, JSON numbers accepted.
func TestImageSpecFromDocument(t *testing.T) {
	reqs := map[string]any{"DockerRequirement": map[string]any{"class": "DockerRequirement", "dockerPull": testShockImage}}
	hints := map[string]any{"gowe:Image": map[string]any{"sha256": testImageSHA, "size_bytes": float64(5094096896)}}
	got, err := ImageSpecFromDocument(hints, reqs)
	if err != nil {
		t.Fatal(err)
	}
	want := model.ImageSpec{Host: "shock.example.org", NodeID: testShockNode, SHA256: testImageSHA, SizeBytes: 5094096896}
	if got == nil || *got != want {
		t.Fatalf("spec = %+v, want %+v", got, want)
	}
	if got, err := ImageSpecFromDocument(nil, map[string]any{"DockerRequirement": map[string]any{"dockerPull": "alpine"}}); got != nil || err != nil {
		t.Errorf("plain image: spec %+v err %v, want nil nil", got, err)
	}
}
