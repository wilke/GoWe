package worker

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// TestOutputStager_ScopeOtherDestinations: under a destination other than
// shock:// an output is staged out only when it resolves inside the task's
// own directories or to an input of the job.
func TestOutputStager_ScopeOtherDestinations(t *testing.T) {
	setup := func(t *testing.T) (w *Worker, task *model.Task, taskDir, ext, extFile string) {
		w = quietWorker(t)
		task = &model.Task{ID: "t1"}
		taskDir = filepath.Join(w.workDir, task.ID)
		ext = t.TempDir()
		extFile = filepath.Join(ext, "data.txt")
		writeOut(t, extFile, "outside")
		return
	}

	t.Run("file outside and not an input is refused", func(t *testing.T) {
		w, task, taskDir, _, extFile := setup(t)
		link := filepath.Join(taskDir, "out.txt")
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extFile, link); err != nil {
			t.Fatal(err)
		}
		rec := &recordingStager{inner: staging.NewFileStager("file://" + t.TempDir())}
		s := w.newOutputStager(context.Background(), task, rec, taskDir)
		s.scope = inputScope(taskDir)
		for _, v := range []any{fileObj(extFile), fileObj(link)} {
			s.stage(v, "")
		}
		if len(rec.files) != 0 {
			t.Fatalf("staged %d outside files", len(rec.files))
		}
		if err := s.err(); err == nil || !strings.Contains(err.Error(), "is not an input of the task") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("input passed through is staged", func(t *testing.T) {
		w, task, taskDir, _, extFile := setup(t)
		rec := &recordingStager{inner: staging.NewFileStager("file://" + t.TempDir())}
		s := w.newOutputStager(context.Background(), task, rec, taskDir)
		s.scope = inputScope(taskDir, extFile)
		s.stage(fileObj(extFile), "")
		if err := s.err(); err != nil || len(rec.files) != 1 {
			t.Fatalf("err = %v, staged %d", err, len(rec.files))
		}
	})

	t.Run("directory tree with a link outside is not copied", func(t *testing.T) {
		w, task, taskDir, _, extFile := setup(t)
		writeOut(t, filepath.Join(taskDir, "d", "own"), "own")
		if err := os.Symlink(extFile, filepath.Join(taskDir, "d", "x")); err != nil {
			t.Fatal(err)
		}
		stage := t.TempDir()
		rec := &recordingStager{inner: staging.NewFileStager("file://" + stage)}
		s := w.newOutputStager(context.Background(), task, rec, taskDir)
		s.scope = inputScope(taskDir)
		d := filepath.Join(taskDir, "d")
		s.stage(map[string]any{"class": "Directory", "path": d, "location": "file://" + d, "basename": "d"}, "")
		if len(rec.dirs) != 0 {
			t.Fatal("directory copied")
		}
		if err := s.err(); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("err = %v", err)
		}
		if entries, _ := os.ReadDir(stage); len(entries) != 0 {
			t.Fatalf("stage-out dir not empty: %v", entries)
		}
	})

	t.Run("directory tree with a link to an input is copied", func(t *testing.T) {
		w, task, taskDir, _, extFile := setup(t)
		if err := os.MkdirAll(filepath.Join(taskDir, "d"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extFile, filepath.Join(taskDir, "d", "x")); err != nil {
			t.Fatal(err)
		}
		stage := t.TempDir()
		s := w.newOutputStager(context.Background(), task, staging.NewFileStager("file://"+stage), taskDir)
		s.scope = inputScope(taskDir, extFile)
		d := filepath.Join(taskDir, "d")
		out := s.stage(map[string]any{"class": "Directory", "path": d, "location": "file://" + d, "basename": "d"}, "").(map[string]any)
		if err := s.err(); err != nil {
			t.Fatal(err)
		}
		if readStaged(t, out["location"].(string)+"/x") != "outside" {
			t.Fatal("content not copied")
		}
	})

	t.Run("file named through a link and .. is refused", func(t *testing.T) {
		w, task, taskDir, ext, _ := setup(t)
		if err := os.MkdirAll(filepath.Join(ext, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(ext, "sub"), filepath.Join(taskDir, "lnk")); err != nil {
			t.Fatal(err)
		}
		stage := t.TempDir()
		s := w.newOutputStager(context.Background(), task, staging.NewFileStager("file://"+stage), taskDir)
		s.scope = inputScope(taskDir)
		v := map[string]any{"o": fileObj(taskDir + "/lnk/../data.txt")}
		s.precheck(v)
		if err := s.err(); err == nil || !strings.Contains(err.Error(), "is not an input of the task") {
			t.Fatalf("err = %v", err)
		}
		// Staging it anyway takes the cleaned path, never the outside file.
		s.stage(v["o"], "")
		_ = filepath.WalkDir(stage, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				t.Errorf("staged %s", p)
			}
			return nil
		})
	})

	for _, tc := range []struct{ name, want string }{
		{"dangling link", "does not resolve"},
		{"FIFO", "not a regular file"},
	} {
		for _, withScope := range []bool{true, false} {
			t.Run(fmt.Sprintf("directory tree with a %s is not copied/scope=%v", tc.name, withScope), func(t *testing.T) {
				w, task, taskDir, ext, _ := setup(t)
				writeOut(t, filepath.Join(taskDir, "d", "own"), "own")
				entry := filepath.Join(taskDir, "d", "x")
				if tc.name == "FIFO" {
					if err := syscall.Mkfifo(entry, 0o644); err != nil {
						t.Skip(err)
					}
				} else if err := os.Symlink(filepath.Join(ext, "missing"), entry); err != nil {
					t.Fatal(err)
				}
				stage := t.TempDir()
				s := w.newOutputStager(context.Background(), task, staging.NewFileStager("file://"+stage), taskDir)
				if withScope {
					s.scope = inputScope(taskDir)
				}
				d := filepath.Join(taskDir, "d")
				s.stage(map[string]any{"class": "Directory", "path": d, "location": "file://" + d, "basename": "d"}, "")
				if err := s.err(); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v", err)
				}
				if entries, _ := os.ReadDir(stage); len(entries) != 0 {
					t.Fatalf("stage-out dir not empty: %v", entries)
				}
			})
		}
	}

	t.Run("ws destination refuses too", func(t *testing.T) {
		w, _, _, _, extFile := setup(t)
		task := &model.Task{ID: "t1", RuntimeHints: &model.RuntimeHints{OutputDestination: "ws:///u@bvbrc/home/res/"}}
		taskDir := filepath.Join(w.workDir, task.ID)
		plainWSDest = nil
		rec := &recordingStager{inner: staging.NewFileStager("file://" + t.TempDir())}
		c := staging.NewCompositeStager(map[string]staging.Stager{"ws": plainWS{rec}}, rec)
		s := w.newOutputStager(context.Background(), task, c, taskDir)
		s.scope = inputScope(taskDir)
		s.precheck(map[string]any{"o": fileObj(extFile)})
		if s.err() == nil {
			t.Fatal("outside file not refused by the precheck")
		}
		s.stage(fileObj(extFile), "")
		if len(plainWSDest) != 0 {
			t.Fatalf("uploaded: %v", plainWSDest)
		}
	})
}

// TestExecuteWithCWLTool_OutputsConfined: a task whose outputs leave the
// task's own directories fails, permanently, and nothing is staged out.
func TestExecuteWithCWLTool_OutputsConfined(t *testing.T) {
	ext := t.TempDir()
	extFile := filepath.Join(ext, "data.txt")
	writeOut(t, extFile, "outside")
	tool := func(shell string, outputs map[string]any) map[string]any {
		return map[string]any{
			"class": "CommandLineTool", "cwlVersion": "v1.2",
			"baseCommand": []any{"sh", "-c", shell},
			"inputs":      map[string]any{},
			"outputs":     outputs,
		}
	}
	tests := []struct {
		name, want string
		tool       map[string]any
		permanent  bool
	}{
		{
			name: "cwl.output.json names a host file",
			tool: tool(`printf '{"o":{"class":"File","path":"`+extFile+`"}}' > cwl.output.json`,
				map[string]any{"o": map[string]any{"type": "File"}}),
			want: "resolves outside",
		},
		{
			name: "unlisted directory holds a link outside",
			tool: tool("mkdir d && echo own > d/own && ln -s "+extFile+" d/x",
				map[string]any{"o": map[string]any{"type": "Directory", "outputBinding": map[string]any{"glob": "d", "loadListing": "no_listing"}}}),
			want: "resolves outside",
		},
		{
			name: "cwl.output.json path through a link and ..",
			tool: tool("mkdir -p "+ext+"/sub && ln -s "+ext+"/sub lnk && "+`printf '{"o":{"class":"File","path":"%s/lnk/../data.txt"}}' "$(pwd)" > cwl.output.json`,
				map[string]any{"o": map[string]any{"type": "File"}}),
			want: "resolves outside",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			w := newCWLTestWorker(t, "", &logs)
			w.containerRuntime = "none"
			stage := t.TempDir()
			w.stageOut = "file://" + stage
			w.stager = staging.NewFileStager(w.stageOut)
			res := runCWLTask(t, w, &model.Task{ID: "task_cf", Job: map[string]any{}, Tool: tc.tool})
			if res.State != model.TaskStateFailed {
				t.Fatalf("state=%q outputs=%v", res.State, res.Outputs)
			}
			if !strings.Contains(res.Stderr, tc.want) {
				t.Errorf("stderr = %q", res.Stderr)
			}
			if res.Permanent != tc.permanent {
				t.Errorf("permanent = %v", res.Permanent)
			}
			if entries, _ := os.ReadDir(stage); len(entries) != 0 {
				t.Fatalf("staged: %v", entries)
			}
		})
	}
}

// TestExecuteWithCWLTool_OutputScopeFixedBeforeRun: the inputs that count
// for the output scope are those the tool started with; replacing a staged
// input during the run does not widen it.
func TestExecuteWithCWLTool_OutputScopeFixedBeforeRun(t *testing.T) {
	ext := t.TempDir()
	extFile := filepath.Join(ext, "data.txt")
	writeOut(t, extFile, "outside")
	in := filepath.Join(t.TempDir(), "in.txt")
	writeOut(t, in, "input")
	tool := map[string]any{
		"class": "CommandLineTool", "cwlVersion": "v1.2",
		"requirements": map[string]any{
			"InitialWorkDirRequirement": map[string]any{"listing": []any{"$(inputs.f)"}},
		},
		"baseCommand": []any{"sh", "-c", "rm -f in.txt && ln -s " + ext + " in.txt && mkdir d && ln -s " + extFile + " d/x"},
		"inputs":      map[string]any{"f": map[string]any{"type": "File"}},
		"outputs": map[string]any{"o": map[string]any{"type": "Directory",
			"outputBinding": map[string]any{"glob": "d", "loadListing": "no_listing"}}},
	}
	var logs bytes.Buffer
	w := newCWLTestWorker(t, "", &logs)
	w.containerRuntime = "none"
	stage := t.TempDir()
	w.stageOut = "file://" + stage
	w.stager = staging.NewFileStager(w.stageOut)
	job := map[string]any{"f": map[string]any{"class": "File", "path": in, "location": "file://" + in}}
	res := runCWLTask(t, w, &model.Task{ID: "task_sc", Job: job, Tool: tool})
	if res.State != model.TaskStateFailed {
		t.Fatalf("state=%q outputs=%v stderr=%s", res.State, res.Outputs, res.Stderr)
	}
	if !strings.Contains(res.Stderr, "resolves outside") {
		t.Errorf("stderr = %q", res.Stderr)
	}
	if entries, _ := os.ReadDir(stage); len(entries) != 0 {
		t.Fatalf("staged: %v", entries)
	}
}
