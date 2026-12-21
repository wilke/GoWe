package parser

import (
	"errors"
	"strings"
	"testing"
)

func labelsHint(indent, lines string) string {
	return indent + "gowe:Execution:\n" + indent + "  " + strings.ReplaceAll(lines, "\n", "\n"+indent+"  ") + "\n"
}

func TestLabels_Parsed(t *testing.T) {
	const tool, step = "      ", "          "
	tests := []struct {
		name                string
		toolHints, stepHint string
		want                string
	}{
		{"tool labels, sorted", labelsHint(tool, "labels: [zone=x, role=loader]"), "", "role=loader,zone=x"},
		{"step labels", "", labelsHint(step, "labels: [role=loader]"), "role=loader"},
		{"step replaces the tool's", labelsHint(tool, "labels: [role=a, zone=x]"), labelsHint(step, "labels: [role=b]"), "role=b"},
		{"step without labels keeps the tool's", labelsHint(tool, "labels: [role=a]"), labelsHint(step, "worker_group: g"), "role=a"},
		{"with worker executor", labelsHint(tool, "labels: [role=a]\nexecutor: worker"), "", "role=a"},
		{"with container executor", labelsHint(tool, "labels: [role=a]\nexecutor: container"), "", "role=a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, err := modelStepHints(t, graphDoc(tt.toolHints, "", tt.stepHint, ""))
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if h != nil {
				got = h.Labels
			}
			if got != tt.want {
				t.Errorf("Labels = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLabels_Refused(t *testing.T) {
	const tool, step = "      ", "          "
	exprStepDoc := `cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    inputs: []
    outputs: []
    steps:
      s1:
        run: "#e"
        in: []
        out: [out]
        hints:
          gowe:Execution:
            labels: [role=a]
  - id: e
    class: ExpressionTool
    requirements:
      InlineJavascriptRequirement: {}
    inputs: []
    outputs:
      out: string
    expression: "$({out: 'x'})"
`
	exprToolDoc := strings.Replace(exprStepDoc, `        hints:
          gowe:Execution:
            labels: [role=a]
`, "", 1)
	exprToolDoc = strings.Replace(exprToolDoc, `    expression:`, `    hints:
      gowe:Execution:
        labels: [role=a]
    expression:`, 1)
	subStepDoc := `cwlVersion: v1.2
class: Workflow
inputs: []
outputs: []
steps:
  b:
    run:
      class: Workflow
      id: inner
      inputs: []
      outputs: []
      steps:
        s:
          run:
            class: CommandLineTool
            id: x
            baseCommand: [echo]
            inputs: []
            outputs: []
          in: []
          out: []
    hints:
      gowe:Execution:
        labels: [role=a]
    in: []
    out: []
`
	nestedWorkflowDoc := strings.Replace(subStepDoc, `      id: inner
      inputs: []`, `      id: inner
      hints:
        gowe:Execution:
          labels: [role=a]
      inputs: []`, 1)
	nestedWorkflowDoc = strings.Replace(nestedWorkflowDoc, `    hints:
      gowe:Execution:
        labels: [role=a]
    in: []
    out: []
`, `    in: []
    out: []
`, 1)
	nestedBadTool := strings.Replace(subStepDoc, `            baseCommand: [echo]`, `            baseCommand: [echo]
            hints:
              gowe:Execution:
                labels: [Bad]`, 1)
	nestedBadTool = strings.Replace(nestedBadTool, `    hints:
      gowe:Execution:
        labels: [role=a]
    in: []
    out: []
`, `    in: []
    out: []
`, 1)
	tests := []struct {
		name    string
		doc     string
		wantErr string
	}{
		{"empty list on the tool", graphDoc(labelsHint(tool, "labels: []"), "", "", ""), "at least one label"},
		{"empty list on the step", graphDoc(labelsHint(tool, "labels: [role=a]"), "", labelsHint(step, "labels: []"), ""), "at least one label"},
		{"not a list", graphDoc(labelsHint(tool, "labels: role=a"), "", "", ""), "must be a list"},
		{"not strings", graphDoc(labelsHint(tool, "labels: [1, 2]"), "", "", ""), "must be a list"},
		{"bad grammar", graphDoc(labelsHint(tool, "labels: [Role=A]"), "", "", ""), "key must match"},
		{"reserved host", graphDoc(labelsHint(tool, "labels: [host=a]"), "", "", ""), "reserved"},
		{"reserved gowe", graphDoc(labelsHint(tool, "labels: [gowe.q=a]"), "", "", ""), "reserved"},
		{"duplicate key", graphDoc(labelsHint(tool, "labels: [role=a, role=b]"), "", "", ""), "more than once"},
		{"too many", graphDoc(labelsHint(tool, "labels: [a=1, b=1, c=1, d=1, e=1, f=1, g=1]"), "", "", ""), "at most 6"},
		{"bad step labels", graphDoc("", "", labelsHint(step, "labels: [x]"), ""), "key=value"},
		{"local executor on the tool", graphDoc(labelsHint(tool, "labels: [role=a]\nexecutor: local"), "", "", ""), "needs the worker executor"},
		{"step local executor, tool labels", graphDoc(labelsHint(tool, "labels: [role=a]"), "", labelsHint(step, "executor: bvbrc"), ""), "needs the worker executor"},
		{"workflow", `cwlVersion: v1.2
class: Workflow
hints:
  gowe:Execution:
    labels: [role=a]
inputs: []
outputs: []
steps: {}
`, "is declared on workflow"},
		{"ExpressionTool step", exprStepDoc, "runs an ExpressionTool"},
		{"ExpressionTool", exprToolDoc, "is declared on ExpressionTool"},
		{"sub-workflow step", subStepDoc, "runs a sub-workflow"},
		{"nested workflow", nestedWorkflowDoc, "is declared on workflow"},
		{"nested tool, bad labels", nestedBadTool, "tool x"},
		{"service tool", serviceGraphDoc(`      gowe:Service:
        port_input: port
      gowe:Execution:
        labels: [role=a]
`, "", "", ""), "takes no labels"},
		{"service step", serviceGraphDoc(`      gowe:Service:
        port_input: port
`, "", labelsHint(step, "labels: [role=a]"), ""), "takes no labels"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := modelStepHints(t, tt.doc)
			if err == nil {
				t.Fatal("ToModel succeeded, want an error")
			}
			if !errors.Is(err, ErrInvalidExecutionHint) {
				t.Errorf("error %v does not wrap ErrInvalidExecutionHint", err)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestRegisteredStepLabels(t *testing.T) {
	const tool, step = "      ", "          "
	tests := []struct {
		name                string
		toolHints, stepHint string
		want                string
		has                 bool
		wantErr             bool
	}{
		{"none", "", "", "", false, false},
		{"empty step list", labelsHint(tool, "labels: [role=a]"), labelsHint(step, "labels: []"), "", true, true},
		{"tool", labelsHint(tool, "labels: [zone=x, role=a]"), "", "role=a,zone=x", true, false},
		{"step wins", labelsHint(tool, "labels: [role=a]"), labelsHint(step, "labels: [role=b]"), "role=b", true, false},
		{"step without the key", labelsHint(tool, "labels: [role=a]"), labelsHint(step, "worker_group: g"), "role=a", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			graph, err := testParser().ParseGraph([]byte(graphDoc(tt.toolHints, "", tt.stepHint, "")))
			if err != nil {
				t.Fatal(err)
			}
			got, has, err := RegisteredStepLabels(graph, "s1", "t")
			if (err != nil) != tt.wantErr || got != tt.want || has != tt.has {
				t.Errorf("RegisteredStepLabels = %q, %v, %v; want %q, %v", got, has, err, tt.want, tt.has)
			}
		})
	}
}
