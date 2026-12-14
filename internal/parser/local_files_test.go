package parser

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A parser made by New never reads the local file system: a run: path or an
// $import/$include/$mixin directive is ErrLocalReference, with or without a
// base directory. WithLocalFiles (standalone runner, CLI) reads them.
func TestParser_LocalFileReferences(t *testing.T) {
	dir := t.TempDir()
	tool := "cwlVersion: v1.2\nclass: CommandLineTool\nbaseCommand: echo\ninputs: {}\noutputs: {}\n"
	if err := os.WriteFile(filepath.Join(dir, "clt.cwl"), []byte(tool), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "types.yml"), []byte("- name: T\n  type: enum\n  symbols: [a]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(dir, "clt.cwl")
	wf := func(run string) string {
		return "cwlVersion: v1.2\nclass: Workflow\ninputs: {}\noutputs: {}\nsteps:\n  s:\n    run: " + run + "\n    in: {}\n    out: []\n"
	}
	directive := func(key string) string {
		return "cwlVersion: v1.2\nclass: Workflow\nrequirements:\n  SchemaDefRequirement:\n    types:\n      - " + key + ": " + filepath.Join(dir, "types.yml") + "\ninputs: {}\noutputs: {}\nsteps: {}\n"
	}
	docs := map[string]string{
		"absolute run path": wf(abs),
		"relative run path": wf("clt.cwl"),
		"$import":           directive("$import"),
		"$include":          directive("$include"),
		"$mixin":            directive("$mixin"),
	}
	for name, doc := range docs {
		t.Run(name, func(t *testing.T) {
			if _, err := testParser().ParseGraph([]byte(doc)); !errors.Is(err, ErrLocalReference) {
				t.Errorf("ParseGraph = %v, want ErrLocalReference", err)
			}
			if _, err := testParser().ParseGraphWithBase([]byte(doc), dir); !errors.Is(err, ErrLocalReference) {
				t.Errorf("ParseGraphWithBase = %v, want ErrLocalReference", err)
			}
		})
	}
	for _, name := range []string{"absolute run path", "relative run path"} {
		if _, err := testParser().WithLocalFiles().ParseGraphWithBase([]byte(docs[name]), dir); err != nil {
			t.Errorf("WithLocalFiles, %s: %v", name, err)
		}
	}
	// A self-contained document parses without local file access.
	packed := "cwlVersion: v1.2\n$graph:\n  - id: main\n    class: Workflow\n    inputs: {}\n    outputs: {}\n    steps:\n      s:\n        run: \"#clt\"\n        in: {}\n        out: []\n  - id: clt\n    class: CommandLineTool\n    baseCommand: echo\n    inputs: {}\n    outputs: {}\n"
	if _, err := testParser().ParseGraph([]byte(packed)); err != nil {
		t.Errorf("packed document: %v", err)
	}
	if !strings.Contains(ErrLocalReference.Error(), "self-contained") {
		t.Errorf("message %q should say what to submit instead", ErrLocalReference)
	}
}
