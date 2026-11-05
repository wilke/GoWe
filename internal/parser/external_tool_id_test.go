package parser

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

// A step's `run: tools/x.cwl` must resolve even when x.cwl declares its own `id` (different from the file name).
func TestExternalToolWithOwnIDResolves(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "tools"), 0o755); err != nil {
		t.Fatal(err)
	}
	tool := `cwlVersion: v1.2
class: CommandLineTool
id: some_other_name
baseCommand: [echo]
inputs:
  msg: {type: string, inputBinding: {position: 1}}
outputs:
  out: {type: stdout}
`
	if err := os.WriteFile(filepath.Join(dir, "tools", "echo_tool.cwl"), []byte(tool), 0o644); err != nil {
		t.Fatal(err)
	}
	wf := `cwlVersion: v1.2
class: Workflow
inputs:
  msg: string
outputs:
  out: {type: File, outputSource: say/out}
steps:
  say:
    run: tools/echo_tool.cwl
    in: {msg: msg}
    out: [out]
`
	graph, err := New(slog.Default()).ParseGraphWithBase([]byte(wf), dir)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, ok := graph.Tools["echo_tool"]; !ok {
		keys := make([]string, 0, len(graph.Tools))
		for k := range graph.Tools {
			keys = append(keys, k)
		}
		t.Fatalf("tool not keyed by file name; keys = %v", keys)
	}
	if err := NewValidator(slog.Default()).Validate(graph); err != nil {
		t.Fatalf("validate: %v %+v", err, err.Details)
	}
}
