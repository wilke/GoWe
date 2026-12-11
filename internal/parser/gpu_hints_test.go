package parser

import (
	"errors"
	"strings"
	"testing"
)

// gpuOf returns the merged step hints' (RequiresGPU, GPUs), (false, 0) for nil.
func gpuOf(t *testing.T, doc string) (bool, int, error) {
	t.Helper()
	h, err := modelStepHints(t, doc)
	if err != nil || h == nil {
		return false, 0, err
	}
	return h.RequiresGPU, h.GPUs, nil
}

func TestParser_GPUCount(t *testing.T) {
	tests := []struct {
		name      string
		toolHints string
		toolReqs  string
		stepHints string
		stepR     string
		want      int
	}{
		{name: "gpu true only, no DockerRequirement", toolHints: `      "gowe:Execution":
        gpu: true
`, want: 1},
		{name: "gpu_count", toolHints: `      "gowe:Execution":
        gpu_count: 3
`, want: 3},
		{name: "gpu_count wins over gpu", toolHints: `      "gowe:Execution":
        gpu: true
        gpu_count: 2
`, want: 2},
		{name: "gpu false", toolHints: `      "gowe:Execution":
        gpu: false
        worker_group: g
`, want: 0},
		{name: "CUDARequirement in hints defaults to 1", toolHints: `      "cwltool:CUDARequirement": {}
`, want: 1},
		{name: "CUDARequirement null body defaults to 1", toolHints: `      "cwltool:CUDARequirement":
`, want: 1},
		{name: "CUDARequirement in requirements with cudaDeviceCountMin", toolReqs: `      "cwltool:CUDARequirement":
        cudaDeviceCountMin: 2
`, want: 2},
		{name: "CUDARequirement list form", toolReqs: `      - class: "cwltool:CUDARequirement"
        cudaDeviceCountMin: 2
`, want: 2},
		{name: "CUDARequirement full URI", toolReqs: `      "http://commonwl.org/cwltool#CUDARequirement":
        cudaDeviceCountMin: 2
`, want: 2},
		{name: "CUDARequirement ignored fields accepted", toolReqs: `      "cwltool:CUDARequirement":
        cudaVersionMin: "11.4"
        cudaComputeCapability: ["7.0", "8.0"]
        cudaDeviceCountMin: 2
        cudaDeviceCountMax: 4
`, want: 2},
		{name: "requirements win over hints", toolHints: `      "cwltool:CUDARequirement":
        cudaDeviceCountMin: 4
`, toolReqs: `      "cwltool:CUDARequirement":
        cudaDeviceCountMin: 2
`, want: 2},
		{name: "unmapped prefix is not CUDARequirement", toolHints: `      "foo:CUDARequirement":
        cudaDeviceCountMin: 2
`, want: 0},
		{name: "gowe and CUDA: CUDA larger", toolHints: `      "gowe:Execution":
        gpu_count: 2
      "cwltool:CUDARequirement":
        cudaDeviceCountMin: 3
`, want: 3},
		{name: "gowe and CUDA: gowe larger", toolHints: `      "gowe:Execution":
        gpu_count: 4
`, toolReqs: `      "cwltool:CUDARequirement": {}
`, want: 4},
		{name: "step requirement raises the tool count", toolHints: `      "gowe:Execution":
        gpu_count: 1
`, stepR: `          "cwltool:CUDARequirement":
            cudaDeviceCountMin: 2
`, want: 2},
		{name: "step gpu: true does not lower the tool count", toolReqs: `      "cwltool:CUDARequirement":
        cudaDeviceCountMin: 4
`, stepHints: `          "gowe:Execution":
            gpu: true
`, want: 4},
		{name: "step without GPU keeps the tool count", toolHints: `      "gowe:Execution":
        gpu_count: 2
`, stepHints: `          "gowe:Execution":
            worker_group: g
`, want: 2},
		{name: "step-only CUDARequirement", stepHints: `          "cwltool:CUDARequirement": {}
`, want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, n, err := gpuOf(t, graphDoc(tt.toolHints, tt.toolReqs, tt.stepHints, tt.stepR))
			if err != nil {
				t.Fatal(err)
			}
			if n != tt.want || req != (tt.want > 0) {
				t.Errorf("RequiresGPU=%v GPUs=%d, want %v/%d", req, n, tt.want > 0, tt.want)
			}
		})
	}
}

// gpuMemTool is tool hints holding gowe:Execution with the given body lines
// and a gowe:Service on the port input.
func gpuMemTool(execLines ...string) string {
	var b strings.Builder
	b.WriteString("      gowe:Execution:\n")
	for _, l := range execLines {
		b.WriteString("        " + l + "\n")
	}
	b.WriteString(svcBody("port_input: port"))
	return b.String()
}

func TestGPUMemory_Parsed(t *testing.T) {
	tests := []struct {
		name string
		line string
		want int64
	}{
		{"GiB string", "gpu_memory: 24GiB", 24576},
		{"quoted GiB with a space", `gpu_memory: "24 GiB"`, 24576},
		{"MiB string", "gpu_memory: 512MiB", 512},
		{"integer MiB", "gpu_memory: 24576", 24576},
		{"quoted integer", `gpu_memory: "24576"`, 24576},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, err := modelStepHints(t, serviceGraphDoc(gpuMemTool(tt.line), "", "", ""))
			if err != nil {
				t.Fatal(err)
			}
			// gpu_count defaults to 1 and the step needs a GPU.
			if h == nil || h.GPUMemoryMB != tt.want || h.GPUs != 1 || !h.RequiresGPU || h.Service == nil {
				t.Fatalf("hints = %+v, want GPUMemoryMB %d, GPUs 1, RequiresGPU, a service", h, tt.want)
			}
		})
	}
}

func TestGPUMemory_WithGPUCount(t *testing.T) {
	tests := []struct {
		name      string
		toolHints string
		toolReqs  string
		wantGPUs  int
	}{
		{"gpu_count 2", gpuMemTool("gpu_memory: 24GiB", "gpu_count: 2"), "", 2},
		{"gpu true", gpuMemTool("gpu_memory: 24GiB", "gpu: true"), "", 1},
		{"CUDARequirement larger", gpuMemTool("gpu_memory: 24GiB"),
			"      \"cwltool:CUDARequirement\":\n        cudaDeviceCountMin: 3\n", 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, err := modelStepHints(t, serviceGraphDoc(tt.toolHints, tt.toolReqs, "", ""))
			if err != nil {
				t.Fatal(err)
			}
			if h == nil || h.GPUMemoryMB != 24576 || h.GPUs != tt.wantGPUs {
				t.Fatalf("hints = %+v, want GPUMemoryMB 24576, GPUs %d", h, tt.wantGPUs)
			}
		})
	}
}

// gpu_memory only on a gowe:Service CommandLineTool run by a top-level step.
func TestGPUMemory_RefusedWithoutService(t *testing.T) {
	const gm = "      gowe:Execution:\n        gpu_memory: 24GiB\n"
	// A tool of a sub-workflow with gpu_memory and no service (the service
	// rule would answer first otherwise).
	subTool := strings.Replace(nestedSvcTool("x"), "              gowe:Service:\n                port_input: port\n",
		"              gowe:Execution:\n                gpu_memory: 24GiB\n", 1)
	tests := []struct {
		name    string
		doc     string
		wantErr string
	}{
		{"plain tool", graphDoc(gm, "", "", ""), "gowe:Execution.gpu_memory is only valid on a gowe:Service tool"},
		{"plain tool, step hint", graphDoc("", "", "          gowe:Execution:\n            gpu_memory: 24GiB\n", ""),
			"gowe:Execution.gpu_memory is only valid on a gowe:Service tool"},
		{"tool in a sub-workflow", nestedServiceDoc("other", subTool), "tool x of sub-workflow inner"},
		{"workflow level", `cwlVersion: v1.2
class: Workflow
hints:
  gowe:Execution:
    gpu_memory: 24GiB
inputs: []
outputs: []
steps: {}
`, "is declared on the workflow"},
		{"ExpressionTool", `cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    inputs: []
    outputs: []
    steps: {}
  - id: et
    class: ExpressionTool
    inputs: []
    outputs: []
    expression: "$({})"
    hints:
      gowe:Execution:
        gpu_memory: 24GiB
`, "ExpressionTool et"},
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
        gpu_memory: 24GiB
`, "tool srv, which no step of the top-level workflow runs"},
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

// subWFDoc is a bare workflow whose top-level step b runs the inline
// sub-workflow inner; innerExtra is YAML (indented 6) added to the
// sub-workflow itself and innerSteps (indented 8) are its steps.
func subWFDoc(innerExtra, innerSteps string) string {
	if innerSteps == "" {
		innerSteps = " {}\n"
	} else {
		innerSteps = "\n" + innerSteps
	}
	return `cwlVersion: v1.2
class: Workflow
inputs: []
outputs: []
steps:
  b:
    run:
      class: Workflow
      id: inner
` + innerExtra + `      inputs: []
      outputs: []
      steps:` + innerSteps + `    in: {}
    out: []
`
}

// gm returns gowe:Execution with gpu_memory under the key (hints or
// requirements), indented by n spaces.
func gm(key string, n int) string {
	pad := strings.Repeat(" ", n)
	return pad + key + ":\n" + pad + "  gowe:Execution:\n" + pad + "    gpu_memory: 24GiB\n"
}

func TestGPUMemory_PlacementEveryBranch(t *testing.T) {
	cltStep := func(id, stepExtra, toolExtra string) string {
		return "        " + id + ":\n" + stepExtra + `          run:
            class: CommandLineTool
            baseCommand: [serve]
            inputs: []
            outputs: []
` + toolExtra + `          in: {}
          out: []
`
	}
	etStep := func(toolExtra string) string {
		return `        e:
          run:
            class: ExpressionTool
            inputs: []
            outputs: []
            expression: "$({})"
` + toolExtra + `          in: {}
          out: []
`
	}
	depth2 := func(leafTool string) string {
		return `        mid:
          run:
            class: Workflow
            id: leaf
            inputs: []
            outputs: []
            steps:
              t:
                run:
                  class: CommandLineTool
                  baseCommand: [serve]
                  inputs: []
                  outputs: []
` + leafTool + `                in: {}
                out: []
          in: {}
          out: []
`
	}
	tests := []struct {
		name string
		doc  string
		want string
	}{
		{"sub-workflow hints", subWFDoc(gm("hints", 6), ""), "sub-workflow inner"},
		{"sub-workflow requirements", subWFDoc(gm("requirements", 6), ""), "sub-workflow inner"},
		{"sub-workflow step hints", subWFDoc("", cltStep("s", gm("hints", 10), "")), "step s of sub-workflow inner"},
		{"sub-workflow step requirements", subWFDoc("", cltStep("s", gm("requirements", 10), "")), "step s of sub-workflow inner"},
		{"sub-workflow tool hints", subWFDoc("", cltStep("s", "", gm("hints", 12))), "of sub-workflow inner"},
		{"sub-workflow tool requirements", subWFDoc("", cltStep("s", "", gm("requirements", 12))), "of sub-workflow inner"},
		{"sub-workflow ExpressionTool hints", subWFDoc("", etStep(gm("hints", 12))), "ExpressionTool"},
		{"sub-workflow ExpressionTool requirements", subWFDoc("", etStep(gm("requirements", 12))), "ExpressionTool"},
		{"depth 2 hints", subWFDoc("", depth2(gm("hints", 18))), "of sub-workflow leaf"},
		{"depth 2 requirements", subWFDoc("", depth2(gm("requirements", 18))), "of sub-workflow leaf"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := testParser()
			graph, err := p.ParseGraph([]byte(tt.doc))
			if err != nil {
				t.Fatalf("ParseGraph: %v", err)
			}
			_, err = p.ToModel(graph, "w")
			if err == nil || !strings.Contains(err.Error(), tt.want) || !errors.Is(err, ErrInvalidExecutionHint) {
				t.Fatalf("err = %v, want one containing %q wrapping ErrInvalidExecutionHint", err, tt.want)
			}
		})
	}
}

// Fraction input on the tool with gpu_memory on the step, and the reverse.
func TestGPUMemory_FractionAcrossToolAndStep(t *testing.T) {
	addFrac := func(doc string) string {
		return strings.Replace(doc, "    inputs:\n      port: int\n      name: string\n    outputs:\n      out:",
			"    inputs:\n      port: int\n      name: string\n      frac: float\n    outputs:\n      out:", 1)
	}
	stepExec := "          gowe:Execution:\n            gpu_memory: 24GiB\n"
	stepSvc := "          gowe:Service:\n            port_input: port\n            gpu_memory_fraction_input: frac\n"
	toolSvc := svcBody("port_input: port", "gpu_memory_fraction_input: frac")
	toolExec := "      gowe:Execution:\n        gpu_memory: 24GiB\n"
	tests := []struct {
		name string
		doc  string
	}{
		{"fraction on the tool, gpu_memory on the step", serviceGraphDoc(toolSvc, "", stepExec, "")},
		{"gpu_memory on the tool, service with fraction on the step", serviceGraphDoc(toolExec+svcBody("port_input: port"), "", stepSvc, "")},
		{"gpu_memory on the tool, service only on the step", serviceGraphDoc(toolExec, "", stepSvc, "")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, err := modelStepHints(t, addFrac(tt.doc))
			if err != nil {
				t.Fatal(err)
			}
			if h == nil || h.GPUMemoryMB != 24576 || h.Service == nil || h.Service.GPUMemoryFractionInput != "frac" {
				t.Fatalf("hints = %+v, want 24576 MiB and the fraction input", h)
			}
		})
	}
}

func TestGPUMemory_BadValues(t *testing.T) {
	tests := []struct {
		name string
		line string
	}{
		{"zero", "gpu_memory: 0"},
		{"negative", "gpu_memory: -1"},
		{"decimal", "gpu_memory: 1.5GiB"},
		{"GB", "gpu_memory: 24GB"},
		{"lower case unit", "gpu_memory: 24gib"},
		{"empty", `gpu_memory: ""`},
		{"above maximum", "gpu_memory: 2000GiB"},
		{"bad gpu_count", "gpu_count: 0"},
		{"string gpu_count", `gpu_count: "two"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := testParser()
			graph, err := p.ParseGraph([]byte(serviceGraphDoc(gpuMemTool(tt.line), "", "", "")))
			if err != nil {
				t.Fatalf("ParseGraph: %v", err)
			}
			_, err = p.ToModel(graph, "w")
			if err == nil || !errors.Is(err, ErrInvalidExecutionHint) {
				t.Fatalf("err = %v, want one wrapping ErrInvalidExecutionHint", err)
			}
		})
	}
}

func TestParser_GPUCountErrors(t *testing.T) {
	tests := []struct {
		name      string
		toolHints string
		toolReqs  string
		stepR     string
		wantErr   string
	}{
		{name: "expression", toolReqs: `      "cwltool:CUDARequirement":
        cudaDeviceCountMin: $(inputs.n)
`, wantErr: "cudaDeviceCountMin must be an integer >= 1"},
		{name: "zero", toolHints: `      "cwltool:CUDARequirement":
        cudaDeviceCountMin: 0
`, wantErr: "cudaDeviceCountMin must be an integer >= 1"},
		{name: "fraction", toolHints: `      "cwltool:CUDARequirement":
        cudaDeviceCountMin: 1.5
`, wantErr: "cudaDeviceCountMin must be an integer >= 1"},
		{name: "not a mapping", toolHints: `      "cwltool:CUDARequirement": 2
`, wantErr: "must be a mapping"},
		{name: "gpu_count zero", toolHints: `      "gowe:Execution":
        gpu_count: 0
`, wantErr: "gpu_count must be an integer >= 1"},
		{name: "gpu_count string", toolHints: `      "gowe:Execution":
        gpu_count: "2"
`, wantErr: "gpu_count must be an integer >= 1"},
		{name: "invalid step requirement", stepR: `          "cwltool:CUDARequirement":
            cudaDeviceCountMin: -1
`, wantErr: "cudaDeviceCountMin must be an integer >= 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := modelStepHints(t, graphDoc(tt.toolHints, tt.toolReqs, "", tt.stepR))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

// A prefix that the document's $namespaces maps to the cwltool namespace
// spells CUDARequirement too.
func TestParser_GPUCountCustomPrefix(t *testing.T) {
	doc := "$namespaces:\n  cu: http://commonwl.org/cwltool#\n" + graphDoc(`      "cu:CUDARequirement":
        cudaDeviceCountMin: 2
`, "", "", "")
	req, n, err := gpuOf(t, doc)
	if err != nil {
		t.Fatal(err)
	}
	if !req || n != 2 {
		t.Errorf("RequiresGPU=%v GPUs=%d, want true/2", req, n)
	}
}

// A bare tool whose only hint is gpu: true keeps it.
func TestParser_BareToolGPUOnlyHint(t *testing.T) {
	doc := `cwlVersion: v1.2
class: CommandLineTool
baseCommand: nvidia-smi
inputs: []
outputs: []
hints:
  "gowe:Execution":
    gpu: true
`
	p := testParser()
	graph, err := p.ParseGraph([]byte(doc))
	if err != nil {
		t.Fatalf("ParseGraph: %v", err)
	}
	mw, err := p.ToModel(graph, "w")
	if err != nil {
		t.Fatal(err)
	}
	h := mw.Steps[0].Hints
	if h == nil || !h.RequiresGPU || h.GPUs != 1 {
		t.Fatalf("step hints = %+v, want RequiresGPU and GPUs 1", h)
	}
}

func TestExtractStepHints_GPUOnly(t *testing.T) {
	h, err := extractStepHints(map[string]any{"gowe:Execution": map[string]any{"gpu": true}}, nil)
	if err != nil || h == nil {
		t.Fatalf("extractStepHints = (%v, %v), want hints", h, err)
	}
	if !h.RequiresGPU || h.GPUs != 1 {
		t.Errorf("hints = %+v, want RequiresGPU and GPUs 1", h)
	}
}

func TestPositiveIntValue(t *testing.T) {
	tests := []struct {
		in      any
		want    int
		wantErr bool
	}{
		{2, 2, false},
		{int64(3), 3, false},
		{uint64(4), 4, false},
		{float64(2), 2, false}, // JSON-decoded
		{2.5, 0, true},
		{0, 0, true},
		{-1, 0, true},
		{"2", 0, true},
		{"$(inputs.n)", 0, true},
		{true, 0, true},
		{nil, 0, true},
	}
	for _, tt := range tests {
		got, err := positiveIntValue(tt.in)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("positiveIntValue(%#v) = (%d, %v), want (%d, err=%v)", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestCwltoolClassKeys(t *testing.T) {
	got := cwltoolClassKeys(map[string]string{
		"z":       cwltoolNamespaceURI,
		"a":       cwltoolNamespaceURI,
		"cwltool": cwltoolNamespaceURI,
		"other":   "http://example.org#",
	}, "CUDARequirement")
	want := "cwltool:CUDARequirement,http://commonwl.org/cwltool#CUDARequirement,a:CUDARequirement,z:CUDARequirement"
	if strings.Join(got, ",") != want {
		t.Errorf("keys = %v, want %s", got, want)
	}
}
