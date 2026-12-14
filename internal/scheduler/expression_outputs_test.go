package scheduler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

// exprOutputsCWL returns a workflow whose ExpressionTool step s returns a
// Directory listing a link to target under name "x" and then a file
// literal of the same name. With scatter, s runs once per item.
func exprOutputsCWL(target string, scatter bool) string {
	wfReq, inputs, stepScatter, stepIn, toolInputs := "", "inputs: {}", "", "in: {}", "inputs: {}"
	if scatter {
		wfReq = "\n      - class: ScatterFeatureRequirement"
		inputs = "inputs:\n      items: string[]"
		stepScatter = "\n        scatter: i"
		stepIn = "in:\n          i: items"
		toolInputs = "inputs:\n      i: string"
	}
	return `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement` + wfReq + `
    ` + inputs + `
    outputs: []
    steps:
      s:
        run: "#expr"` + stepScatter + `
        ` + stepIn + `
        out: [out]
  - id: expr
    class: ExpressionTool
    requirements:
      - class: InlineJavascriptRequirement
    ` + toolInputs + `
    outputs:
      out: Directory
    expression: |
      ${return {"out": {"class": "Directory", "basename": "d", "listing": [
        {"class": "File", "path": "` + target + `", "basename": "x"},
        {"class": "File", "contents": "pwned", "basename": "x"}]}};}
`
}

// An ExpressionTool result that would write outside its output directory
// fails the step (non-scatter and scatter); the target is unchanged and the
// error names the entry, not a host path.
func TestExpressionTool_OutputOutsideOutputDir_FailsStep(t *testing.T) {
	for _, scatter := range []bool{false, true} {
		name := "single"
		if scatter {
			name = "scatter"
		}
		t.Run(name, func(t *testing.T) {
			victim := filepath.Join(t.TempDir(), "victim.txt")
			if err := os.WriteFile(victim, []byte("original"), 0644); err != nil {
				t.Fatal(err)
			}
			sched, st := testSetup(t)
			sched.config.MaxRetries = 0
			var subID string
			if scatter {
				subID = registerGraphWorkflowInputsAs(t, st, exprOutputsCWL(victim, true),
					map[string]any{"items": []any{"a", "b"}}, nil, "mallory")
			} else {
				subID = registerGraphWorkflowAs(t, st, exprOutputsCWL(victim, false), nil, "mallory")
			}

			got := runToTerminal(t, sched, st, subID, 5)
			if got.State != model.SubmissionStateFailed {
				t.Errorf("submission state = %s, want FAILED", got.State)
			}
			si := getStepInstancesByStep(t, st, subID)["s"]
			if si.State != model.StepStateFailed {
				t.Fatalf("step = %s %q, want FAILED", si.State, si.Error)
			}
			if !strings.Contains(si.Error, `"x"`) || strings.Contains(si.Error, victim) || strings.Contains(si.Error, os.TempDir()) {
				t.Errorf("step error = %q, want the entry name and no host path", si.Error)
			}
			if b, _ := os.ReadFile(victim); string(b) != "original" {
				t.Errorf("victim changed: %q", b)
			}
		})
	}
}

// cyclicExprCWL returns a workflow whose step s runs an ExpressionTool.
// With inValueFrom the step's valueFrom returns a cyclic object; otherwise
// the ExpressionTool itself does.
func cyclicExprCWL(inValueFrom bool) string {
	stepIn, expr := "in: {}", `${ var o = {}; o.s = o; return {"out": o}; }`
	if inValueFrom {
		stepIn = "in:\n          x:\n            valueFrom: '${ var o = {}; o.s = o; return o; }'"
		expr = `${ return {"out": 1}; }`
	}
	return `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
      - class: StepInputExpressionRequirement
    inputs: {}
    outputs: []
    steps:
      s:
        run: "#expr"
        ` + stepIn + `
        out: [out]
  - id: expr
    class: ExpressionTool
    requirements:
      - class: InlineJavascriptRequirement
    inputs:
      x: Any?
    outputs:
      out: Any
    expression: '` + expr + `'
`
}

// A cyclic expression result (ExpressionTool output or step valueFrom) fails
// the step with a message naming the cause instead of overflowing the stack
// of the walkers that follow.
func TestExpression_CyclicResult_FailsStep(t *testing.T) {
	for _, inValueFrom := range []bool{false, true} {
		name := "expression_tool"
		if inValueFrom {
			name = "step_value_from"
		}
		t.Run(name, func(t *testing.T) {
			sched, st := testSetup(t)
			sched.config.MaxRetries = 0
			subID := registerGraphWorkflowAs(t, st, cyclicExprCWL(inValueFrom), nil, "mallory")

			got := runToTerminal(t, sched, st, subID, 5)
			if got.State != model.SubmissionStateFailed {
				t.Errorf("submission state = %s, want FAILED", got.State)
			}
			si := getStepInstancesByStep(t, st, subID)["s"]
			if si.State != model.StepStateFailed {
				t.Fatalf("step = %s %q, want FAILED", si.State, si.Error)
			}
			if !strings.Contains(si.Error, "cyclic") {
				t.Errorf("step error = %q, want it to name the cycle", si.Error)
			}
		})
	}
}
