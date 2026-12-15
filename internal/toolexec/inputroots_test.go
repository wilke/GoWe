//go:build unix

package toolexec

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckInputPath(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{root, outside, filepath.Join(root, "sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(root, "in.txt"), filepath.Join(outside, "secret.txt")} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linkdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "in.txt"), filepath.Join(outside, "back.txt")); err != nil {
		t.Fatal(err)
	}
	// A link to a directory below outside, and one to a directory below
	// root: ".." after them leads to their target's parent.
	if err := os.MkdirAll(filepath.Join(outside, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "deep"), filepath.Join(root, "deeplink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "sub"), filepath.Join(root, "sublink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "absent"), filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	roots := NewInputRoots(root)
	sep := string(filepath.Separator)

	tests := []struct {
		name string
		path string
		ok   bool
	}{
		{"file below root", filepath.Join(root, "in.txt"), true},
		{"root itself", root, true},
		{"directory below root", filepath.Join(root, "sub"), true},
		{"missing below root", filepath.Join(root, "missing.txt"), true},
		{"outside", filepath.Join(outside, "secret.txt"), false},
		{"missing outside", filepath.Join(outside, "missing.txt"), false},
		{"dot-dot out of root", filepath.Join(root, "..", "outside", "secret.txt"), false},
		{"sibling with root as prefix", root + "x", false},
		{"symlink below root leaving it", filepath.Join(root, "link.txt"), false},
		{"through a linked directory", filepath.Join(root, "linkdir", "secret.txt"), false},
		{"symlink outside into root", filepath.Join(outside, "back.txt"), true},
		// Not cleaned lexically: the link is followed before "..".
		{"link then dot-dot, existing leaf", root + sep + "deeplink" + sep + ".." + sep + "secret.txt", false},
		{"link then dot-dot, missing leaf", root + sep + "deeplink" + sep + ".." + sep + "missing.txt", false},
		{"link then dot-dot, missing leaf below a missing dir", root + sep + "deeplink" + sep + ".." + sep + "new" + sep + "x.txt", false},
		{"link then dot-dot staying in root", root + sep + "sublink" + sep + ".." + sep + "in.txt", true},
		{"link then dot-dot staying in root, missing leaf", root + sep + "sublink" + sep + ".." + sep + "missing.txt", true},
		{"dot-dot after a missing element", root + sep + "missing" + sep + ".." + sep + "in.txt", false},
		{"dangling link below root", filepath.Join(root, "dangling"), false},
		{"below a dangling link", filepath.Join(root, "dangling", "x.txt"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckInputPath(tt.path, roots)
			if (err == nil) != tt.ok {
				t.Fatalf("CheckInputPath(%s) = %v, want ok %v", tt.path, err, tt.ok)
			}
			if err != nil && (!errors.Is(err, ErrInputOutsideRoots) || !strings.Contains(err.Error(), "--input-root")) {
				t.Errorf("error %q must wrap ErrInputOutsideRoots and name --input-root", err)
			}
		})
	}
	if err := CheckInputPath(filepath.Join(outside, "secret.txt"), nil); err != nil {
		t.Errorf("no roots: %v", err)
	}
}

// TestContainerLaunch_InputOutsideRootsRefused checks that an input file
// outside Options.InputRoots is never mounted, and one inside is.
func TestContainerLaunch_InputOutsideRootsRefused(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "data.txt")
	inside := filepath.Join(root, "data.txt")
	for _, f := range []string{outside, inside} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, rt := range []struct {
		bin  string
		mode ExecutionMode
	}{{"apptainer", ModeApptainer}, {"docker", ModeDocker}} {
		t.Run(rt.bin, func(t *testing.T) {
			err := launchRefused(t, rt.bin, rt.mode, func(o *Options) {
				o.InputRoots = NewInputRoots(root)
				o.Inputs = map[string]any{"f": map[string]any{"class": "File", "path": outside}}
			})
			if !errors.Is(err, ErrInputOutsideRoots) {
				t.Errorf("err = %v, want ErrInputOutsideRoots", err)
			}
		})
	}
	args, _ := runFakeApptainer(t, func(o *Options) {
		o.InputRoots = NewInputRoots(root)
		o.Inputs = map[string]any{"f": map[string]any{"class": "File", "path": inside}}
	})
	if !strings.Contains(strings.Join(args, " "), "destination="+inside) {
		t.Errorf("input below the roots not mounted: %q", args)
	}
}

// Per-process entries (/proc, /dev/fd, /dev/std*) mean something else to the
// container runtime a path is handed to: refused with roots, lexically and
// on the way, existing or not. A missing path must also be below a root by
// its lexical form.
func TestCheckInputPath_ProcessSpecificAndLexical(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{root, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	in := filepath.Join(root, "in.txt")
	if err := os.WriteFile(in, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/proc/self/cwd", filepath.Join(root, "proclink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(outside, "toroot")); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	t.Chdir(root)
	roots := NewInputRoots(root)
	for name, p := range map[string]string{
		"proc cwd, missing leaf":                         "/proc/self/cwd/missing.txt",
		"proc cwd, existing leaf":                        "/proc/self/cwd/in.txt",
		"proc fd naming a file in a root":                fmt.Sprintf("/proc/self/fd/%d", f.Fd()),
		"dev fd":                                         fmt.Sprintf("/dev/fd/%d", f.Fd()),
		"dev stdin":                                      "/dev/stdin",
		"link in a root to proc, missing":                filepath.Join(root, "proclink", "missing.txt"),
		"link in a root to proc, existing":               filepath.Join(root, "proclink", "in.txt"),
		"missing, resolved inside but lexically outside": filepath.Join(outside, "toroot", "missing.txt"),
	} {
		t.Run(name, func(t *testing.T) {
			if err := CheckInputPath(p, roots); !errors.Is(err, ErrInputOutsideRoots) {
				t.Fatalf("CheckInputPath(%s) = %v, want the input-root refusal", p, err)
			}
		})
	}
	// Existing through a link outside into a root: judged by its real path.
	if err := CheckInputPath(filepath.Join(outside, "toroot", "in.txt"), roots); err != nil {
		t.Errorf("existing file reached through a link into a root: %v", err)
	}
}

// A path that cannot be resolved for another reason than a missing entry
// is reported with that reason, not as outside the roots.
func TestCheckInputPath_PermissionError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	err := CheckInputPath(filepath.Join(locked, "x.txt"), NewInputRoots(root))
	if err == nil || errors.Is(err, ErrInputOutsideRoots) || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("err = %v, want a permission error that is not the outside-roots refusal", err)
	}
}

// A job path with a symlink before ".." is judged where it leads, for an
// existing and a missing leaf (CheckJobInputs, the worker's job check).
func TestCheckJobInputs_LinkThenDotDot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(outside, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "x.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "deep"), filepath.Join(root, "lnk")); err != nil {
		t.Fatal(err)
	}
	roots := NewInputRoots(root)
	for _, leaf := range []string{"x.txt", "missing.txt"} {
		p := root + "/lnk/../" + leaf
		for name, v := range map[string]any{
			"path":     map[string]any{"class": "File", "path": p},
			"location": map[string]any{"class": "File", "location": "file://" + p},
		} {
			t.Run(leaf+" "+name, func(t *testing.T) {
				if err := CheckJobInputs("f", v, roots); !errors.Is(err, ErrInputOutsideRoots) {
					t.Fatalf("err = %v, want the input-root refusal", err)
				}
			})
		}
	}
}

func TestCheckLocalInputs(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	roots := NewInputRoots(root)
	in := filepath.Join(root, "a.txt")
	out := filepath.Join(outside, "b.txt")
	tests := []struct {
		name string
		v    any
		ok   bool
	}{
		{"file path inside", map[string]any{"class": "File", "path": in}, true},
		{"file location inside", map[string]any{"class": "File", "location": "file://" + in}, true},
		{"remote location", map[string]any{"class": "File", "location": "https://example.org/b.txt"}, true},
		{"literal", map[string]any{"class": "File", "location": "_:lit", "contents": "x"}, true},
		{"file path outside", map[string]any{"class": "File", "path": out}, false},
		{"file location outside", map[string]any{"class": "File", "location": "file://" + out}, false},
		{"secondary file outside", map[string]any{"class": "File", "path": in,
			"secondaryFiles": []any{map[string]any{"class": "File", "path": out}}}, false},
		{"listing entry outside", map[string]any{"class": "Directory", "basename": "d",
			"listing": []any{map[string]any{"class": "File", "location": out}}}, false},
		{"listing entry without class outside", map[string]any{"class": "Directory", "basename": "d",
			"listing": []any{map[string]any{"path": out, "basename": "x"}}}, false},
		{"nested listing entry without class outside", map[string]any{"class": "Directory", "basename": "d",
			"listing": []any{map[string]any{"basename": "e", "listing": []any{map[string]any{"location": "file://" + out}}}}}, false},
		{"secondary file without class outside", map[string]any{"class": "File", "path": in,
			"secondaryFiles": []any{map[string]any{"class": "file", "path": out}}}, false},
		{"record field named path", map[string]any{"path": out, "listing": []any{map[string]any{"path": out}}}, true},
		{"record field outside", map[string]any{"r": []any{map[string]any{"class": "Directory", "path": outside}}}, false},
		{"relative path below base", map[string]any{"class": "File", "path": "a.txt"}, true},
		{"relative path leaving base", map[string]any{"class": "File", "path": "../" + filepath.Base(outside) + "/b.txt"}, false},
		// Locations are read in every local form iwdr.LocationPaths gives
		// (the task scope and output checks use the same forms).
		{"percent-encoded .. leaving the root", map[string]any{"class": "File",
			"location": "file://" + root + "/%2E%2E/" + filepath.Base(outside) + "/b.txt"}, filepath.Dir(root) != filepath.Dir(outside)},
		{"file://localhost inside", map[string]any{"class": "File", "location": "file://localhost" + in}, true},
		{"FILE:// in upper case outside", map[string]any{"class": "File", "location": "FILE://" + out}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckLocalInputs("x", tt.v, roots, root)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok %v", err, tt.ok)
			}
			if err != nil && (!errors.Is(err, ErrInputOutsideRoots) || !strings.HasPrefix(err.Error(), "input x")) {
				t.Errorf("error %q must name the input and wrap ErrInputOutsideRoots", err)
			}
			if err := CheckLocalInputs("x", tt.v, nil, root); err != nil {
				t.Errorf("no roots: %v", err)
			}
		})
	}
}
