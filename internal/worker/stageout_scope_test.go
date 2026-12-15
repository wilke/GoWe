package worker

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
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
			want:      "symbolic link that resolves outside",
			permanent: true,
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
