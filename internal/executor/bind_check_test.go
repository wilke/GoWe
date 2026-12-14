package executor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/me/gowe/pkg/model"
)

// TestLegacyBindPathsCheckedFirst checks that a legacy task's Directory
// input whose path a bind spec would split is refused before the directory
// is created or the runtime runs, and that an image starting with "-" is
// refused (Docker).
func TestLegacyBindPathsCheckedFirst(t *testing.T) {
	type submitter interface {
		Submit(context.Context, *model.Task) (string, error)
	}
	for name, mk := range map[string]func(dir string, r *mockRunner) submitter{
		"docker": func(dir string, r *mockRunner) submitter {
			return newDockerExecutorWithRunner(dir, newTestLogger(), r)
		},
		"apptainer": func(dir string, r *mockRunner) submitter {
			return newApptainerExecutorWithRunner(dir, newTestLogger(), r)
		},
	} {
		t.Run(name, func(t *testing.T) {
			odd := filepath.Join(t.TempDir(), "new:/etc")
			runner := &mockRunner{}
			task := &model.Task{ID: "task_bind", Inputs: map[string]any{
				"_base_command": []any{"true"},
				"_docker_image": "alpine",
				"d":             map[string]any{"class": "Directory", "location": "file://" + odd},
			}}
			if _, err := mk(t.TempDir(), runner).Submit(context.Background(), task); err == nil {
				t.Fatal("expected an error")
			}
			if _, err := os.Stat(filepath.Dir(odd) + "/new:"); err == nil {
				t.Error("directory created before the check")
			}
			if len(runner.calls) != 0 {
				t.Errorf("runtime called: %+v", runner.calls)
			}
		})
	}
	t.Run("docker image", func(t *testing.T) {
		runner := &mockRunner{}
		task := &model.Task{ID: "task_img", Inputs: map[string]any{
			"_base_command": []any{"true"},
			"_docker_image": "--privileged",
		}}
		e := newDockerExecutorWithRunner(t.TempDir(), newTestLogger(), runner)
		if _, err := e.Submit(context.Background(), task); err == nil {
			t.Fatal("expected an error")
		}
		if len(runner.calls) != 0 {
			t.Errorf("runtime called: %+v", runner.calls)
		}
	})
}
