//go:build unix

package toolexec

import (
	"errors"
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
	roots := NewInputRoots(root)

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
