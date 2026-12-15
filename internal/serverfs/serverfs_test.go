package serverfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fixture: root holding sub/in.txt ("inside"), a FIFO and symlinks in and
// out; outsideDir holding secret.txt.
type fixture struct {
	root, outsideDir, outside, inside                string
	absOut, relOut, dirOut, absIn, relIn, fifo, dead string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	f := fixture{root: t.TempDir(), outsideDir: t.TempDir()}
	f.outside = filepath.Join(f.outsideDir, "secret.txt")
	writeFile(t, f.outside, "secret")
	f.inside = filepath.Join(f.root, "sub", "in.txt")
	if err := os.MkdirAll(filepath.Dir(f.inside), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.inside, "inside")
	link := func(target, name string) string {
		t.Helper()
		p := filepath.Join(f.root, name)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	f.absOut = link(f.outside, "abs-out")
	f.relOut = link(filepath.Join("..", filepath.Base(f.outsideDir), "secret.txt"), "rel-out")
	f.dirOut = link(f.outsideDir, "dir-out")
	f.absIn = link(f.inside, "abs-in")
	f.relIn = link(filepath.Join("sub", "in.txt"), "rel-in")
	f.dead = link(filepath.Join(f.outsideDir, "no-such-file"), "dead-out")
	f.fifo = filepath.Join(f.root, "fifo")
	if err := syscall.Mkfifo(f.fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestConfinedOpen(t *testing.T) {
	f := newFixture(t)
	p := Confined(f.root)
	const refused, missing = "refused", "missing"
	for _, tc := range []struct {
		name, path string
		want       string // file content, refused or missing
	}{
		{"below the root", f.inside, "inside"},
		{"file:// location below the root", "file://" + f.inside, "inside"},
		{"absolute symlink to a file below the root", f.absIn, "inside"},
		{"relative symlink to a file below the root", f.relIn, "inside"},
		{"outside the root", f.outside, refused},
		{"missing outside the root", filepath.Join(f.outsideDir, "nope"), refused},
		{"dot-dot out of the root", filepath.Join(f.root, "..", filepath.Base(f.outsideDir), "secret.txt"), refused},
		{"absolute symlink out of the root", f.absOut, refused},
		{"relative symlink out of the root", f.relOut, refused},
		{"symlinked directory out of the root", filepath.Join(f.dirOut, "secret.txt"), refused},
		{"symlink out of the root to a missing file", f.dead, refused},
		{"the root itself", f.root, refused},
		{"a directory below the root", filepath.Dir(f.inside), refused},
		{"a FIFO below the root (does not block)", f.fifo, refused},
		{"relative path", "sub/in.txt", refused},
		{"missing file below the root", filepath.Join(f.root, "missing"), missing},
		{"missing directory below the root", filepath.Join(f.root, "nodir", "x"), missing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fh, err := p.Open(tc.path)
			switch tc.want {
			case refused:
				if err != ErrNotPermitted {
					t.Errorf("Open = %v, want exactly ErrNotPermitted", err)
				}
			case missing:
				if !errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNotPermitted) {
					t.Errorf("Open = %v, want not found", err)
				}
			default:
				if err != nil {
					t.Fatalf("Open = %v", err)
				}
				defer fh.Close()
				data, _ := io.ReadAll(fh)
				if string(data) != tc.want {
					t.Errorf("content = %q, want %q", data, tc.want)
				}
			}
		})
	}

	t.Run("another scheme is not a local file, not a refusal", func(t *testing.T) {
		if _, err := p.Open("shock://host/node/abc"); err == nil || errors.Is(err, ErrNotPermitted) {
			t.Errorf("Open = %v, want a plain error", err)
		}
	})
	t.Run("nil policy allows nothing", func(t *testing.T) {
		var none *Policy
		if _, err := none.Open(f.inside); err != ErrNotPermitted {
			t.Errorf("Open = %v, want ErrNotPermitted", err)
		}
	})
	t.Run("a root given through a symlink", func(t *testing.T) {
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(f.root, alias); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{filepath.Join(alias, "sub", "in.txt"), f.inside} {
			if _, err := Confined(alias).ReadLimited(path, 100); err != nil {
				t.Errorf("Read(%s) = %v", path, err)
			}
		}
	})
	t.Run("unrestricted: a FIFO is refused, without blocking", func(t *testing.T) {
		if _, err := Unrestricted().Open(f.fifo); err != ErrNotPermitted {
			t.Errorf("Open = %v, want ErrNotPermitted", err)
		}
	})
}

func TestConfinedStatAndReadDir(t *testing.T) {
	f := newFixture(t)
	p := Confined(f.root)
	if info, err := p.Stat(f.inside); err != nil || info.Size() != int64(len("inside")) {
		t.Errorf("Stat(inside) = %v, %v", info, err)
	}
	if info, err := p.Stat(filepath.Dir(f.inside)); err != nil || !info.IsDir() {
		t.Errorf("Stat(dir) = %v, %v", info, err)
	}
	for _, path := range []string{f.outside, f.absOut, f.fifo} {
		if _, err := p.Stat(path); err != ErrNotPermitted {
			t.Errorf("Stat(%s) = %v, want ErrNotPermitted", path, err)
		}
	}
	entries, err := p.ReadDir(filepath.Dir(f.inside))
	if err != nil || len(entries) != 1 || entries[0].Name() != "in.txt" {
		t.Errorf("ReadDir(sub) = %v, %v", entries, err)
	}
	for _, path := range []string{f.outsideDir, f.dirOut, f.inside} {
		if _, err := p.ReadDir(path); err != ErrNotPermitted {
			t.Errorf("ReadDir(%s) = %v, want ErrNotPermitted", path, err)
		}
	}
}

// The read limit, not the reported size, bounds what is read.
func TestReadLimited(t *testing.T) {
	if _, err := os.Stat("/dev/zero"); err == nil {
		// Only regular files are read, also unrestricted (the workers'
		// loadContents): a device or FIFO cannot hold the reader.
		if _, err := Unrestricted().ReadLimited("/dev/zero", 10); err == nil {
			t.Error("unrestricted ReadLimited(/dev/zero) = nil, want an error")
		}
		if _, err := Confined("/dev").ReadLimited("/dev/zero", 10); err != ErrNotPermitted {
			t.Errorf("confined ReadLimited(/dev/zero) = %v, want ErrNotPermitted", err)
		}
		if _, err := Unrestricted().Open("/dev/zero"); err != ErrNotPermitted {
			t.Errorf("Open(/dev/zero) = %v, want ErrNotPermitted", err)
		}
	}
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Unrestricted().ReadLimited(fifo, 10); err == nil {
		t.Error("unrestricted ReadLimited(fifo) = nil, want an error (and no hang)")
	}
	big := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(big, make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if data, err := Unrestricted().ReadLimited(big, 11); err != nil || len(data) != 11 {
		t.Errorf("ReadLimited(big, 11) = %d bytes, %v", len(data), err)
	}
	if _, err := os.Stat("/proc/self/status"); err == nil {
		data, err := Confined("/proc").ReadLimited("/proc/self/status", 1<<20)
		if err != nil || len(data) == 0 {
			t.Errorf("ReadLimited(/proc/self/status) = %d bytes, %v", len(data), err)
		}
	}
}
