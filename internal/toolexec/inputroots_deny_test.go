package toolexec

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// DenyRoots entries refuse every path below their directory (lexically or
// through a link), with or without an allow-list; with them alone any
// other path passes, relative ones included.
func TestCheckInputPath_DenyRoots(t *testing.T) {
	base := t.TempDir()
	cache := filepath.Join(base, "cache")
	other := filepath.Join(base, "data")
	for _, d := range []string{filepath.Join(cache, "abc"), other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	img := filepath.Join(cache, "abc", "image.sif")
	if err := os.WriteFile(img, []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(other, "link.sif")
	if err := os.Symlink(img, link); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(other, "plain.txt")
	if err := os.WriteFile(plain, []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	denyOnly := DenyRoots(cache)
	withAllow := append(NewInputRoots(other), DenyRoots(cache)...)

	tests := []struct {
		name   string
		path   string
		roots  []string
		refuse bool
	}{
		{"deny only: the cached image", img, denyOnly, true},
		{"deny only: the cache dir", cache, denyOnly, true},
		{"deny only: a link into the cache", link, denyOnly, true},
		{"deny only: a missing path below the cache", filepath.Join(cache, "new", "x"), denyOnly, true},
		{"deny only: another file", plain, denyOnly, false},
		{"deny only: elsewhere entirely", "/etc/hostname", denyOnly, false},
		{"allow-list: a link into the cache below an allowed root", link, withAllow, true},
		{"allow-list: another file", plain, withAllow, false},
		{"allow-list: outside", "/etc/hostname", withAllow, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckInputPath(tc.path, tc.roots)
			if tc.refuse != (err != nil) {
				t.Fatalf("err = %v, refuse = %v", err, tc.refuse)
			}
			if err != nil && !errors.Is(err, ErrInputOutsideRoots) {
				t.Errorf("err = %v, want ErrInputOutsideRoots", err)
			}
		})
	}

	// A job with deny entries only accepts a relative local path (no
	// allow-list) and refuses one in the cache.
	job := map[string]any{"class": "File", "path": "relative.txt"}
	if err := CheckJobInputs("in", job, denyOnly); err != nil {
		t.Errorf("relative path refused with deny entries only: %v", err)
	}
	job = map[string]any{"class": "File", "location": "file://" + img}
	if err := CheckJobInputs("in", job, denyOnly); err == nil {
		t.Error("job input in the cache accepted")
	}
}
