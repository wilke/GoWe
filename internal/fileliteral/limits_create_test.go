package fileliteral

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/serverfs"
)

// A listed file is looked up once: its link and its metadata name the same
// real file, also through a symlinked directory and "..", and N entries
// count as N.
func TestMaterializeDirListing_OneLookup(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, "sub", "deep")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	realFile := filepath.Join(root, "sub", "data.bin")
	if err := os.WriteFile(realFile, []byte("the-real-one"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A different file where the lexically cleaned path points.
	if err := os.WriteFile(filepath.Join(root, "data.bin"), []byte("decoy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("sub", "deep"), filepath.Join(root, "alias2")); err != nil {
		t.Fatal(err)
	}
	tricky := filepath.Join(root, "alias2") + "/../data.bin"
	wantReal, _ := filepath.EvalSymlinks(realFile)

	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	out, err := MaterializeOutputsLimited(listingOf(tricky), t.TempDir(), serverfs.Confined(root), ServerLimits(nil))
	if err != nil {
		t.Fatal(err)
	}
	d := out["d"].(map[string]any)
	target, err := os.Readlink(filepath.Join(d["path"].(string), "fa"))
	if err != nil {
		t.Fatal(err)
	}
	if target != wantReal {
		t.Errorf("link target = %q, want the real path %q", target, wantReal)
	}
	item := d["listing"].([]any)[0].(map[string]any)
	if item["size"] != int64(len("the-real-one")) || item["checksum"] != computeSHA1String("the-real-one") {
		t.Errorf("metadata %v, want the real file's", item)
	}

	// Three outside entries count as three refused files, and two entries
	// fit MaxEntries 2.
	outside := t.TempDir()
	o := filepath.Join(outside, "s")
	if err := os.WriteFile(o, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if _, err := MaterializeOutputsLimited(listingOf(o, o, o), t.TempDir(), serverfs.Confined(root), ServerLimits(nil)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "files=3") {
		t.Errorf("refusal log = %q, want files=3", buf.String())
	}
	lim := MetadataLimits{MaxEntries: 2}
	out, err = MaterializeOutputsLimited(listingOf(realFile, realFile), t.TempDir(), serverfs.Confined(root), lim)
	if err != nil {
		t.Fatal(err)
	}
	for i, it := range out["d"].(map[string]any)["listing"].([]any) {
		if it.(map[string]any)["size"] == nil {
			t.Errorf("entry %d: no size within MaxEntries 2", i)
		}
	}
}

// Under the server's limits the entries written and the file literal bytes
// per result are bounded: past them the call fails. Without limits
// (standalone runner) nothing is bounded.
func TestMaterializeOutputsLimited_CreationBound(t *testing.T) {
	var items []any
	for i := 0; i < 5; i++ {
		items = append(items, map[string]any{"class": "File", "basename": "l" + string(rune('a'+i)), "contents": "xy"})
	}
	dir := func() map[string]any {
		return map[string]any{"d": map[string]any{"class": "Directory", "basename": "d", "listing": items}}
	}
	lim := ServerLimits(nil)
	lim.MaxCreated = 5 // the directory, its output dir and 3 literals
	if _, err := MaterializeOutputsLimited(dir(), t.TempDir(), serverfs.Unrestricted(), lim); err == nil || !strings.Contains(err.Error(), "entries to write") {
		t.Errorf("err = %v, want the entry limit", err)
	}
	lim = ServerLimits(nil)
	lim.MaxLiteralBytes = 9
	if _, err := MaterializeOutputsLimited(dir(), t.TempDir(), serverfs.Unrestricted(), lim); err == nil || !strings.Contains(err.Error(), "file literals over") {
		t.Errorf("err = %v, want the literal bytes limit", err)
	}
	if _, err := MaterializeOutputs(dir(), t.TempDir(), serverfs.Unrestricted()); err != nil {
		t.Errorf("no limits: %v", err)
	}
	if l := ServerLimits(nil); l.MaxCreated != 100000 || l.MaxLiteralBytes != 64<<20 {
		t.Errorf("server limits = %+v", l)
	}
}
