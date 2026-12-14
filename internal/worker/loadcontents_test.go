package worker

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/me/gowe/internal/loadcontents"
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

	// A server-side mark is removed from every input before the tool runs.
	marked := map[string]any{"m": map[string]any{"class": "File", "path": a, loadcontents.UnavailableKey: true}}
	if err := loadJobContents(marked, []string{"m"}, ""); err != nil {
		t.Fatal(err)
	}
	if m := marked["m"].(map[string]any); loadcontents.IsUnavailable(m) || m["contents"] != "from-a" {
		t.Errorf("m = %v, want contents and no mark", m)
	}

	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := loadJobContents(map[string]any{"p": file(fifo)}, []string{"p"}, ""); err == nil {
		t.Error("FIFO input: err = nil, want an error (and no hang)")
	}

	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, make([]byte, 64*1024+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := loadJobContents(map[string]any{"b": file(big)}, []string{"b"}, ""); err == nil || !strings.Contains(err.Error(), "input b") {
		t.Errorf("file over the limit: err = %v, want an error naming the input", err)
	}
}
