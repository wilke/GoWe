package loadcontents

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestConfinedRead(t *testing.T) {
	root := t.TempDir()
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "secret.txt")
	writeFile(t, outside, "secret")
	inside := filepath.Join(root, "sub", "in.txt")
	if err := os.MkdirAll(filepath.Dir(inside), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, inside, "inside")
	mustLink := func(target, name string) string {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	absOut := mustLink(outside, "abs-out")
	relOut := mustLink(filepath.Join("..", filepath.Base(outsideDir), "secret.txt"), "rel-out")
	dirOut := mustLink(outsideDir, "dir-out")
	absIn := mustLink(inside, "abs-in")
	relIn := mustLink(filepath.Join("sub", "in.txt"), "rel-in")
	fifo := filepath.Join(root, "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}

	p := Confined(root)
	for _, tc := range []struct {
		name, path string
		want       string // "" = ErrNotPermitted
	}{
		{"below the root", inside, "inside"},
		{"file:// location below the root", "file://" + inside, "inside"},
		{"absolute symlink to a file below the root", absIn, "inside"},
		{"relative symlink to a file below the root", relIn, "inside"},
		{"outside the root", outside, ""},
		{"dot-dot out of the root", filepath.Join(root, "..", filepath.Base(outsideDir), "secret.txt"), ""},
		{"absolute symlink out of the root", absOut, ""},
		{"relative symlink out of the root", relOut, ""},
		{"symlinked directory out of the root", filepath.Join(dirOut, "secret.txt"), ""},
		{"the root itself", root, ""},
		{"a FIFO below the root (does not block)", fifo, ""},
		{"relative path", "sub/in.txt", ""},
		{"missing file below the root", filepath.Join(root, "missing"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := p.Read(tc.path)
			if tc.want == "" {
				if !errors.Is(err, ErrNotPermitted) {
					t.Errorf("Read = %q, %v; want ErrNotPermitted", data, err)
				}
				return
			}
			if err != nil || string(data) != tc.want {
				t.Errorf("Read = %q, %v; want %q", data, err, tc.want)
			}
		})
	}

	t.Run("another scheme is not a local file, not a refusal", func(t *testing.T) {
		if _, err := p.Read("shock://host/node/abc"); err == nil || errors.Is(err, ErrNotPermitted) {
			t.Errorf("Read = %v, want a plain error", err)
		}
	})
	t.Run("nil policy reads nothing", func(t *testing.T) {
		var none *Policy
		if _, err := none.Read(inside); !errors.Is(err, ErrNotPermitted) {
			t.Errorf("Read = %v, want ErrNotPermitted", err)
		}
	})
	t.Run("a root given through a symlink", func(t *testing.T) {
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(root, alias); err != nil {
			t.Fatal(err)
		}
		q := Confined(alias)
		for _, path := range []string{filepath.Join(alias, "sub", "in.txt"), inside} {
			if data, err := q.Read(path); err != nil || string(data) != "inside" {
				t.Errorf("Read(%s) = %q, %v; want inside", path, data, err)
			}
		}
	})
}

// The read limit, not the reported size, bounds what is read: a file over
// the limit yields MaxSize+1 bytes; a source whose reported size is 0 (a
// device, a /proc file) is read only up to the limit.
func TestReadLimit(t *testing.T) {
	root := t.TempDir()
	big := filepath.Join(root, "big")
	writeFile(t, big, strings.Repeat("x", MaxSize+100))

	for name, p := range map[string]*Policy{"confined": Confined(root), "unrestricted": Unrestricted()} {
		data, err := p.Read(big)
		if err != nil || len(data) != MaxSize+1 {
			t.Errorf("%s: Read(big) = %d bytes, %v; want %d", name, len(data), err, MaxSize+1)
		}
		if _, err := p.Process(map[string]any{"class": "File", "path": big}, ""); err == nil || !strings.Contains(err.Error(), "exceeds 64KB limit") {
			t.Errorf("%s: Process(big) = %v, want the 64KB limit error", name, err)
		}
	}

	if _, err := os.Stat("/dev/zero"); err == nil {
		data, err := Unrestricted().Read("/dev/zero")
		if err != nil || len(data) != MaxSize+1 {
			t.Errorf("Read(/dev/zero) = %d bytes, %v; want %d", len(data), err, MaxSize+1)
		}
		if _, err := Process(map[string]any{"class": "File", "path": "/dev/zero"}, ""); err == nil {
			t.Error("Process(/dev/zero) must fail the 64KB limit, not read without end")
		}
		// A device is not a regular file: never read under a confined
		// policy, even through a symlink below the root.
		link := filepath.Join(root, "zero")
		if err := os.Symlink("/dev/zero", link); err != nil {
			t.Fatal(err)
		}
		if _, err := Confined(root, "/dev").Read("/dev/zero"); !errors.Is(err, ErrNotPermitted) {
			t.Errorf("confined Read(/dev/zero) = %v, want ErrNotPermitted", err)
		}
		if _, err := Confined(root).Read(link); !errors.Is(err, ErrNotPermitted) {
			t.Errorf("confined Read(link to /dev/zero) = %v, want ErrNotPermitted", err)
		}
	}
	if _, err := os.Stat("/proc/self/status"); err == nil {
		data, err := Confined("/proc").Read("/proc/self/status")
		if err != nil || len(data) == 0 || len(data) > MaxSize+1 {
			t.Errorf("Read(/proc/self/status) = %d bytes, %v; want its content within the limit", len(data), err)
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
}
