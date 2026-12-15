package executor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/pkg/model"
)

// A file literal of a tool run by the local executor is written below the
// submission's private literal directory, not to a directory shared by
// every submission.
func TestLocalExecutor_FileLiteralInSubmissionDir(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	e := NewLocalExecutor(t.TempDir(), newTestLogger())
	task := &model.Task{
		ID:           "task_literal",
		SubmissionID: "sub_literal",
		Tool: map[string]any{
			"class":       "CommandLineTool",
			"baseCommand": []any{"sh", "-c", "echo \"$0\"; cat \"$0\""},
			"inputs": map[string]any{
				"f": map[string]any{
					"type":         "File",
					"default":      map[string]any{"class": "File", "basename": "lit.txt", "contents": "literal-body"},
					"inputBinding": map[string]any{"position": 1},
				},
			},
			"outputs": map[string]any{},
		},
		Job:       map[string]any{},
		CreatedAt: time.Now(),
	}
	if _, err := e.Submit(context.Background(), task); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if !strings.Contains(task.Stdout, "literal-body") {
		t.Fatalf("Stdout = %q, want the literal's contents", task.Stdout)
	}
	path := strings.TrimSpace(strings.SplitN(task.Stdout, "\n", 2)[0])
	if want := serverfs.LiteralRoot("sub_literal") + string(filepath.Separator); !strings.HasPrefix(path, want) {
		t.Errorf("literal written to %q, want below %s", path, want)
	}
	if _, err := os.Stat(filepath.Join(os.TempDir(), "cwl-literals")); err == nil {
		t.Error("the shared literal directory was used")
	}
	for _, d := range []string{serverfs.LiteralParent(), serverfs.LiteralRoot("sub_literal")} {
		if info, err := os.Stat(d); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, want a 0700 directory", d, err)
		}
	}
}
