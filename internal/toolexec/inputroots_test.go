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
