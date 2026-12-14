package bundle

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/parser"
)

// The CWL conformance documents schemadef-wf.cwl (test 61) and
// schemadef_types_with_import-wf.cwl (test 367): a workflow and the tool it
// runs both $import their SchemaDefRequirement types.
var importDocs = map[string]map[string]string{
	"schemadef-wf.cwl": {
		"schemadef-wf.cwl": `cwlVersion: v1.2
class: Workflow

requirements:
  - $import: schemadef-type.yml

inputs:
  hello: "schemadef-type.yml#HelloType"

outputs:
  output:
    type: File
    outputSource: step1/output

steps:
  step1:
    in:
      hello: hello
    out: [output]
    run: schemadef-tool.cwl
`,
		"schemadef-tool.cwl": `class: CommandLineTool
cwlVersion: v1.2

requirements:
  - $import: schemadef-type.yml

inputs:
    - id: hello
      type: "schemadef-type.yml#HelloType"
      inputBinding:
        valueFrom: $(self.a)/$(self.b)

outputs:
    - id: output
      type: File
      outputBinding:
        glob: output.txt

stdout: output.txt
baseCommand: echo
`,
		"schemadef-type.yml": `class: SchemaDefRequirement
types:
  - name: HelloType
    type: record
    fields:
      - name: a
        type: string
      - name: b
        type: string
`,
	},
	"schemadef_types_with_import-wf.cwl": {
		"schemadef_types_with_import-wf.cwl": `cwlVersion: v1.2
class: Workflow

requirements:
  - class: SchemaDefRequirement
    types:
      - $import: schemadef_types_with_import_readgroup.yml

inputs:
  readgroups_bam:
    type: "schemadef_types_with_import_readgroup.yml#readgroups_bam_file"

steps:
  step1:
    run: schemadef_types_with_import-tool.cwl
    in:
      message: readgroups_bam
    out: [out]

outputs:
  out:
    type: string
    outputSource: step1/out
`,
		"schemadef_types_with_import-tool.cwl": `class: CommandLineTool
cwlVersion: v1.2

requirements:
  - class: InlineJavascriptRequirement
  - class: SchemaDefRequirement
    types:
      - $import: schemadef_types_with_import_readgroup.yml

inputs:
    - id: message
      type: "schemadef_types_with_import_readgroup.yml#readgroups_bam_file"
      inputBinding:
        valueFrom: $(self.readgroup_meta_list[0]['DT'])

outputs:
    - id: out
      type: string
      outputBinding:
        glob: output.txt
        loadContents: true
        outputEval: $(self[0].contents)

stdout: output.txt
baseCommand: echo
`,
		"schemadef_types_with_import_readgroup.yml": `- name: readgroup_meta
  type: record
  fields:
    - name: CN
      type: string
    - name: DT
      type: string

- name: readgroups_bam_file
  type: record
  fields:
    - name: bam
      type: File
    - name: readgroup_meta_list
      type:
        type: array
        items: readgroup_meta
`,
	},
}

// The bundle of a workflow whose tools $import files is self-contained:
// the server's parser (no local files) accepts it, and it reads the
// workflow and its tools as the local-files parser reads the original.
func TestBundle_ResolvesToolImports(t *testing.T) {
	for main, files := range importDocs {
		t.Run(main, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			res, err := Bundle(filepath.Join(dir, main))
			if err != nil {
				t.Fatal(err)
			}
			got, err := parser.New(slog.Default()).ParseGraph(res.Packed)
			if err != nil {
				t.Fatalf("server parser refuses the bundle: %v\n%s", err, res.Packed)
			}
			data, err := os.ReadFile(filepath.Join(dir, main))
			if err != nil {
				t.Fatal(err)
			}
			want, err := parser.New(slog.Default()).WithLocalFiles().ParseGraphWithBase(data, dir)
			if err != nil {
				t.Fatal(err)
			}
			if g, w := mustJSON(t, got.Workflow.Inputs), mustJSON(t, want.Workflow.Inputs); g != w {
				t.Errorf("workflow inputs differ:\nbundle: %s\nlocal:  %s", g, w)
			}
			if len(got.Tools) != 1 || len(want.Tools) != 1 {
				t.Fatalf("tools: bundle %d, local %d", len(got.Tools), len(want.Tools))
			}
			for id, wt := range want.Tools {
				gt := got.Tools[id]
				if gt == nil {
					t.Fatalf("tool %q missing from the bundle (%v)", id, got.Tools)
				}
				if g, w := mustJSON(t, gt.Inputs), mustJSON(t, wt.Inputs); g != w {
					t.Errorf("tool inputs differ:\nbundle: %s\nlocal:  %s", g, w)
				}
				if g, w := mustJSON(t, gt.Requirements), mustJSON(t, wt.Requirements); g != w {
					t.Errorf("tool requirements differ:\nbundle: %s\nlocal:  %s", g, w)
				}
			}
		})
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// An $import cycle (a file importing itself, the top document imported
// back, a cycle inside a tool the bundler inlines) and too deep a nesting
// are errors, not unbounded recursion. A file imported twice, not on its own
// import path, is fine.
func TestBundle_ImportCycles(t *testing.T) {
	wf := func(req string) string {
		return `cwlVersion: v1.2
class: Workflow
requirements:
  - $import: ` + req + `
inputs: []
outputs: []
steps:
  s:
    run: tool.cwl
    in: []
    out: []
`
	}
	tool := func(req string) string {
		return `cwlVersion: v1.2
class: CommandLineTool
baseCommand: echo
requirements:
  - $import: ` + req + `
inputs: []
outputs: []
`
	}
	const ok = "class: InlineJavascriptRequirement\n"
	deep := map[string]string{"wf.cwl": wf("d0.yml"), "tool.cwl": tool("ok.yml"), "ok.yml": ok}
	for i := 0; i < maxImportDepth+2; i++ {
		deep[fmt.Sprintf("d%d.yml", i)] = fmt.Sprintf("$import: d%d.yml\n", i+1)
	}
	deep[fmt.Sprintf("d%d.yml", maxImportDepth+2)] = ok
	tests := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{"self", map[string]string{"wf.cwl": wf("a.yml"), "tool.cwl": tool("ok.yml"), "ok.yml": ok,
			"a.yml": "$import: a.yml\n"}, "cycle"},
		{"top document", map[string]string{"wf.cwl": wf("b.yml"), "tool.cwl": tool("ok.yml"), "ok.yml": ok,
			"b.yml": "$import: wf.cwl\n"}, "cycle"},
		{"inlined tool", map[string]string{"wf.cwl": wf("ok.yml"), "tool.cwl": tool("t.yml"), "ok.yml": ok,
			"t.yml": "$import: sub/../tool.cwl\n"}, "cycle"},
		{"too deep", deep, "nested"},
		{"imported twice", map[string]string{"wf.cwl": wf("two.yml"), "tool.cwl": tool("ok.yml"), "ok.yml": ok,
			"two.yml": "class: SchemaDefRequirement\ntypes:\n  - $import: ty.yml\n  - $import: ty.yml\n",
			"ty.yml":  "name: T\ntype: enum\nsymbols: [a]\n"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			for name, content := range tt.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_, err := Bundle(filepath.Join(dir, "wf.cwl"))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want one naming %q", err, tt.wantErr)
			}
		})
	}
}
