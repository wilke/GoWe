package exprtool

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/me/gowe/internal/loadcontents"
	"github.com/me/gowe/pkg/cwl"
)

// An ExpressionTool input's loadContents reads only the files the policy
// allows; a File it may not read fails the evaluation.
func TestExecute_LoadContentsPolicy(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "in.txt")
	if err := os.WriteFile(inside, []byte("inside-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	tool := &cwl.ExpressionTool{
		Inputs:     map[string]cwl.ToolInputParam{"f": {Type: "File", LoadContents: true}},
		Expression: "${return {'out': inputs.f.contents};}",
	}
	run := func(path string, files *loadcontents.Policy) (map[string]any, error) {
		return Execute(tool, map[string]any{"f": map[string]any{"class": "File", "path": path}},
			ExecuteOptions{Files: files})
	}

	if out, err := run(inside, loadcontents.Confined(root)); err != nil || out["out"] != "inside-ok" {
		t.Errorf("below the root: %v, %v; want inside-ok", out, err)
	}
	out, err := run(outside, loadcontents.Confined(root))
	if !errors.Is(err, loadcontents.ErrNotPermitted) {
		t.Errorf("outside the root: %v, %v; want ErrNotPermitted", out, err)
	}
	if _, err := run(outside, nil); !errors.Is(err, loadcontents.ErrNotPermitted) {
		t.Errorf("no policy: %v, want ErrNotPermitted", err)
	}
	if out, err := run(outside, loadcontents.Unrestricted()); err != nil || out["out"] != "secret" {
		t.Errorf("unrestricted (standalone runner): %v, %v; want secret", out, err)
	}
}
