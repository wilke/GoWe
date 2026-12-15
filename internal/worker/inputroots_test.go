//go:build unix

package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/model"
)

func TestWorkerInputRoots(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	base := t.TempDir()
	dirs := map[string]string{}
	for _, d := range []string{"work", "out", "shared", "uploads", "prestage", "ds", "bind", "images"} {
		dirs[d] = filepath.Join(base, d)
		if err := os.MkdirAll(dirs[d], 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("off without --input-root", func(t *testing.T) {
		roots, err := workerInputRoots(Config{WorkDir: dirs["work"]}, nil, nil, logger)
		if err != nil || roots != nil {
			t.Fatalf("roots = %v, %v; want none", roots, err)
		}
	})

	t.Run("on", func(t *testing.T) {
		cfg := Config{WorkDir: dirs["work"], StageOut: "file://" + dirs["out"], ImageDir: dirs["images"], InputRoots: []string{dirs["uploads"]}}
		cfg.Stager.Shared.Enabled = true
		cfg.Stager.Shared.StageOutDir = dirs["shared"]
		extra := []toolexec.ExtraBind{{HostPath: dirs["prestage"]}, {HostPath: dirs["bind"]}}
		roots, err := workerInputRoots(cfg, extra, map[string]string{"x": dirs["ds"]}, logger)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{"work", "out", "shared", "uploads", "prestage", "ds", "bind"} {
			if err := toolexec.CheckInputPath(filepath.Join(dirs[d], "f"), roots); err != nil {
				t.Errorf("%s: %v", d, err)
			}
		}
		if err := toolexec.CheckInputPath(filepath.Join(dirs["images"], "f"), roots); err == nil {
			t.Error("--image-dir must not be an input root")
		}
	})

	t.Run("missing --input-root", func(t *testing.T) {
		if _, err := workerInputRoots(Config{WorkDir: dirs["work"], InputRoots: []string{filepath.Join(base, "nope")}}, nil, nil, logger); err == nil {
			t.Error("a missing --input-root must be a start-up error")
		}
	})
}

func TestCheckLocalInputs(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	roots := toolexec.NewInputRoots(root)
	in := filepath.Join(root, "a.txt")
	out := filepath.Join(outside, "b.txt")
	tests := []struct {
		name string
		v    any
		ok   bool
	}{
		{"file path inside", map[string]any{"class": "File", "path": in}, true},
		{"file location inside", map[string]any{"class": "File", "location": "file://" + in}, true},
		{"remote location", map[string]any{"class": "File", "location": "https://example.org/b.txt"}, true},
		{"literal", map[string]any{"class": "File", "location": "_:lit", "contents": "x"}, true},
		{"file path outside", map[string]any{"class": "File", "path": out}, false},
		{"file location outside", map[string]any{"class": "File", "location": "file://" + out}, false},
		{"secondary file outside", map[string]any{"class": "File", "path": in,
			"secondaryFiles": []any{map[string]any{"class": "File", "path": out}}}, false},
		{"listing entry outside", map[string]any{"class": "Directory", "basename": "d",
			"listing": []any{map[string]any{"class": "File", "location": out}}}, false},
		{"record field outside", map[string]any{"r": []any{map[string]any{"class": "Directory", "path": outside}}}, false},
		{"relative path below base", map[string]any{"class": "File", "path": "a.txt"}, true},
		{"relative path leaving base", map[string]any{"class": "File", "path": "../" + filepath.Base(outside) + "/b.txt"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkLocalInputs("x", tt.v, roots, root)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok %v", err, tt.ok)
			}
			if err != nil && (!errors.Is(err, toolexec.ErrInputOutsideRoots) || !strings.HasPrefix(err.Error(), "input x")) {
				t.Errorf("error %q must name the input and wrap ErrInputOutsideRoots", err)
			}
			if err := checkLocalInputs("x", tt.v, nil, root); err != nil {
				t.Errorf("no roots: %v", err)
			}
		})
	}
}

// A task whose local input lies outside the worker's input roots fails in
// preparation, before stage-in copies or links anything.
func TestPrepareCWLJob_InputOutsideRoots(t *testing.T) {
	data := t.TempDir()
	outside := t.TempDir()
	for _, f := range []string{filepath.Join(data, "ok.txt"), filepath.Join(outside, "x.txt")} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tool := map[string]any{
		"cwlVersion": "v1.2", "class": "CommandLineTool", "baseCommand": "true",
		"inputs":  map[string]any{"d": map[string]any{"type": "Directory"}},
		"outputs": map[string]any{},
	}
	for name, d := range map[string]map[string]any{
		"listing entry": {"class": "Directory", "basename": "d", "listing": []any{
			map[string]any{"class": "File", "path": filepath.Join(data, "ok.txt")},
			map[string]any{"class": "File", "path": filepath.Join(outside, "x.txt")},
		}},
		"directory": {"class": "Directory", "location": "file://" + outside},
	} {
		t.Run(name, func(t *testing.T) {
			w := quietWorker(t)
			w.parser = parser.New(slog.Default())
			w.inputRoots = toolexec.NewInputRoots(w.workDir, data)
			taskDir := filepath.Join(w.workDir, "task_1")
			task := &model.Task{ID: "task_1", StepInstanceID: "si_1", Tool: tool, Job: map[string]any{"d": d}}
			_, err := w.prepareCWLJob(context.Background(), task, taskDir, GPUConfig{})
			if !errors.Is(err, toolexec.ErrInputOutsideRoots) || !strings.Contains(err.Error(), "input d") {
				t.Fatalf("err = %v, want the input-root refusal naming input d", err)
			}
			if _, err := os.Stat(taskStagingDir(taskDir)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("staging dir exists (%v): stage-in ran", err)
			}
		})
	}

	// Inside the roots the same job prepares.
	w := quietWorker(t)
	w.parser = parser.New(slog.Default())
	w.inputRoots = toolexec.NewInputRoots(w.workDir, data)
	taskDir := filepath.Join(w.workDir, "task_1")
	task := &model.Task{ID: "task_1", StepInstanceID: "si_1", Tool: tool, Job: map[string]any{"d": map[string]any{
		"class": "Directory", "basename": "d", "listing": []any{map[string]any{"class": "File", "path": filepath.Join(data, "ok.txt")}},
	}}}
	cj, err := w.prepareCWLJob(context.Background(), task, taskDir, GPUConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cj.cfg.InputRoots, w.inputRoots) {
		t.Errorf("cfg.InputRoots = %v, want the worker's roots", cj.cfg.InputRoots)
	}
}
