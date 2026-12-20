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

// TestToModel_ShockImageEverywhere checks that the early 400 is given
// wherever a Shock image can appear, at depth 1 and inside a nested
// sub-workflow: a sub-workflow's CommandLineTool with a Shock dockerPull
// and no gowe:Image, a step's DockerRequirement (requirements or hints)
// and a workflow's DockerRequirement naming a Shock image.
func TestToModel_ShockImageEverywhere(t *testing.T) {
	pull := func(indent string) string {
		return indent + "DockerRequirement:\n" + indent + "  dockerPull: \"" + testShockImage + "\"\n"
	}
	pin := func(indent string) string {
		return indent + "gowe:Image:\n" + indent + "  sha256: " + testImageSHA + "\n"
	}
	// doc is a parent whose step outer runs sub-workflow sub1; sub1's step
	// mid runs sub-workflow sub2 (nested); sub2's step leaf runs tool leaf.
	// Blocks are inserted at the workflow level of wf (main, sub1 or sub2),
	// at the step of that workflow, or into the leaf tool.
	doc := func(where, block string) string {
		ins := func(w string) string {
			if w == where {
				return block
			}
			return ""
		}
		return `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
$graph:
- id: leaf
  class: CommandLineTool
  baseCommand: ["true"]
` + ins("tool") + `  inputs: []
  outputs: []
- id: sub2
  class: Workflow
` + ins("wf:sub2") + `  inputs: []
  outputs: []
  steps:
    leaf_step:
      run: "#leaf"
      in: []
      out: []
` + ins("step:sub2") + `- id: sub1
  class: Workflow
  requirements:
    SubworkflowFeatureRequirement: {}
` + ins("wf:sub1") + `  inputs: []
  outputs: []
  steps:
    mid:
      run: "#sub2"
      in: []
      out: []
` + ins("step:sub1") + `- id: main
  class: Workflow
  requirements:
    SubworkflowFeatureRequirement: {}
  inputs: []
  outputs: []
  steps:
    outer:
      run: "#sub1"
      in: []
      out: []
`
	}
	tests := []struct {
		name, where, block, wantErr string
	}{
		{"nested tool with gowe:Image", "tool", "  requirements:\n" + pull("    ") + "  hints:\n" + pin("    "), ""},
		{"nested tool without gowe:Image", "tool", "  requirements:\n" + pull("    "), "must declare gowe:Image"},
		{"nested tool, bad reference", "tool", "  requirements:\n    DockerRequirement:\n      dockerPull: \"shock://" + testShockNode + "\"\n  hints:\n" + pin("    "), "host is required"},
		{"sub-workflow hints", "wf:sub1", "  hints:\n" + pull("    "), "workflow sub1"},
		{"nested sub-workflow requirements", "wf:sub2", "  requirements:\n" + pull("    "), "workflow sub2"},
		{"step requirements at depth 1", "step:sub1", "      requirements:\n" + pull("        "), "step mid"},
		{"step hints, nested", "step:sub2", "      hints:\n" + pull("        "), "step leaf_step"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := testParser()
			graph, err := p.ParseGraph([]byte(doc(tt.where, tt.block)))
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

	// At depth 1: the top-level workflow and a top-level step.
	top := `cwlVersion: v1.2
$graph:
- id: tool
  class: CommandLineTool
  baseCommand: ["true"]
  inputs: []
  outputs: []
- id: main
  class: Workflow
`
	for name, d := range map[string]string{
		"workflow requirements": top + "  requirements:\n" + pull("    ") + "  inputs: []\n  outputs: []\n  steps:\n    s:\n      run: \"#tool\"\n      in: []\n      out: []\n",
		"workflow hints":        top + "  hints:\n" + pull("    ") + "  inputs: []\n  outputs: []\n  steps:\n    s:\n      run: \"#tool\"\n      in: []\n      out: []\n",
		"step requirements":     top + "  inputs: []\n  outputs: []\n  steps:\n    s:\n      run: \"#tool\"\n      in: []\n      out: []\n      requirements:\n" + pull("        "),
	} {
		t.Run("top level "+name, func(t *testing.T) {
			p := testParser()
			graph, err := p.ParseGraph([]byte(d))
			if err != nil {
				t.Fatalf("ParseGraph: %v", err)
			}
			if _, err := p.ToModel(graph, "w"); !errors.Is(err, ErrInvalidContainerImage) || !strings.Contains(err.Error(), "only in the tool document") {
				t.Fatalf("err = %v, want the Shock image placement refusal", err)
			}
		})
	}
}

// size_bytes above 2^53 is refused at registration (a JSON number cannot
// hold it exactly, so it would only fail later at dispatch).
func TestToModel_ShockImageSizeCap(t *testing.T) {
	for size, ok := range map[string]bool{"9007199254740992": true, "9007199254740993": false, "18446744073709551615": false} {
		t.Run(size, func(t *testing.T) {
			doc := `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
class: CommandLineTool
baseCommand: [echo]
inputs: []
outputs: []
requirements:
  DockerRequirement:
    dockerPull: "` + testShockImage + `"
hints:
  gowe:Image:
    sha256: ` + testImageSHA + `
    size_bytes: ` + size + "\n"
			p := testParser()
			graph, err := p.ParseGraph([]byte(doc))
			if err != nil {
				t.Fatalf("ParseGraph: %v", err)
			}
			_, err = p.ToModel(graph, "w")
			if ok != (err == nil) {
				t.Fatalf("size_bytes %s: err = %v, want ok = %v", size, err, ok)
			}
		})
	}
}
