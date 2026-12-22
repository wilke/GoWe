package parser

import (
	"errors"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

// gowe:Execution.gpu_placement (#450): pack or spread, only with gpu_memory
// on a gowe:Service tool run by a top-level step; the step's value wins.
func TestGPUPlacement_Parsed(t *testing.T) {
	stepExec := func(lines ...string) string {
		var b strings.Builder
		b.WriteString("          gowe:Execution:\n")
		for _, l := range lines {
			b.WriteString("            " + l + "\n")
		}
		return b.String()
	}
	tests := []struct {
		name      string
		toolHints string
		stepHints string
		want      string
	}{
		{"absent", gpuMemTool("gpu_memory: 24GiB"), "", ""},
		{"spread", gpuMemTool("gpu_memory: 24GiB", "gpu_placement: spread"), "", model.GPUPlacementSpread},
		{"pack", gpuMemTool("gpu_memory: 24GiB", "gpu_placement: pack"), "", model.GPUPlacementPack},
		{"step spread wins over tool pack", gpuMemTool("gpu_memory: 24GiB", "gpu_placement: pack"),
			stepExec("gpu_placement: spread"), model.GPUPlacementSpread},
		{"step pack wins over tool spread", gpuMemTool("gpu_memory: 24GiB", "gpu_placement: spread"),
			stepExec("gpu_placement: pack"), model.GPUPlacementPack},
		{"step without placement keeps the tool's", gpuMemTool("gpu_memory: 24GiB", "gpu_placement: spread"),
			stepExec("gpu_memory: 16GiB"), model.GPUPlacementSpread},
		{"placement on the step, gpu_memory on the tool", gpuMemTool("gpu_memory: 24GiB"),
			stepExec("gpu_placement: spread"), model.GPUPlacementSpread},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, err := modelStepHints(t, serviceGraphDoc(tt.toolHints, "", tt.stepHints, ""))
			if err != nil {
				t.Fatal(err)
			}
			if h == nil || h.GPUPlacement != tt.want || h.GPUMemoryMB == 0 || h.Service == nil {
				t.Fatalf("hints = %+v, want GPUPlacement %q with GPU memory and a service", h, tt.want)
			}
		})
	}
}

func TestGPUPlacement_Refused(t *testing.T) {
	const placeOnly = "      gowe:Execution:\n        gpu_placement: spread\n"
	const memAndPlace = "      gowe:Execution:\n        gpu_memory: 24GiB\n        gpu_placement: spread\n"
	subTool := strings.Replace(nestedSvcTool("x"), "              gowe:Service:\n                port_input: port\n",
		"              gowe:Execution:\n                gpu_placement: spread\n", 1)
	tests := []struct {
		name    string
		doc     string
		wantErr string
	}{
		{"unknown value", serviceGraphDoc(gpuMemTool("gpu_memory: 24GiB", "gpu_placement: tight"), "", "", ""),
			`gowe:Execution.gpu_placement "tight" is not valid`},
		{"upper case value", serviceGraphDoc(gpuMemTool("gpu_memory: 24GiB", "gpu_placement: Spread"), "", "", ""),
			`gowe:Execution.gpu_placement "Spread" is not valid`},
		{"empty value", serviceGraphDoc(gpuMemTool("gpu_memory: 24GiB", `gpu_placement: ""`), "", "", ""),
			`gowe:Execution.gpu_placement "" is not valid`},
		{"not a string", serviceGraphDoc(gpuMemTool("gpu_memory: 24GiB", "gpu_placement: 1"), "", "", ""),
			"gowe:Execution.gpu_placement 1 is not valid"},
		{"service without gpu_memory", serviceGraphDoc(gpuMemTool("gpu_placement: spread"), "", "", ""),
			"gowe:Execution.gpu_placement is only valid together with gpu_memory"},
		{"pack without gpu_memory", serviceGraphDoc(gpuMemTool("gpu_placement: pack"), "", "", ""),
			"gowe:Execution.gpu_placement is only valid together with gpu_memory"},
		{"plain tool with gpu_memory", graphDoc(memAndPlace, "", "", ""),
			"gowe:Execution.gpu_memory is only valid on a gowe:Service tool"},
		{"plain tool without gpu_memory", graphDoc(placeOnly, "", "", ""),
			"gowe:Execution.gpu_placement is only valid together with gpu_memory"},
		{"tool in a sub-workflow", nestedServiceDoc("other", subTool),
			"gowe:Execution.gpu_placement is declared on tool x of sub-workflow inner"},
		{"sub-workflow step", subWFDoc("", `        s:
          hints:
            gowe:Execution:
              gpu_placement: spread
          run:
            class: CommandLineTool
            baseCommand: [serve]
            inputs: []
            outputs: []
          in: {}
          out: []
`), "gowe:Execution.gpu_placement is declared on step s of sub-workflow inner"},
		{"workflow level", `cwlVersion: v1.2
class: Workflow
hints:
  gowe:Execution:
    gpu_placement: spread
inputs: []
outputs: []
steps: {}
`, "gowe:Execution.gpu_placement is declared on the workflow"},
		{"tool no step runs", `cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    inputs: []
    outputs: []
    steps: {}
  - id: srv
    class: CommandLineTool
    baseCommand: [serve]
    inputs: []
    outputs: []
    hints:
      gowe:Execution:
        gpu_placement: spread
`, "gowe:Execution.gpu_placement is declared on tool srv, which no step of the top-level workflow runs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := testParser()
			graph, err := p.ParseGraph([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ParseGraph: %v", err)
			}
			_, err = p.ToModel(graph, "w")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
			}
			if !errors.Is(err, ErrInvalidExecutionHint) {
				t.Errorf("err %v does not wrap ErrInvalidExecutionHint", err)
			}
		})
	}
}
