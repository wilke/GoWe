package scheduler

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/me/gowe/pkg/model"
)

// refOutCWL: an ExpressionTool passing on a reference file as its output.
const refOutCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      p: string
    outputs:
      out:
        type: File
        outputSource: s/out
    steps:
      s:
        run: "#expr"
        in:
          p: p
        out: [out]
  - id: expr
    class: ExpressionTool
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      p: string
    outputs:
      out: File
    expression: "${return {'out': {'class': 'File', 'path': inputs.p}};}"
`

// The server does not hash reference data: an ExpressionTool output below
// a reference directory gets its size, not a checksum.
func TestReferenceDirs_OutputNotHashed(t *testing.T) {
	refRoot := t.TempDir()
	p := filepath.Join(refRoot, "genome.fa")
	if err := os.WriteFile(p, []byte(">x\nACGT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sched := lcSched(t)
	sched.SetReferenceDirs([]string{refRoot})
	subID := registerGraphWorkflowInputsAs(t, sched.store, refOutCWL, map[string]any{"p": p}, nil, "mallory")
	runToTerminal(t, sched, sched.store, subID, 5)
	si := getStepInstancesByStep(t, sched.store, subID)["s"]
	out, _ := si.Outputs["out"].(map[string]any)
	if si.State != model.StepStateCompleted || out == nil {
		t.Fatalf("step = %s %q outputs %v, want COMPLETED", si.State, si.Error, si.Outputs)
	}
	if out["size"] == nil || out["checksum"] != nil {
		t.Errorf("output = %v, want size and no checksum", out)
	}
}
