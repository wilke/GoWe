package fileliteral

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/serverfs"
)

func listingOf(paths ...string) map[string]any {
	var items []any
	for i, p := range paths {
		items = append(items, map[string]any{"class": "File", "basename": "f" + string(rune('a'+i)), "path": p})
	}
	return map[string]any{"d": map[string]any{"class": "Directory", "basename": "d", "listing": items}}
}

// A listed file is linked to its real path, so a padded path makes no
// difference; under the server's limits a link that fails is never
// replaced by a copy.
func TestMaterializeDirListing_LinkNotCopy(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "data.bin")
	if err := os.WriteFile(src, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	padded := root + strings.Repeat("/.", 600) + "/data.bin"
	files := serverfs.Confined(root)

	// A file system with a short symlink target limit.
	orig := symlink
	t.Cleanup(func() { symlink = orig })
	symlink = func(oldname, newname string) error {
		if len(oldname) > 512 {
			return errors.New("file name too long")
		}
		return os.Symlink(oldname, newname)
	}

	out, err := MaterializeOutputsLimited(listingOf(padded), t.TempDir(), files, ServerLimits(nil))
	if err != nil {
		t.Fatalf("padded path: %v", err)
	}
	link := out["d"].(map[string]any)["path"].(string) + "/fa"
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("entry is not a link: %v", err)
	}
	if want, _ := filepath.EvalSymlinks(src); target != want {
		t.Errorf("link target = %q, want the real path %q", target, want)
	}

	symlink = func(string, string) error { return errors.New("no links here") }
	if _, err := MaterializeOutputsLimited(listingOf(src), t.TempDir(), files, ServerLimits(nil)); err == nil {
		t.Error("server limits, link failing: err = nil, want the entry to fail (no copy)")
	}
	// Without limits (standalone runner) the copy fallback stays.
	out, err = MaterializeOutputs(listingOf(src), t.TempDir(), serverfs.Unrestricted())
	if err != nil {
		t.Fatalf("no limits: %v", err)
	}
	if got, err := os.ReadFile(out["d"].(map[string]any)["path"].(string) + "/fa"); err != nil || string(got) != "data" {
		t.Errorf("no limits: copy = %q (%v)", got, err)
	}
}

// The reference-dir test and the hash-once key use the real path of the
// file opened, also for a file:// path.
func TestMaterializeOutputsLimited_FileURL(t *testing.T) {
	dir := t.TempDir()
	ref := filepath.Join(dir, "ref")
	if err := os.Mkdir(ref, 0o755); err != nil {
		t.Fatal(err)
	}
	refFile := filepath.Join(ref, "g.fa")
	plain := filepath.Join(dir, "p.txt")
	for _, p := range []string{refFile, plain} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	realRef, _ := filepath.EvalSymlinks(ref)
	out, err := MaterializeOutputsLimited(map[string]any{"o": []any{
		map[string]any{"class": "File", "path": "file://" + refFile},
		map[string]any{"class": "File", "path": "file://" + plain},
		map[string]any{"class": "File", "path": plain},
	}}, t.TempDir(), serverfs.Unrestricted(), MetadataLimits{NoHashDirs: []string{realRef}, MaxFiles: 1})
	if err != nil {
		t.Fatal(err)
	}
	arr := out["o"].([]any)
	if c := arr[0].(map[string]any)["checksum"]; c != nil {
		t.Errorf("file:// reference file: checksum %v, want none", c)
	}
	if a, b := arr[1].(map[string]any)["checksum"], arr[2].(map[string]any)["checksum"]; a == nil || a != b {
		t.Errorf("file:// and plain path of one file: checksums %v, %v, want one shared (hashed once)", a, b)
	}
}

// At most MaxEntries files get metadata per result; refusals and skipped
// entries are logged once per result, with counts.
func TestMaterializeOutputsLimited_EntriesAndOneWarn(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	root := t.TempDir()
	outside := t.TempDir()
	var items []any
	for i := 0; i < 3; i++ {
		p := filepath.Join(root, string(rune('a'+i)))
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		items = append(items, map[string]any{"class": "File", "path": p})
	}
	for i := 0; i < 5; i++ {
		items = append(items, map[string]any{"class": "File", "path": filepath.Join(outside, "s")})
	}
	limits := MetadataLimits{MaxEntries: 7}
	out, err := MaterializeOutputsLimited(map[string]any{"o": items}, t.TempDir(), serverfs.Confined(root), limits)
	if err != nil {
		t.Fatal(err)
	}
	arr := out["o"].([]any)
	for i := 0; i < 3; i++ {
		if arr[i].(map[string]any)["size"] == nil {
			t.Errorf("entry %d: no size", i)
		}
	}
	log := buf.String()
	if n := strings.Count(log, "server file access refused"); n != 1 || !strings.Contains(log, "files=4") {
		t.Errorf("refusal log lines = %d, want 1 with files=4:\n%s", n, log)
	}
	if n := strings.Count(log, "got no size or checksum"); n != 1 || !strings.Contains(log, "entries=1") {
		t.Errorf("limit log lines = %d, want 1 with entries=1:\n%s", n, log)
	}

	arr2, _ := MaterializeOutputsLimited(map[string]any{"o": items[:3]}, t.TempDir(), serverfs.Confined(root), MetadataLimits{MaxEntries: 2})
	if f := arr2["o"].([]any)[2].(map[string]any); f["size"] != nil || f["checksum"] != nil {
		t.Errorf("entry past MaxEntries = %v, want no metadata", f)
	}
}
