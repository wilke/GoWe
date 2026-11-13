//go:build linux || darwin

package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func countingCache(df *DigestFile, calls *int) *digestCache {
	return &digestCache{persist: df, hash: func(p string) (string, error) { *calls++; return hashFileSHA256(p) }}
}

func TestDigestFileSharedAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "a.sif")
	want := writeSIF(t, dir, "a.sif", "image contents")
	df, err := OpenDigestFile(filepath.Join(dir, "digests.json"))
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	if got, err := countingCache(df, &calls).digest(img); err != nil || got != want {
		t.Fatalf("first: %q %v", got, err)
	}
	if calls != 1 {
		t.Fatalf("first process hash calls = %d, want 1", calls)
	}
	fi, err := os.Stat(df.Path())
	if err != nil {
		t.Fatalf("digest file not written: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("digest file mode %04o, want 0600", fi.Mode().Perm())
	}

	// A fresh cache (another worker process) reads the file instead of hashing.
	df2, err := OpenDigestFile(df.Path())
	if err != nil {
		t.Fatal(err)
	}
	calls = 0
	if got, err := countingCache(df2, &calls).digest(img); err != nil || got != want {
		t.Fatalf("second: %q %v", got, err)
	}
	if calls != 0 {
		t.Fatalf("second process hash calls = %d, want 0 (from the digest file)", calls)
	}

	// Replacing the image changes its identity: the file entry no longer
	// matches, the new image is hashed, and the stale entry is dropped.
	if err := os.Remove(img); err != nil {
		t.Fatal(err)
	}
	want2 := writeSIF(t, dir, "a.sif", "other contents")
	calls = 0
	if got, err := countingCache(df2, &calls).digest(img); err != nil || got != want2 {
		t.Fatalf("after replace: %q %v", got, err)
	}
	if calls != 1 {
		t.Fatalf("after replace hash calls = %d, want 1", calls)
	}
	data, _ := os.ReadFile(df.Path())
	if strings.Contains(string(data), want) || !strings.Contains(string(data), want2) {
		t.Fatalf("stale entry kept or new one missing:\n%s", data)
	}
}

func TestDigestFileRefusesLooseModeAndFallsBackToHashing(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "a.sif")
	want := writeSIF(t, dir, "a.sif", "image contents")
	path := filepath.Join(dir, "digests.json")

	if err := os.WriteFile(path, []byte(`{"version":1,"entries":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenDigestFile(path); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("mode 0644 accepted: %v", err)
	}

	// Opened while fine, loosened later: lookups are not trusted, the image is hashed.
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	df, err := OpenDigestFile(path)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	if _, err := countingCache(df, &calls).digest(img); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	calls = 0
	if got, err := countingCache(df, &calls).digest(img); err != nil || got != want || calls != 1 {
		t.Fatalf("loose file trusted: got %q err %v calls %d", got, err, calls)
	}
}

func TestDigestFileForgedEntryForOtherIdentityIgnored(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "a.sif")
	want := writeSIF(t, dir, "a.sif", "image contents")
	path := filepath.Join(dir, "digests.json")
	forged := strings.Repeat("ab", 32)
	doc := `{"version":1,"entries":{"` + img + `|1:2:3.4:5.6":{"sha256":"` + forged + `"}}}`
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	df, err := OpenDigestFile(path)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	if got, err := countingCache(df, &calls).digest(img); err != nil || got != want || calls != 1 {
		t.Fatalf("got %q err %v calls %d, want the real digest after hashing", got, err, calls)
	}
}

func TestRecordImageDigest(t *testing.T) {
	dir := t.TempDir()
	want := writeSIF(t, dir, "a.sif", "image contents")
	if err := os.Symlink(filepath.Join(dir, "a.sif"), filepath.Join(dir, "link.sif")); err != nil {
		t.Fatal(err)
	}
	df, err := OpenDigestFile(filepath.Join(dir, "digests.json"))
	if err != nil {
		t.Fatal(err)
	}
	real, got, err := RecordImageDigest(df, filepath.Join(dir, "link.sif"), nil)
	if err != nil || got != want {
		t.Fatalf("%q %v", got, err)
	}
	wantReal, _ := filepath.EvalSymlinks(filepath.Join(dir, "a.sif"))
	if real != wantReal {
		t.Fatalf("real path %q, want %q", real, wantReal)
	}
	if d, hit, err := df.Lookup(real); err != nil || !hit || d != want {
		t.Fatalf("not recorded: %q %v %v", d, hit, err)
	}
	if err := df.Record("x|1", "x", "not-a-digest"); err == nil {
		t.Fatal("malformed digest recorded")
	}
	if _, err := OpenDigestFile(filepath.Join(dir, "missing-dir", "d.json")); err == nil {
		t.Fatal("missing directory accepted")
	}
}
