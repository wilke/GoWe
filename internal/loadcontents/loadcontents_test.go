package loadcontents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/serverfs"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The read limit, not the reported size, bounds what is read: a file over
// the limit fails; a source whose reported size is 0 (a device) is read only
// up to the limit and fails too.
func TestReadLimit(t *testing.T) {
	root := t.TempDir()
	big := filepath.Join(root, "big")
	writeFile(t, big, strings.Repeat("x", MaxSize+100))

	for name, p := range map[string]*serverfs.Policy{"confined": serverfs.Confined(root), "unrestricted": serverfs.Unrestricted()} {
		data, err := Read(p, big)
		if err != nil || len(data) != MaxSize+1 {
			t.Errorf("%s: Read(big) = %d bytes, %v; want %d", name, len(data), err, MaxSize+1)
		}
		if _, err := ProcessWith(p, map[string]any{"class": "File", "path": big}, ""); err == nil || !strings.Contains(err.Error(), "exceeds 64KB limit") {
			t.Errorf("%s: Process(big) = %v, want the 64KB limit error", name, err)
		}
	}
	if _, err := os.Stat("/dev/zero"); err == nil {
		if _, err := Process(map[string]any{"class": "File", "path": "/dev/zero"}, ""); err == nil {
			t.Error("Process(/dev/zero) must fail the 64KB limit, not read without end")
		}
	}
}

// Process keeps reading any local file (the standalone runner, tool
// execution), relative paths against cwlDir included.
func TestProcessUnrestricted(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.txt"), "hello")
	got, err := Process([]any{map[string]any{"class": "File", "location": "a.txt"}}, dir)
	if err != nil {
		t.Fatal(err)
	}
	f := got.([]any)[0].(map[string]any)
	if f["contents"] != "hello" {
		t.Errorf("contents = %v, want hello", f["contents"])
	}
	if _, err := Process(map[string]any{"class": "File", "path": filepath.Join(dir, "missing")}, ""); err == nil || !strings.Contains(err.Error(), "stat file") {
		t.Errorf("missing file: err = %v, want stat error", err)
	}
	outside := filepath.Join(t.TempDir(), "o.txt")
	writeFile(t, outside, "o")
	if _, err := ProcessWith(serverfs.Confined(dir), map[string]any{"class": "File", "path": outside}, ""); err != serverfs.ErrNotPermitted {
		t.Errorf("confined, outside: err = %v, want ErrNotPermitted", err)
	}
}
