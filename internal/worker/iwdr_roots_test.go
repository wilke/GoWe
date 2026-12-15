//go:build unix

package worker

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/cwltool"
	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/model"
)

// With input roots set, an InitialWorkDirRequirement entry made by the tool
// document itself (an expression result, a literal Dirent entry, a bare
// listing item) is a source like a job input: its real path must lie below
// a root, with the worker's own configuration (prepareCWLJob's cwltool.Config).
func TestIWDREntries_InputRoots_Worker(t *testing.T) {
	data := t.TempDir()
	outside := t.TempDir()
	inFile := filepath.Join(data, "in.txt")
	outFile := filepath.Join(outside, "x.txt")
	for _, p := range []string{inFile, outFile} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	listings := map[string]func(src string, writable bool) []any{
		"expression result": func(_ string, writable bool) []any {
			return []any{map[string]any{"entryname": "got.txt", "writable": writable,
				"entry": "${ return {class: 'File', path: inputs.p}; }"}}
		},
		"literal Dirent entry": func(src string, writable bool) []any {
			return []any{map[string]any{"entryname": "got.txt", "writable": writable,
				"entry": map[string]any{"class": "File", "location": "file://" + src}}}
		},
		"bare listing item": func(src string, _ bool) []any {
			return []any{map[string]any{"class": "File", "location": "file://" + src, "basename": "got.txt"}}
		},
		"directory entry": func(_ string, writable bool) []any {
			return []any{map[string]any{"entryname": "got.txt", "writable": writable,
				"entry": "${ return {class: 'Directory', path: inputs.p.replace(/\\/[^\\/]*$/, '')}; }"}}
		},
	}
	run := func(t *testing.T, listing []any, src string) (string, error) {
		tool := map[string]any{
			"cwlVersion": "v1.2", "class": "CommandLineTool", "baseCommand": "true",
			"inputs":  map[string]any{"p": map[string]any{"type": "string"}},
			"outputs": map[string]any{},
			"requirements": map[string]any{
				"InlineJavascriptRequirement": map[string]any{},
				"InitialWorkDirRequirement":   map[string]any{"listing": listing},
			},
		}
		w := quietWorker(t)
		w.parser = parser.New(slog.Default())
		w.inputRoots = toolexec.NewInputRoots(w.workDir, data)
		taskDir := filepath.Join(w.workDir, "task_1")
		task := &model.Task{ID: "task_1", StepInstanceID: "si_1", Tool: tool, Job: map[string]any{"p": src}}
		cj, err := w.prepareCWLJob(context.Background(), task, taskDir, GPUConfig{})
		if err != nil {
			t.Fatal(err)
		}
		cj.cfg.NoContainer = true
		_, err = cwltool.ExecuteTool(context.Background(), cj.cfg, cj.tool, cj.job, taskDir)
		return taskDir, err
	}
	for name, listing := range listings {
		for _, writable := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				taskDir, err := run(t, listing(outFile, writable), outFile)
				if !errors.Is(err, toolexec.ErrInputOutsideRoots) {
					t.Fatalf("writable=%v: err = %v, want the input-root refusal", writable, err)
				}
				if _, err := os.Lstat(filepath.Join(taskDir, "got.txt")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("writable=%v: got.txt exists (%v): the entry was staged", writable, err)
				}
				// The same entry inside a root is staged.
				if _, err := run(t, listing(inFile, writable), inFile); err != nil {
					t.Errorf("writable=%v: inside the roots: %v", writable, err)
				}
			})
		}
	}
}

// With input roots set, copying a Directory input for
// InitialWorkDirRequirement does not follow a symlink in it to a file
// outside the roots; a link to a file inside the roots is still followed.
func TestIWDRDirectoryCopy_LinkTargets_InputRoots_Worker(t *testing.T) {
	data := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "x.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "y.txt"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"outside": filepath.Join(outside, "x.txt"),
		"inside":  filepath.Join(data, "y.txt"),
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(data, "d_"+name)
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, "link.txt")); err != nil {
				t.Fatal(err)
			}
			tool := map[string]any{
				"cwlVersion": "v1.2", "class": "CommandLineTool", "baseCommand": "true",
				"inputs":  map[string]any{"d": map[string]any{"type": "Directory"}},
				"outputs": map[string]any{},
				"requirements": map[string]any{
					"InitialWorkDirRequirement": map[string]any{"listing": []any{
						map[string]any{"entryname": "copy", "entry": "$(inputs.d)", "writable": true},
					}},
				},
			}
			w := quietWorker(t)
			w.parser = parser.New(slog.Default())
			w.inputRoots = toolexec.NewInputRoots(w.workDir, data)
			taskDir := filepath.Join(w.workDir, "task_1")
			task := &model.Task{ID: "task_1", StepInstanceID: "si_1", Tool: tool,
				Job: map[string]any{"d": map[string]any{"class": "Directory", "location": "file://" + dir, "path": dir}}}
			cj, err := w.prepareCWLJob(context.Background(), task, taskDir, GPUConfig{})
			if err != nil {
				t.Fatal(err)
			}
			cj.cfg.NoContainer = true
			_, err = cwltool.ExecuteTool(context.Background(), cj.cfg, cj.tool, cj.job, taskDir)
			if name == "inside" {
				if err != nil {
					t.Fatalf("inside the roots: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "outside the worker's input roots") {
				t.Fatalf("err = %v, want the input-root refusal", err)
			}
			if strings.Contains(err.Error(), outside) {
				t.Errorf("error names the link target: %v", err)
			}
		})
	}
}

// With input roots set, an InitialWorkDirRequirement source whose path has a
// symlink before ".." is judged where the copy or link leads, for an
// existing and a missing leaf, with the worker's own configuration.
func TestIWDREntries_InputRoots_LinkThenDotDot_Worker(t *testing.T) {
	data := t.TempDir()
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(outside, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "x.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "deep"), filepath.Join(data, "lnk")); err != nil {
		t.Fatal(err)
	}
	for _, leaf := range []string{"x.txt", "missing.txt"} {
		for _, writable := range []bool{false, true} {
			t.Run(leaf, func(t *testing.T) {
				src := data + "/lnk/../" + leaf
				tool := map[string]any{
					"cwlVersion": "v1.2", "class": "CommandLineTool", "baseCommand": "true",
					"inputs":  map[string]any{"p": map[string]any{"type": "string"}},
					"outputs": map[string]any{},
					"requirements": map[string]any{
						"InlineJavascriptRequirement": map[string]any{},
						"InitialWorkDirRequirement": map[string]any{"listing": []any{
							map[string]any{"entryname": "got.txt", "writable": writable,
								"entry": "${ return {class: 'File', path: inputs.p}; }"},
						}},
					},
				}
				w := quietWorker(t)
				w.parser = parser.New(slog.Default())
				w.inputRoots = toolexec.NewInputRoots(w.workDir, data)
				taskDir := filepath.Join(w.workDir, "task_1")
				task := &model.Task{ID: "task_1", StepInstanceID: "si_1", Tool: tool, Job: map[string]any{"p": src}}
				cj, err := w.prepareCWLJob(context.Background(), task, taskDir, GPUConfig{})
				if err != nil {
					t.Fatal(err)
				}
				cj.cfg.NoContainer = true
				_, err = cwltool.ExecuteTool(context.Background(), cj.cfg, cj.tool, cj.job, taskDir)
				if !errors.Is(err, toolexec.ErrInputOutsideRoots) {
					t.Fatalf("writable=%v: err = %v, want the input-root refusal", writable, err)
				}
				if _, err := os.Lstat(filepath.Join(taskDir, "got.txt")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("writable=%v: got.txt exists (%v): the entry was staged", writable, err)
				}
			})
		}
	}
}
