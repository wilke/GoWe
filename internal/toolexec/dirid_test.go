//go:build unix

package toolexec

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A cache or writable root reached under a name the path checks do not
// match (here: the directory renamed after its identity was taken, as a
// bind-mount alias would present it) is refused by its (device, inode).
func TestResolveLocalImage_RootIdentity(t *testing.T) {
	for _, kind := range []string{"writable", "cache"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "root")
			if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			var roots, writable []string
			want := ErrImageInWritableDir
			if kind == "cache" {
				roots, want = DenyRoots(root), ErrImageInCache
			} else {
				writable = NewInputRoots(root)
			}
			ids := NewRootIDs(roots, writable)
			alias := filepath.Join(base, "alias")
			if err := os.Rename(root, alias); err != nil {
				t.Fatal(err)
			}
			img := filepath.Join(alias, "sub", "x.sif")
			if err := os.WriteFile(img, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := ResolveLocalImage(img, "x.sif", "", roots, writable, RootIDs{}); err != nil {
				t.Fatalf("path checks alone: %v (the test needs a path they do not match)", err)
			}
			if _, err := ResolveLocalImage(img, "x.sif", "", roots, writable, ids); !errors.Is(err, want) {
				t.Fatalf("err = %v, want %v", err, want)
			}
		})
	}
	t.Run("unrelated image passes", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "root")
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		writable := NewInputRoots(root)
		img := filepath.Join(base, "x.sif")
		if err := os.WriteFile(img, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got, err := ResolveLocalImage(img, "x.sif", "", nil, writable, NewRootIDs(nil, writable)); err != nil || got != img {
			t.Fatalf("got %q, %v", got, err)
		}
	})
}
