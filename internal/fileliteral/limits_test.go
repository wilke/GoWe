package fileliteral

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/me/gowe/internal/serverfs"
)

// The server's checksums are bounded per result: nothing below a reference
// directory, no file over the size bound, at most MaxFiles distinct files
// and MaxTotalBytes bytes; the same real path is hashed once and its
// checksum reused. Every file keeps its size.
func TestMaterializeOutputsLimited(t *testing.T) {
	dir := t.TempDir()
	ref := filepath.Join(dir, "ref")
	if err := os.Mkdir(ref, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(p string, n int) string {
		if err := os.WriteFile(p, make([]byte, n), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	small := write(filepath.Join(dir, "small"), 10)
	small2 := write(filepath.Join(dir, "small2"), 10)
	big := write(filepath.Join(dir, "big"), 2048)
	refFile := write(filepath.Join(ref, "genome.fa"), 10)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(small, link); err != nil {
		t.Fatal(err)
	}
	file := func(p string) map[string]any { return map[string]any{"class": "File", "path": p} }

	run := func(t *testing.T, limits MetadataLimits, items ...string) []map[string]any {
		t.Helper()
		var arr []any
		for _, p := range items {
			arr = append(arr, file(p))
		}
		out, err := MaterializeOutputsLimited(map[string]any{"o": arr}, t.TempDir(), serverfs.Unrestricted(), limits)
		if err != nil {
			t.Fatal(err)
		}
		var res []map[string]any
		for _, v := range out["o"].([]any) {
			f := v.(map[string]any)
			if f["size"] == nil {
				t.Errorf("%v: no size", f["path"])
			}
			res = append(res, f)
		}
		return res
	}
	hashed := func(fs []map[string]any) []bool {
		var b []bool
		for _, f := range fs {
			b = append(b, f["checksum"] != nil)
		}
		return b
	}
	eq := func(t *testing.T, got, want []bool) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("checksums %v, want %v", got, want)
				return
			}
		}
	}

	t.Run("reference dir: size only", func(t *testing.T) {
		eq(t, hashed(run(t, MetadataLimits{NoHashDirs: []string{ref}}, refFile, small)), []bool{false, true})
	})
	t.Run("file over the size bound: size only", func(t *testing.T) {
		eq(t, hashed(run(t, MetadataLimits{MaxFileBytes: 1024}, big, small)), []bool{false, true})
	})
	t.Run("same real path hashed once, then the file count bound", func(t *testing.T) {
		got := run(t, MetadataLimits{MaxFiles: 1}, small, small, link, small, small2)
		eq(t, hashed(got), []bool{true, true, true, true, false})
		if got[0]["checksum"] != got[2]["checksum"] {
			t.Errorf("symlink checksum %v, want %v", got[2]["checksum"], got[0]["checksum"])
		}
	})
	t.Run("total bytes bound", func(t *testing.T) {
		eq(t, hashed(run(t, MetadataLimits{MaxTotalBytes: 15}, small, small2)), []bool{true, false})
	})
	t.Run("no limits (standalone runner)", func(t *testing.T) {
		eq(t, hashed(run(t, MetadataLimits{}, refFile, big, small, small2)), []bool{true, true, true, true})
	})
}
