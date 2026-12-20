package toolexec

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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

// A path that is an ancestor of the cache (it would expose the cache when
// mounted or copied) is refused like one below it, lexically and through a
// link, with or without an allow-list; without deny entries nothing changes.
func TestCheckInputPath_DenyRootAncestors(t *testing.T) {
	base := t.TempDir()
	cache := filepath.Join(base, "parent", "cache")
	sibling := filepath.Join(base, "parent", "sibling")
	for _, d := range []string{cache, sibling} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	linkToParent := filepath.Join(base, "link-to-parent")
	if err := os.Symlink(filepath.Join(base, "parent"), linkToParent); err != nil {
		t.Fatal(err)
	}
	denyOnly := DenyRoots(cache)
	withAllow := append(NewInputRoots(base), DenyRoots(cache)...)
	tests := []struct {
		name   string
		path   string
		roots  []string
		refuse bool
	}{
		{"root dir", "/", denyOnly, true},
		{"the cache's parent", filepath.Join(base, "parent"), denyOnly, true},
		{"the cache's parent with a trailing slash", filepath.Join(base, "parent") + "/", denyOnly, true},
		{"a link to the cache's parent", linkToParent, denyOnly, true},
		{"the cache's parent below an allowed root", filepath.Join(base, "parent"), withAllow, true},
		{"a sibling of the cache", sibling, denyOnly, false},
		{"a sibling below an allowed root", sibling, withAllow, false},
		{"no deny entries: root dir", "/", nil, false},
		{"no deny entries: an allowed ancestor", filepath.Join(base, "parent"), NewInputRoots(base), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckInputPath(tc.path, tc.roots)
			if tc.refuse != (err != nil) {
				t.Fatalf("err = %v, refuse = %v", err, tc.refuse)
			}
		})
	}
	// A Directory job input that contains the cache.
	job := map[string]any{"class": "Directory", "location": "file://" + filepath.Join(base, "parent")}
	if err := CheckJobInputs("in", job, denyOnly); err == nil {
		t.Error("a Directory input containing the cache was accepted")
	}
}

// With deny entries only, a relative job path is checked against every
// directory a reader may resolve it in: the current directory and the
// tool's directory (CWLDir); without deny entries nothing is checked.
func TestCheckJobInputs_DenyRootsRelativePaths(t *testing.T) {
	base := t.TempDir()
	cache := filepath.Join(base, "cache")
	if err := os.MkdirAll(filepath.Join(cache, "abc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "abc", "image.sif"), []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	denyOnly := DenyRoots(cache)
	rel := map[string]any{"class": "File", "path": "abc/image.sif"}
	if err := CheckJobInputs("in", rel, denyOnly, cache); err == nil {
		t.Error("a relative path into the cache through the tool's directory was accepted")
	}
	if err := CheckJobInputs("in", rel, denyOnly, filepath.Join(base, "elsewhere")); err != nil {
		t.Errorf("a relative path elsewhere refused: %v", err)
	}
	if err := CheckJobInputs("in", rel, nil, cache); err != nil {
		t.Errorf("no roots: %v", err)
	}
	t.Chdir(cache)
	if err := CheckJobInputs("in", rel, denyOnly, ""); err == nil {
		t.Error("a relative path into the cache through the current directory was accepted")
	}
}

// ResolveLocalImage resolves a local image once: refused in the cache (by
// its path, through a link in --image-dir or below a link to the cache), in
// a task-writable directory (lexically or through a link), missing,
// dangling or not a regular file; otherwise its real path; registry
// references are returned unchanged.
func TestResolveLocalImage(t *testing.T) {
	base := t.TempDir()
	cache := filepath.Join(base, "cache")
	imageDir := filepath.Join(base, "images")
	workDir := filepath.Join(base, "work")
	bind := filepath.Join(base, "bind")
	dataset := filepath.Join(base, "datasets", "boltz")
	elsewhere := filepath.Join(base, "elsewhere")
	for _, d := range []string{filepath.Join(cache, "abc"), imageDir, filepath.Join(workDir, "task_a"), bind, dataset, elsewhere} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p string) string {
		t.Helper()
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	link := func(target, p string) string {
		t.Helper()
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	img := write(filepath.Join(cache, "abc", "image.sif"))
	own := write(filepath.Join(imageDir, "own.sif"))
	other := write(filepath.Join(elsewhere, "tool.sif"))
	inWork := write(filepath.Join(workDir, "task_a", "x.sif"))
	inBind := write(filepath.Join(bind, "x.sif"))
	inDataset := write(filepath.Join(dataset, "x.sif"))
	toCache := link(img, filepath.Join(imageDir, "private.sif"))
	toCacheDir := link(cache, filepath.Join(imageDir, "c"))
	toWork := link(inWork, filepath.Join(imageDir, "work.sif"))
	toOther := link(other, filepath.Join(imageDir, "other.sif"))
	dangling := link(filepath.Join(base, "gone.sif"), filepath.Join(imageDir, "dangling.sif"))
	if err := os.Mkdir(filepath.Join(imageDir, "dir.sif"), 0o755); err != nil {
		t.Fatal(err)
	}
	roots := DenyRoots(cache)
	writable := NewInputRoots(workDir, bind, dataset)
	tests := []struct {
		name  string
		image string
		want  string // "" = refused with wantErr
		err   string
	}{
		{"the cached image by path", img, "", "artifact cache"},
		{"a link in the image dir to the cache", toCache, "", "artifact cache"},
		{"below a link to the cache", filepath.Join(toCacheDir, "abc", "image.sif"), "", "artifact cache"},
		{"under the workdir", inWork, "", "tasks on this worker can write"},
		{"not yet under the workdir", filepath.Join(workDir, "task_a", "later.sif"), "", "does not exist"},
		{"a link in the image dir to the workdir", toWork, "", "tasks on this worker can write"},
		{"under an extra bind", inBind, "", "tasks on this worker can write"},
		{"under a dataset dir", inDataset, "", "tasks on this worker can write"},
		{"missing", filepath.Join(imageDir, "missing.sif"), "", "does not exist"},
		{"dangling link", dangling, "", "does not exist"},
		{"a directory", filepath.Join(imageDir, "dir.sif"), "", "not a regular file"},
		{"the operator's image", own, own, ""},
		{"a link in the image dir to elsewhere", toOther, other, ""},
		{"a registry reference", "docker://alpine:3", "docker://alpine:3", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveLocalImage(tc.image, "ref.sif", imageDir, roots, writable, NewRootIDs(roots, writable))
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want one containing %q", err, tc.err)
				}
				if tc.err == "does not exist" && !strings.Contains(err.Error(), "--image-dir") {
					t.Fatalf("err = %v, want it to name --image-dir", err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
