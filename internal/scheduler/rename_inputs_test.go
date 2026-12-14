package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/me/gowe/internal/bundle"
)

// renameInputsCWL is the conformance tool secondaryfiles/rename-inputs.cwl:
// a secondaryFiles expression reading another input.
const renameInputsCWL = `#!/usr/bin/env cwl-runner
id: InputSecondaryFileConformanceTest
class: CommandLineTool
cwlVersion: v1.2
inputs:
- id: inputWithSecondary
  type: File
  secondaryFiles:
    - |
      ${
        function resolveSecondary(base, secPattern) {
          if (secPattern[0] == '^') {
            var spl = base.split('.');
            var endIndex = spl.length > 1 ? spl.length - 1 : 1;
            return resolveSecondary(spl.slice(undefined, endIndex).join("."), secPattern.slice(1));
          }
          return base + secPattern;
        }
        return [{
            "class": "File",
            "location": inputs.accessory.location,
            "basename": resolveSecondary(self.basename, '^.accessory')
        }];
      }
- id: accessory
  type: File
arguments:
- "ls"
- $(inputs.inputWithSecondary.dirname)
- valueFrom: "|"
  shellQuote: false
- "grep"
- "secondary"
outputs:
- id: output_file
  type: stdout
stdout: result
requirements:
  InlineJavascriptRequirement: {}
  ShellCommandRequirement: {}
`

// The conformance case secondaryfiles/rename-inputs under a confined
// policy, both files below a root (as client uploads are): a pattern
// expression the server cannot evaluate is no reason to leave anything to
// the worker; nothing is listed.
func TestRenameInputs_ConfinedNotListed(t *testing.T) {
	dir := t.TempDir()
	toolPath := filepath.Join(dir, "rename-inputs.cwl")
	if err := os.WriteFile(toolPath, []byte(renameInputsCWL), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := bundle.Bundle(toolPath)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	up := filepath.Join(root, "upload_1")
	if err := os.Mkdir(up, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"secondary_file_test.txt", "secondary_file_test.txt.accessory"} {
		if err := os.WriteFile(filepath.Join(up, n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sched := lcSched(t, root)
	queueOnlyWorkerExecutor(sched, sched.store)
	subID := registerGraphWorkflowInputsAs(t, sched.store, string(res.Packed), map[string]any{
		"inputWithSecondary": lcFile(filepath.Join(up, "secondary_file_test.txt")),
		"accessory":          lcFile(filepath.Join(up, "secondary_file_test.txt.accessory")),
	}, nil, "mallory")
	if err := sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	tasks := hintsByStep(t, sched, subID)["run_tool"]
	if len(tasks) != 1 {
		si := getStepInstancesByStep(t, sched.store, subID)["run_tool"]
		t.Fatalf("tasks = %d (step %s %q), want 1", len(tasks), si.State, si.Error)
	}
	if h := tasks[0].RuntimeHints; h != nil && len(h.SecondaryFilesInputs) != 0 {
		t.Errorf("SecondaryFilesInputs = %+v, want none (the files are below a root)", h.SecondaryFilesInputs)
	}
}
