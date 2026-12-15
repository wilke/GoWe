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
		"listing entry without class": {"class": "Directory", "basename": "d", "listing": []any{
			map[string]any{"path": filepath.Join(outside, "x.txt"), "basename": "x"},
		}},
		"listing entry with other class": {"class": "Directory", "basename": "d", "listing": []any{
			map[string]any{"class": "file", "path": filepath.Join(outside, "x.txt"), "basename": "x"},
		}},
		"listing entry location only": {"class": "Directory", "basename": "d", "listing": []any{
			map[string]any{"location": "file://" + filepath.Join(outside, "x.txt"), "basename": "x"},
		}},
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

// With input roots set, a local path or location in a worker task's job
// must be absolute: it is not resolved against the tool's directory (which
// is not where later steps would open it). Without roots nothing changes.
func TestPrepareCWLJob_RelativeLocalInput(t *testing.T) {
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(data, "x.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	tool := map[string]any{
		"cwlVersion": "v1.2", "class": "CommandLineTool", "baseCommand": "true",
		"inputs":  map[string]any{"f": map[string]any{"type": "File"}},
		"outputs": map[string]any{},
	}
	for name, f := range map[string]map[string]any{
		"path":              {"class": "File", "path": "x.txt"},
		"location":          {"class": "File", "location": "x.txt"},
		"file location":     {"class": "File", "location": "file:x.txt"},
		"secondary file":    {"class": "File", "path": filepath.Join(data, "x.txt"), "secondaryFiles": []any{map[string]any{"class": "File", "path": "x.txt"}}},
		"missing below dir": {"class": "File", "path": "sub/missing.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			w := quietWorker(t)
			w.parser = parser.New(slog.Default())
			w.inputRoots = toolexec.NewInputRoots(w.workDir, data)
			taskDir := filepath.Join(w.workDir, "task_1")
			task := &model.Task{ID: "task_1", StepInstanceID: "si_1", Tool: tool, Job: map[string]any{"f": f},
				RuntimeHints: &model.RuntimeHints{CWLDir: data}}
			_, err := w.prepareCWLJob(context.Background(), task, taskDir, GPUConfig{})
			if err == nil || !strings.Contains(err.Error(), "input f") || !strings.Contains(err.Error(), "not absolute") {
				t.Fatalf("err = %v, want the relative-path refusal naming input f", err)
			}
		})
	}
}
