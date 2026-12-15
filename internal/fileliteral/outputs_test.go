package fileliteral

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"

	"github.com/me/gowe/internal/serverfs"
)

// victimSetup makes a file and a directory outside the output directory and
// returns their paths plus the output directory.
func victimSetup(t *testing.T) (victimFile, victimDir, outDir string) {
	t.Helper()
	root := t.TempDir()
	victimFile = filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victimFile, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	victimDir = filepath.Join(root, "victimdir")
	if err := os.Mkdir(victimDir, 0755); err != nil {
		t.Fatal(err)
	}
	outDir = filepath.Join(root, "out")
	if err := os.Mkdir(outDir, 0755); err != nil {
		t.Fatal(err)
	}
	return victimFile, victimDir, outDir
}

// treeOutside lists every entry below root except those below outDir.
func treeOutside(t *testing.T, root, outDir string) []string {
	t.Helper()
	var names []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if p == outDir {
			return filepath.SkipDir
		}
		names = append(names, p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	return names
}

func TestMaterializeOutputs_StaysInOutputDir(t *testing.T) {
	cases := []struct {
		name  string
		value func(victimFile, victimDir string) any
		noErr bool // nothing is refused, but nothing reaches outside either
	}{
		{"link then literal of the same name", func(vf, _ string) any {
			return map[string]any{"class": "Directory", "basename": "d", "listing": []any{
				map[string]any{"class": "File", "path": vf, "basename": "x"},
				map[string]any{"class": "File", "contents": "pwned", "basename": "x"},
			}}
		}, false},
		{"link then directory of the same name", func(_, vd string) any {
			return map[string]any{"class": "Directory", "basename": "d", "listing": []any{
				map[string]any{"class": "File", "path": vd, "basename": "s"},
				map[string]any{"class": "Directory", "basename": "s", "listing": []any{
					map[string]any{"class": "File", "contents": "pwned", "basename": "new"},
				}},
			}}
		}, false},
		{"top-level link then directory of the same name", func(_, vd string) any {
			return []any{
				map[string]any{"class": "File", "path": vd, "basename": "s"},
				map[string]any{"class": "Directory", "basename": "s", "listing": []any{
					map[string]any{"class": "File", "contents": "pwned", "basename": "new"},
				}},
			}
		}, true},
		{"file and directory of the same name in one listing", func(_, _ string) any {
			return map[string]any{"class": "Directory", "basename": "d", "listing": []any{
				map[string]any{"class": "File", "contents": "a", "basename": "s"},
				map[string]any{"class": "Directory", "basename": "s", "listing": []any{}},
			}}
		}, false},
		{"literal ../ basename", func(_, _ string) any {
			return map[string]any{"class": "File", "contents": "pwned", "basename": "../victim.txt"}
		}, false},
		{"literal absolute basename", func(vf, _ string) any {
			return map[string]any{"class": "File", "contents": "pwned", "basename": vf}
		}, false},
		{"literal empty basename", func(_, _ string) any {
			return map[string]any{"class": "File", "contents": "pwned", "basename": ""}
		}, false},
		{"literal dot-dot basename", func(_, _ string) any {
			return map[string]any{"class": "File", "contents": "pwned", "basename": ".."}
		}, false},
		{"directory ../ basename", func(_, _ string) any {
			return map[string]any{"class": "Directory", "basename": "../victimdir", "listing": []any{
				map[string]any{"class": "File", "contents": "pwned", "basename": "new"},
			}}
		}, false},
		{"directory dot basename", func(_, _ string) any {
			return map[string]any{"class": "Directory", "basename": ".", "listing": []any{
				map[string]any{"class": "File", "contents": "pwned", "basename": "new"},
			}}
		}, false},
		{"listing link with ../ basename", func(vf, _ string) any {
			return map[string]any{"class": "Directory", "basename": "d", "listing": []any{
				map[string]any{"class": "File", "path": vf, "basename": "../../link"},
			}}
		}, false},
		{"nested listing literal with absolute basename", func(_, vd string) any {
			return map[string]any{"class": "Directory", "basename": "d", "listing": []any{
				map[string]any{"class": "Directory", "basename": "e", "listing": []any{
					map[string]any{"class": "File", "contents": "pwned", "basename": filepath.Join(vd, "new")},
				}},
			}}
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vf, vd, outDir := victimSetup(t)
			root := filepath.Dir(outDir)
			before := treeOutside(t, root, outDir)

			_, err := MaterializeOutputs(map[string]any{"out": tc.value(vf, vd)}, outDir, serverfs.Unrestricted())
			switch {
			case tc.noErr && err != nil:
				t.Errorf("unexpected error: %v", err)
			case !tc.noErr && err == nil:
				t.Error("expected an error")
			case err != nil && strings.Contains(err.Error(), outDir):
				t.Errorf("error names the output directory: %v", err)
			}
			if got, _ := os.ReadFile(vf); string(got) != "original" {
				t.Errorf("victim file changed: %q", got)
			}
			if entries, _ := os.ReadDir(vd); len(entries) != 0 {
				t.Errorf("victim directory gained entries: %v", entries)
			}
			after := treeOutside(t, root, outDir)
			if strings.Join(before, "\n") != strings.Join(after, "\n") {
				t.Errorf("entries outside the output directory changed:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

func TestMaterializeOutputs_Legitimate(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "existing.txt")
	if err := os.WriteFile(src, []byte("existing"), 0644); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(root, "out")
	if err := os.Mkdir(outDir, 0755); err != nil {
		t.Fatal(err)
	}

	outputs := map[string]any{
		"lit": map[string]any{"class": "File", "contents": "hello", "basename": "a.txt"},
		// Same basename as "lit" in another output: each gets its own dir.
		"lit2": map[string]any{"class": "File", "contents": "other", "basename": "a.txt"},
		"arr": []any{
			map[string]any{"class": "File", "contents": "1", "basename": "same.txt"},
			map[string]any{"class": "File", "contents": "2", "basename": "same.txt"},
		},
		"dir": map[string]any{"class": "Directory", "basename": "d", "listing": []any{
			map[string]any{"class": "File", "contents": "one", "basename": "one.txt"},
			map[string]any{"class": "File", "path": src, "basename": "linked.txt"},
			map[string]any{"class": "Directory", "basename": "sub", "listing": []any{
				map[string]any{"class": "File", "contents": "deep", "basename": "deep.txt"},
			}},
		}},
		"plain": "string value",
	}
	got, err := MaterializeOutputs(outputs, outDir, serverfs.Unrestricted())
	if err != nil {
		t.Fatalf("MaterializeOutputs: %v", err)
	}

	readUnder := func(p string) string {
		t.Helper()
		if !strings.HasPrefix(p, outDir+string(filepath.Separator)) {
			t.Fatalf("%s is not below the output directory", p)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	lit := got["lit"].(map[string]any)
	lit2 := got["lit2"].(map[string]any)
	if readUnder(lit["path"].(string)) != "hello" || readUnder(lit2["path"].(string)) != "other" {
		t.Errorf("literal contents wrong")
	}
	if filepath.Base(lit["path"].(string)) != "a.txt" || lit["path"] == lit2["path"] {
		t.Errorf("paths = %v, %v", lit["path"], lit2["path"])
	}
	arr := got["arr"].([]any)
	if readUnder(arr[0].(map[string]any)["path"].(string)) != "1" || readUnder(arr[1].(map[string]any)["path"].(string)) != "2" {
		t.Errorf("array literals wrong")
	}

	dir := got["dir"].(map[string]any)
	dirPath := dir["path"].(string)
	if readUnder(filepath.Join(dirPath, "one.txt")) != "one" {
		t.Errorf("one.txt wrong")
	}
	if readUnder(filepath.Join(dirPath, "linked.txt")) != "existing" {
		t.Errorf("linked.txt wrong")
	}
	if readUnder(filepath.Join(dirPath, "sub", "deep.txt")) != "deep" {
		t.Errorf("sub/deep.txt wrong")
	}
	if len(dir["listing"].([]any)) != 3 {
		t.Errorf("listing = %v", dir["listing"])
	}
	if got["plain"] != "string value" {
		t.Errorf("plain = %v", got["plain"])
	}
}

// Materializing the same outputs twice into one directory (a retry) works:
// every call writes into fresh subdirectories.
func TestMaterializeOutputs_Repeated(t *testing.T) {
	outDir := t.TempDir()
	mk := func() map[string]any {
		return map[string]any{"out": map[string]any{"class": "Directory", "basename": "d", "listing": []any{
			map[string]any{"class": "File", "contents": "x", "basename": "x.txt"},
		}}}
	}
	for i := 0; i < 2; i++ {
		if _, err := MaterializeOutputs(mk(), outDir, serverfs.Unrestricted()); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
}

// ExpressionTool outputs naming an existing file get size and checksum only
// for a regular file the policy allows; nothing else is opened or hashed.
func TestMaterializeOutputs_MetadataPolicy(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "in.txt")
	if err := os.WriteFile(inside, []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(root, "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	files := serverfs.Confined(root)
	outDir := t.TempDir()

	for _, tc := range []struct {
		name, path string
		wantMeta   bool
	}{
		{"below the root", inside, true},
		{"outside the root", outside, false},
		{"FIFO below the root (does not block)", fifo, false},
		{"device", "/dev/zero", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := MaterializeOutputs(map[string]any{"o": map[string]any{"class": "File", "path": tc.path}}, outDir, files)
			if err != nil {
				t.Fatal(err)
			}
			f := out["o"].(map[string]any)
			_, hasSize := f["size"]
			_, hasSum := f["checksum"]
			if hasSize != tc.wantMeta || hasSum != tc.wantMeta {
				t.Errorf("output = %v, want metadata %v", f, tc.wantMeta)
			}
		})
	}

	t.Run("directory listing: an outside file is not copied or hashed", func(t *testing.T) {
		out, err := MaterializeOutputs(map[string]any{"d": map[string]any{
			"class": "Directory", "basename": "d",
			"listing": []any{map[string]any{"class": "File", "basename": "s.txt", "path": outside}},
		}}, outDir, files)
		if err != nil {
			t.Fatal(err)
		}
		item := out["d"].(map[string]any)["listing"].([]any)[0].(map[string]any)
		if _, ok := item["checksum"]; ok {
			t.Errorf("listing item = %v, want no checksum", item)
		}
	})

	t.Run("unrestricted (standalone runner): metadata as before", func(t *testing.T) {
		out, err := MaterializeOutputs(map[string]any{"o": map[string]any{"class": "File", "path": outside}}, outDir, serverfs.Unrestricted())
		if err != nil {
			t.Fatal(err)
		}
		if f := out["o"].(map[string]any); f["size"] != int64(len("secret")) || f["checksum"] == nil {
			t.Errorf("output = %v, want size and checksum", f)
		}
	})
}
