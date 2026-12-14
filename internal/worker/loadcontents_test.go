package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The worker loads the contents of exactly the inputs the server left to
// it (RuntimeHints.LoadContentsInputs); other inputs are untouched.
func TestLoadJobContents(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(a, []byte("from-a"), 0o644); err != nil {
		t.Fatal(err)
	}
	file := func(p string) map[string]any { return map[string]any{"class": "File", "path": p} }
	job := map[string]any{"f": file(a), "g": file(a), "list": []any{file(a)}}
	if err := loadJobContents(job, []string{"f", "list", "missing"}, ""); err != nil {
		t.Fatal(err)
	}
	if got := job["f"].(map[string]any)["contents"]; got != "from-a" {
		t.Errorf("f contents = %v, want from-a", got)
	}
	if got := job["list"].([]any)[0].(map[string]any)["contents"]; got != "from-a" {
		t.Errorf("list[0] contents = %v, want from-a", got)
	}
	if _, ok := job["g"].(map[string]any)["contents"]; ok {
		t.Error("g was not named but got contents")
	}

	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, make([]byte, 64*1024+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := loadJobContents(map[string]any{"b": file(big)}, []string{"b"}, ""); err == nil || !strings.Contains(err.Error(), "input b") {
		t.Errorf("file over the limit: err = %v, want an error naming the input", err)
	}
}
