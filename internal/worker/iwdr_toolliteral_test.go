//go:build unix

package worker

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/me/gowe/internal/cwltool"
	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/pkg/model"
)

// File and Directory objects written in the tool document's
// InitialWorkDirRequirement listing (conformance iwd-fileobjs1/2: a File and
// a Directory with File entries, as the client uploads them, outside every
// task directory) are staged so that the tool's outputs naming them, the
// Directory with its listing included, are collected with the worker's own
// configuration.
func TestIWDRToolLiterals_Outputs_Worker(t *testing.T) {
	uploads := t.TempDir()
	write := func(rel, content string) string {
		p := filepath.Join(uploads, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	filelist := write("u1/inp-filelist.txt", "hello\n")
	a := write("u2/a", "a")
	b := write("u3/b", "b")
	realDir := filepath.Join(uploads, "testdir")
	write("testdir/a", "a")
	write("testdir/b", "b")
	if err := os.MkdirAll(filepath.Join(realDir, "c"), 0o755); err != nil {
		t.Fatal(err)
	}

	fileItem := func() map[string]any {
		return map[string]any{"class": "File", "location": "file://" + filelist}
	}
	// As uploaded by the client: a Directory without a location whose
	// entries are files elsewhere.
	syntheticDir := func() map[string]any {
		return map[string]any{"class": "Directory", "basename": "testdir", "listing": []any{
			map[string]any{"class": "File", "location": "file://" + a, "basename": "a"},
			map[string]any{"class": "File", "location": "file://" + b, "basename": "b"},
			map[string]any{"class": "Directory", "basename": "c", "listing": []any{}},
		}}
	}
	// As resolved next to the tool on a shared file system.
	locatedDir := func() map[string]any {
		return map[string]any{"class": "Directory", "location": "file://" + realDir}
	}
	listings := map[string][]any{
		"fileobjs1 uploaded":     {fileItem(), syntheticDir()},
		"fileobjs2 uploaded":     {[]any{fileItem(), syntheticDir()}},
		"fileobjs1 next to tool": {fileItem(), locatedDir()},
	}
	for name, listing := range listings {
		t.Run(name, func(t *testing.T) {
			tool := map[string]any{
				"cwlVersion": "v1.2", "class": "CommandLineTool", "baseCommand": "true",
				"inputs": map[string]any{},
				"outputs": map[string]any{
					"filelist": map[string]any{"type": "File", "outputBinding": map[string]any{"glob": "inp-filelist.txt"}},
					"testdir":  map[string]any{"type": "Directory", "outputBinding": map[string]any{"glob": "testdir"}},
				},
				"requirements": map[string]any{
					"InitialWorkDirRequirement": map[string]any{"listing": listing},
				},
			}
			w := quietWorker(t)
			w.parser = parser.New(slog.Default())
			taskDir := filepath.Join(w.workDir, "task_1")
			task := &model.Task{ID: "task_1", StepInstanceID: "si_1", Tool: tool, Job: map[string]any{}}
			cj, err := w.prepareCWLJob(context.Background(), task, taskDir, GPUConfig{})
			if err != nil {
				t.Fatal(err)
			}
			cj.cfg.NoContainer = true
			res, err := cwltool.ExecuteTool(context.Background(), cj.cfg, cj.tool, cj.job, taskDir)
			if err != nil {
				t.Fatalf("ExecuteTool: %v", err)
			}
			fl, _ := res.Outputs["filelist"].(map[string]any)
			if got, _ := fl["basename"].(string); got != "inp-filelist.txt" {
				t.Errorf("filelist = %v", res.Outputs["filelist"])
			}
			dir, _ := res.Outputs["testdir"].(map[string]any)
			var names []string
			switch l := dir["listing"].(type) {
			case []any:
				for _, e := range l {
					m, _ := e.(map[string]any)
					n, _ := m["basename"].(string)
					names = append(names, n)
				}
			case []map[string]any:
				for _, m := range l {
					n, _ := m["basename"].(string)
					names = append(names, n)
				}
			}
			sort.Strings(names)
			if len(names) != 3 || names[0] != "a" || names[1] != "b" || names[2] != "c" {
				t.Errorf("testdir listing = %v, want a, b, c", names)
			}
			// Staged inside the task directory, not linked to the sources.
			for _, rel := range []string{"inp-filelist.txt", "testdir", "testdir/a"} {
				fi, err := os.Lstat(filepath.Join(taskDir, rel))
				if err != nil || fi.Mode()&os.ModeSymlink != 0 {
					t.Errorf("%s: %v, mode %v: want a copy", rel, err, fi)
				}
			}
		})
	}
}

// Entries that link to job inputs stay inside the task scope: a Directory
// input staged read-only under an entryname, and a Directory built by a
// listing expression around a File input (conformance
// iwdr_dir_literal_real_file); their outputs are collected.
func TestIWDRInputEntries_Outputs_Worker(t *testing.T) {
	data := t.TempDir()
	dir := filepath.Join(data, "indir")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(dir, "a"), filepath.Join(dir, "sub", "b"), filepath.Join(data, "f.txt")} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]struct {
		inputs  map[string]any
		job     map[string]any
		listing any
		outputs map[string]any
	}{
		"read-only directory input": {
			inputs:  map[string]any{"d": map[string]any{"type": "Directory"}},
			job:     map[string]any{"d": map[string]any{"class": "Directory", "location": "file://" + dir, "path": dir}},
			listing: []any{map[string]any{"entryname": "work", "entry": "$(inputs.d)", "writable": false}},
			outputs: map[string]any{"out": map[string]any{"type": "Directory", "outputBinding": map[string]any{"glob": "work"}}},
		},
		"expression directory around a file input": {
			inputs:  map[string]any{"f": map[string]any{"type": "File"}},
			job:     map[string]any{"f": map[string]any{"class": "File", "location": "file://" + filepath.Join(data, "f.txt"), "path": filepath.Join(data, "f.txt")}},
			listing: "${ return [{class: 'Directory', basename: 'subdir', listing: [inputs.f]}]; }",
			outputs: map[string]any{"out": map[string]any{"type": "File", "outputBinding": map[string]any{"glob": "subdir/f.txt"}}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tool := map[string]any{
				"cwlVersion": "v1.2", "class": "CommandLineTool", "baseCommand": "true",
				"inputs": tc.inputs, "outputs": tc.outputs,
				"requirements": map[string]any{
					"InlineJavascriptRequirement": map[string]any{},
					"InitialWorkDirRequirement":   map[string]any{"listing": tc.listing},
				},
			}
			w := quietWorker(t)
			w.parser = parser.New(slog.Default())
			taskDir := filepath.Join(w.workDir, "task_1")
			task := &model.Task{ID: "task_1", StepInstanceID: "si_1", Tool: tool, Job: tc.job}
			cj, err := w.prepareCWLJob(context.Background(), task, taskDir, GPUConfig{})
			if err != nil {
				t.Fatal(err)
			}
			cj.cfg.NoContainer = true
			res, err := cwltool.ExecuteTool(context.Background(), cj.cfg, cj.tool, cj.job, taskDir)
			if err != nil {
				t.Fatalf("ExecuteTool: %v", err)
			}
			if res.Outputs["out"] == nil {
				t.Errorf("no output: %v", res.Outputs)
			}
		})
	}
}
