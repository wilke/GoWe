package worker

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/model"
)

// writableImageWorker is a CWL test worker with a recording apptainer, an
// image dir and, as task-writable dirs, its work dir, an extra bind and a
// dataset dir (as New sets them up through taskWritableDirs). It returns the
// worker, the recording apptainer's dir and the base of the other dirs.
func writableImageWorker(t *testing.T) (*Worker, string, string) {
	t.Helper()
	appt := installRecordingApptainer(t)
	base := t.TempDir()
	for _, d := range []string{"images", "bind", "datasets/boltz", "elsewhere"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w := newCWLTestWorker(t, filepath.Join(base, "images"), io.Discard)
	w.allowHostTools = false
	w.writableDirs = taskWritableDirs(Config{WorkDir: w.workDir},
		[]toolexec.ExtraBind{{HostPath: filepath.Join(base, "bind")}},
		map[string]string{"boltz": filepath.Join(base, "datasets", "boltz")})
	w.imageRootIDs = toolexec.NewRootIDs(w.inputRoots, w.writableDirs)
	if err := os.MkdirAll(filepath.Join(w.workDir, "task_a"), 0o755); err != nil {
		t.Fatal(err)
	}
	return w, appt, base
}

// launchedArgs returns the recorded apptainer argv, or nil when apptainer
// did not run.
func launchedArgs(t *testing.T, appt string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(appt, "args"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

// imageCase places an image for one case and returns the dockerPull
// reference, the path apptainer must receive ("" = refused) and the text
// the refusal must contain.
type imageCase struct {
	name   string
	place  func(t *testing.T, w *Worker, base string) (ref, want string)
	refuse string
}

func writeImageFile(t *testing.T, p string) string {
	t.Helper()
	if err := os.WriteFile(p, []byte("sif bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

var imageCases = []imageCase{
	{"under the workdir", func(t *testing.T, w *Worker, base string) (string, string) {
		return writeImageFile(t, filepath.Join(w.workDir, "task_a", "x.sif")), ""
	}, "can write"},
	{"link in --image-dir to the workdir", func(t *testing.T, w *Worker, base string) (string, string) {
		img := writeImageFile(t, filepath.Join(w.workDir, "task_a", "x.sif"))
		if err := os.Symlink(img, filepath.Join(w.imageDir, "x.sif")); err != nil {
			t.Fatal(err)
		}
		return "x.sif", ""
	}, "can write"},
	{"under an extra bind", func(t *testing.T, w *Worker, base string) (string, string) {
		return writeImageFile(t, filepath.Join(base, "bind", "x.sif")), ""
	}, "can write"},
	{"under a dataset dir", func(t *testing.T, w *Worker, base string) (string, string) {
		return writeImageFile(t, filepath.Join(base, "datasets", "boltz", "x.sif")), ""
	}, "can write"},
	{"missing file", func(t *testing.T, w *Worker, base string) (string, string) {
		return "missing.sif", ""
	}, "does not exist"},
	{"link in --image-dir to an image elsewhere", func(t *testing.T, w *Worker, base string) (string, string) {
		img := writeImageFile(t, filepath.Join(base, "elsewhere", "tool.sif"))
		if err := os.Symlink(img, filepath.Join(w.imageDir, "tool.sif")); err != nil {
			t.Fatal(err)
		}
		return "tool.sif", img
	}, ""},
	{"registry image", func(t *testing.T, w *Worker, base string) (string, string) {
		return "docker://alpine:3", ""
	}, "://"}, // refused by runtimearg.Image, as before
	{"non-.sif registry name", func(t *testing.T, w *Worker, base string) (string, string) {
		return "dxkb/boltz:latest", "docker://dxkb/boltz:latest"
	}, ""},
}

// Batch path: a local image is resolved once; one in a directory a task can
// write, or missing, fails the task before apptainer runs; a link in
// --image-dir to an image elsewhere launches the real path; registry names
// are left to apptainer.
func TestExecuteTask_ImageResolvedOnce(t *testing.T) {
	for _, tc := range imageCases {
		t.Run(tc.name, func(t *testing.T) {
			w, appt, base := writableImageWorker(t)
			ref, want := tc.place(t, w, base)
			res := runCWLTask(t, w, &model.Task{ID: "task_b", Tool: dockerTool(ref), Job: map[string]any{}})
			args := launchedArgs(t, appt)
			if tc.refuse != "" {
				if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, tc.refuse) {
					t.Fatalf("state = %s, stderr = %q; want FAILED containing %q", res.State, res.Stderr, tc.refuse)
				}
				if args != nil {
					t.Fatalf("apptainer ran: %q", args)
				}
				return
			}
			if res.State != model.TaskStateSuccess {
				t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
			}
			if !slices.Contains(args, want) {
				t.Fatalf("apptainer argv %q lacks the image %q", args, want)
			}
			if !strings.Contains(want, "://") && slices.Contains(args, filepath.Join(w.imageDir, ref)) {
				t.Fatalf("apptainer got the unresolved path: %q", args)
			}
		})
	}
}

// Token-image path: the digest is taken on the resolved real path, which is
// the one launched; an image in a task-writable directory is refused before
// it is hashed.
func TestExecuteTask_TokenImageResolvedOnce(t *testing.T) {
	t.Run("link to an image elsewhere", func(t *testing.T) {
		w, appt, base := writableImageWorker(t)
		sum := writeSIF(t, filepath.Join(base, "elsewhere"), "tool.sif", "blessed bytes")
		real := filepath.Join(base, "elsewhere", "tool.sif")
		if err := os.Symlink(real, filepath.Join(w.imageDir, "tool.sif")); err != nil {
			t.Fatal(err)
		}
		task := &model.Task{ID: "task_tok", Tool: dockerTool("tool.sif"), Job: map[string]any{}, RuntimeHints: tokHints("tb_1", nil, []string{sum})}
		res := runCWLTask(t, w, task)
		if res.State != model.TaskStateSuccess {
			t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
		}
		if args := launchedArgs(t, appt); !slices.Contains(args, real) {
			t.Fatalf("apptainer argv %q lacks %q", args, real)
		}
	})
	t.Run("under the workdir", func(t *testing.T) {
		w, appt, _ := writableImageWorker(t)
		sum := writeSIF(t, filepath.Join(w.workDir, "task_a"), "x.sif", "blessed bytes")
		task := &model.Task{ID: "task_tok", Tool: dockerTool(filepath.Join(w.workDir, "task_a", "x.sif")), Job: map[string]any{}, RuntimeHints: tokHints("tb_1", nil, []string{sum})}
		res := runCWLTask(t, w, task)
		if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "can write") {
			t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
		}
		if args := launchedArgs(t, appt); args != nil {
			t.Fatalf("apptainer ran: %q", args)
		}
	})
}

// Service path: serviceImage resolves the image the same way and returns
// the real path that is hashed and launched; registry names are left alone.
func TestServiceImage_ResolvedOnce(t *testing.T) {
	for _, tc := range imageCases {
		t.Run(tc.name, func(t *testing.T) {
			w, _, base := writableImageWorker(t)
			ref, want := tc.place(t, w, base)
			if tc.name == "registry image" {
				return // refused at parse time
			}
			tool, err := w.parser.ParseToolFromMap(dockerTool(ref))
			if err != nil {
				t.Fatal(err)
			}
			digest, resolved, err := w.serviceImage("svc_b", tool)
			switch {
			case tc.refuse != "":
				if err == nil || !strings.Contains(err.Error(), tc.refuse) {
					t.Fatalf("err = %v; want one containing %q", err, tc.refuse)
				}
				if tc.refuse == "does not exist" && !strings.Contains(err.Error(), "--image-dir") {
					t.Fatalf("err = %v; want it to name --image-dir", err)
				}
			case strings.Contains(want, "://"):
				if err != nil || resolved != "" || digest != "" {
					t.Fatalf("registry name: %q %q %v", digest, resolved, err)
				}
			default:
				if err != nil || resolved != want || digest == "" {
					t.Fatalf("got %q %q %v; want the real path %q hashed", digest, resolved, err, want)
				}
			}
		})
	}
}

// taskWritableDirs lists the work dir, the file:// stage-out dir, the
// shared stage-out dir, the pre-stage dir, every extra bind and every
// dataset, with or without --input-root.
func TestTaskWritableDirs(t *testing.T) {
	base := t.TempDir()
	cfg := Config{
		WorkDir:     filepath.Join(base, "work"),
		PreStageDir: filepath.Join(base, "prestage"),
		StageOut:    "file://" + filepath.Join(base, "out"),
	}
	cfg.Stager.Shared.Enabled = true
	cfg.Stager.Shared.StageOutDir = filepath.Join(base, "shared")
	got := taskWritableDirs(cfg, []toolexec.ExtraBind{{HostPath: filepath.Join(base, "bind")}}, map[string]string{"d": filepath.Join(base, "ds")})
	for _, d := range []string{"work", "prestage", "out", "shared", "bind", "ds"} {
		if !slices.Contains(got, filepath.Join(base, d)) {
			t.Errorf("%s missing from %q", d, got)
		}
	}
	if slices.Contains(got, filepath.Join(base, "images")) {
		t.Errorf("image dir listed: %q", got)
	}
}
