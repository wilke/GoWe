package worker

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/me/gowe/internal/cwltool"
	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/pkg/model"
)

// renameExpr is the secondaryFiles expression of the conformance tool
// secondaryfiles/rename-inputs.cwl: it reads another input.
const renameExpr = `${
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
`

const renameToolYAML = `
class: CommandLineTool
cwlVersion: v1.2
inputs:
  inputWithSecondary:
    type: File
    secondaryFiles:
      - PATTERN
  accessory:
    type: File
arguments:
- "ls"
- $(inputs.inputWithSecondary.dirname)
- valueFrom: "|"
  shellQuote: false
- "grep"
- "secondary"
outputs:
  output_file:
    type: stdout
stdout: result
requirements:
  InlineJavascriptRequirement: {}
  ShellCommandRequirement: {}
`

// Listed patterns are evaluated with the job as inputs, as the tool's own
// secondaryFiles processing does: the rename-inputs case runs on the worker
// (also when the server left its patterns to it), and an expression that
// cannot be evaluated adds nothing and fails nothing.
func TestRenameInputs_Worker(t *testing.T) {
	dir := t.TempDir()
	primary := filepath.Join(dir, "secondary_file_test.txt")
	accessory := filepath.Join(dir, "secondary_file_test.txt.accessory")
	for _, p := range []string{primary, accessory} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	file := func(p string) map[string]any {
		return map[string]any{"class": "File", "location": "file://" + p, "path": p, "basename": filepath.Base(p)}
	}

	t.Run("expression reading another input", func(t *testing.T) {
		var doc map[string]any
		indented := "|\n" + indent(renameExpr, "          ")
		if err := yaml.Unmarshal([]byte(strings.Replace(renameToolYAML, "PATTERN", indented, 1)), &doc); err != nil {
			t.Fatal(err)
		}
		w := quietWorker(t)
		w.parser = parser.New(slog.Default())
		taskDir := filepath.Join(w.workDir, "task_1")
		task := &model.Task{
			ID: "task_1", StepInstanceID: "si_1", Tool: doc,
			Job: map[string]any{"inputWithSecondary": file(primary), "accessory": file(accessory)},
			RuntimeHints: &model.RuntimeHints{SecondaryFilesInputs: []model.SecondaryFilesInput{{
				Input: "inputWithSecondary", Patterns: []model.SecondaryFilePattern{{Pattern: renameExpr}}}}},
		}
		cj, err := w.prepareCWLJob(context.Background(), task, taskDir, GPUConfig{})
		if err != nil {
			t.Fatal(err)
		}
		if got := sfBasenames(t, cj.job["inputWithSecondary"]); strings.Join(got, ",") != "secondary_file_test.accessory" {
			t.Errorf("secondaryFiles = %v, want the renamed accessory", got)
		}
		cj.cfg.NoContainer = true
		if _, err := cwltool.ExecuteTool(context.Background(), cj.cfg, cj.tool, cj.job, taskDir); err != nil {
			t.Fatalf("tool: %v", err)
		}
	})

	t.Run("expression that cannot be evaluated: skipped, not failed", func(t *testing.T) {
		job := map[string]any{"f": file(primary)}
		err := resolveJobSecondaryFiles(job, []model.SecondaryFilesInput{{Input: "f", Patterns: []model.SecondaryFilePattern{
			{Pattern: "$(inputs.missing.location)", Required: true},
			{Pattern: renameExpr},
		}}}, "")
		if err != nil {
			t.Errorf("err = %v, want none", err)
		}
		if got := sfBasenames(t, job["f"]); len(got) != 0 {
			t.Errorf("secondaryFiles = %v, want none", got)
		}
	})

	t.Run("plain required pattern missing still fails", func(t *testing.T) {
		job := map[string]any{"f": file(primary)}
		err := resolveJobSecondaryFiles(job, []model.SecondaryFilesInput{{Input: "f", Patterns: []model.SecondaryFilePattern{
			{Pattern: ".bai"}, {Pattern: ".csi", Required: false}, {Pattern: ".tbi", Required: "$(true)"},
		}}}, "")
		if err == nil || !strings.Contains(err.Error(), ".bai") || strings.Contains(err.Error(), ".csi") || strings.Contains(err.Error(), ".tbi") {
			t.Errorf("err = %v, want only the required plain .bai pattern", err)
		}
	})
}

func indent(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n") + "\n"
}
