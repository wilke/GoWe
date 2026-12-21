package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// A node without any checksum: the cold miss downloads once (that download
// is the proof of access); a later use verifies with a download into a
// temporary file that is not counted and evicts nothing.
func TestArtifactCache_NoChecksumDownloads(t *testing.T) {
	const size = 1000
	shock, _, host := newArtifactShock(t)
	c := newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{MaxBytes: 2*size + 300})
	c.procAlive = func(int, uint64) bool { return false }
	a := shock.addImage(host, 1, []byte(strings.Repeat("a", size)))
	b := shock.addImage(host, 2, []byte(strings.Repeat("b", size)))
	shock.sums[a.NodeID] = map[string]string{}
	src := artifactSourceFor(host)

	u, err := c.use(context.Background(), imageArtifact(a), src)
	if err != nil {
		t.Fatal(err)
	}
	u.release()
	if _, d := shock.counts(); d != 1 {
		t.Fatalf("cold miss downloads = %d, want 1", d)
	}
	ub, err := c.use(context.Background(), imageArtifact(b), src)
	if err != nil {
		t.Fatal(err)
	}
	ub.release()
	// The cache is full now; the verification of a must not evict b.
	u, err = c.use(context.Background(), imageArtifact(a), src)
	if err != nil {
		t.Fatalf("verification use: %v", err)
	}
	u.release()
	if _, d := shock.counts(); d != 3 {
		t.Errorf("downloads = %d, want 3 (a, b, a's verification)", d)
	}
	if !entryExists(c, a.SHA256) || !entryExists(c, b.SHA256) {
		t.Error("an entry was evicted for a verification download")
	}
	des, _ := os.ReadDir(c.entryDir(a.SHA256))
	for _, de := range des {
		if strings.HasPrefix(de.Name(), artifactVerifyPrefix) || strings.HasPrefix(de.Name(), artifactPartPrefix) {
			t.Errorf("temporary file left: %s", de.Name())
		}
	}
}

// Whether the room can be made is decided before anything is removed.
func TestArtifactCache_InfeasibleEvictsNothing(t *testing.T) {
	const size = 1000
	setup := func(t *testing.T) (*artifactCache, *artifactShock, string, []*model.ImageSpec) {
		shock, _, host := newArtifactShock(t)
		c := newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{MaxBytes: 2*size + 300})
		now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		c.now = func() time.Time { return now }
		c.procAlive = func(int, uint64) bool { return false }
		specs := fillCache(t, c, shock, host, 2, size, &now)
		return c, shock, host, specs
	}
	t.Run("larger than the limit", func(t *testing.T) {
		c, shock, host, specs := setup(t)
		big := shock.addImage(host, 9, []byte(strings.Repeat("z", 3*size)))
		_, err := c.use(context.Background(), imageArtifact(big), artifactSourceFor(host))
		if err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Fatalf("err = %v", err)
		}
		for _, s := range specs {
			if !entryExists(c, s.SHA256) {
				t.Error("an entry was removed for an image that can never fit")
			}
		}
	})
	t.Run("not enough to remove", func(t *testing.T) {
		c, shock, host, specs := setup(t)
		held, err := c.use(context.Background(), imageArtifact(specs[1]), artifactSourceFor(host))
		if err != nil {
			t.Fatal(err)
		}
		defer held.release()
		// Needs both entries gone; one is in use.
		big := shock.addImage(host, 9, []byte(strings.Repeat("z", 2*size)))
		_, err = c.use(context.Background(), imageArtifact(big), artifactSourceFor(host))
		if err == nil || !strings.Contains(err.Error(), "nothing was removed") || !strings.Contains(err.Error(), specs[1].SHA256) {
			t.Fatalf("err = %v", err)
		}
		if !entryExists(c, specs[0].SHA256) {
			t.Error("the unused entry was removed although the room could not be made")
		}
	})
}

// A 404 says the node was not found or not readable; 401/403 say the
// credential was refused.
func TestArtifactCache_RefusalWording(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   string
		not    string
	}{
		{404, "not found, or not readable with the task's credential", "refused the task's credential"},
		{403, "Shock refused the task's credential", "not found"},
		{401, "Shock refused the task's credential", "not found"},
	} {
		shock, _, host := newArtifactShock(t)
		spec := shock.addImage(host, 1, []byte("x"))
		shock.status = tc.status
		c := newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
		_, err := c.use(context.Background(), imageArtifact(spec), artifactSourceFor(host))
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), tc.not) {
			t.Errorf("HTTP %d: err = %v, want %q and not %q", tc.status, err, tc.want, tc.not)
		}
	}
}

// outsideDir is a directory outside the cache holding files that must
// survive whatever the cache does.
func outsideDir(t *testing.T, names ...string) string {
	t.Helper()
	d := t.TempDir()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(d, n), []byte("1 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func checkSurvived(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := os.Lstat(filepath.Join(dir, n)); err != nil {
			t.Errorf("outside file %s: %v", filepath.Join(dir, n), err)
		}
	}
}

// Symbolic links planted in the cache (a same-user writer) never lead the
// cache to list, open, create or remove anything outside it.
func TestArtifactCache_PlantedLinks(t *testing.T) {
	const size = 1000
	setup := func(t *testing.T) (*artifactCache, *artifactShock, string) {
		shock, _, host := newArtifactShock(t)
		c := newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{MaxBytes: size + 300})
		c.procAlive = func(int, uint64) bool { return false }
		return c, shock, host
	}
	t.Run("pins directory of an entry is a link", func(t *testing.T) {
		c, shock, host := setup(t)
		a := shock.addImage(host, 1, []byte(strings.Repeat("a", size)))
		u, err := c.use(context.Background(), imageArtifact(a), artifactSourceFor(host))
		if err != nil {
			t.Fatal(err)
		}
		u.release()
		out := outsideDir(t, "task_dead")
		if err := os.Symlink(out, filepath.Join(c.dir, artifactPinsDir, a.SHA256)); err != nil {
			t.Fatal(err)
		}
		b := shock.addImage(host, 2, []byte(strings.Repeat("b", size)))
		if u, err := c.use(context.Background(), imageArtifact(b), artifactSourceFor(host)); err == nil {
			u.release()
		}
		checkSurvived(t, out, "task_dead")
	})
	t.Run("a pin is a link", func(t *testing.T) {
		c, shock, host := setup(t)
		a := shock.addImage(host, 1, []byte(strings.Repeat("a", size)))
		u, err := c.use(context.Background(), imageArtifact(a), artifactSourceFor(host))
		if err != nil {
			t.Fatal(err)
		}
		u.release()
		out := outsideDir(t, "target")
		pins := filepath.Join(c.dir, artifactPinsDir, a.SHA256)
		if err := os.Mkdir(pins, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(out, "target"), filepath.Join(pins, "task_link")); err != nil {
			t.Fatal(err)
		}
		if c.pinned(a.SHA256) {
			t.Error("a link counts as a pin")
		}
		checkSurvived(t, out, "target")
		if _, err := os.Lstat(filepath.Join(pins, "task_link")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the planted link was not removed: %v", err)
		}
	})
	t.Run("an entry directory is a link", func(t *testing.T) {
		c, shock, host := setup(t)
		a := shock.addImage(host, 1, []byte(strings.Repeat("a", size)))
		out := outsideDir(t, artifactImageName, artifactMD5Name, artifactUsedName, ".part-0123456789abcdef")
		if err := os.Symlink(out, c.entryDir(a.SHA256)); err != nil {
			t.Fatal(err)
		}
		// Eviction and start-up never follow it.
		b := shock.addImage(host, 2, []byte(strings.Repeat("b", size)))
		if u, err := c.use(context.Background(), imageArtifact(b), artifactSourceFor(host)); err == nil {
			u.release()
		}
		if err := c.startup(); err != nil {
			t.Fatal(err)
		}
		checkSurvived(t, out, artifactImageName, artifactMD5Name, artifactUsedName, ".part-0123456789abcdef")
		// A use of that entry replaces the link (itself) by a real entry.
		u, err := c.use(context.Background(), imageArtifact(a), artifactSourceFor(host))
		if err != nil {
			t.Fatalf("use: %v", err)
		}
		u.release()
		if fi, err := os.Lstat(c.entryDir(a.SHA256)); err != nil || !fi.IsDir() {
			t.Errorf("entry: %v, %v; want a real directory", fi, err)
		}
		checkSurvived(t, out, artifactImageName, artifactMD5Name, artifactUsedName, ".part-0123456789abcdef")
	})
	t.Run("the locks directory is a link", func(t *testing.T) {
		c, _, _ := setup(t)
		out := t.TempDir()
		locks := filepath.Join(c.dir, artifactLocksDir)
		if err := os.Rename(locks, locks+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(out, locks); err != nil {
			t.Fatal(err)
		}
		if _, err := c.tryLock(c.lockPath(strings.Repeat("a", 64)+".use"), syscall.LOCK_SH); err == nil {
			t.Error("a lock was taken through a link")
		}
		if des, _ := os.ReadDir(out); len(des) != 0 {
			t.Errorf("files created outside the cache: %v", des)
		}
	})
}

// Start-up removes stale temporary files of pins, not fresh ones.
func TestArtifactCache_StartupSweepsPinParts(t *testing.T) {
	c := newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
	dir := filepath.Join(c.dir, artifactPinsDir, strings.Repeat("a", 64))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, ".part-0123456789abcdef")
	fresh := filepath.Join(dir, ".part-fedcba9876543210")
	pin := filepath.Join(dir, "task_1")
	for _, p := range []string{stale, fresh, pin} {
		if err := os.WriteFile(p, []byte("1 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(stale, old, old)
	if err := c.startup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale pin part kept: %v", err)
	}
	for _, p := range []string{fresh, pin} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s removed: %v", p, err)
		}
	}
}

// A verification download (no checksum on the node) needs room: it starts
// only when the file system keeps --artifact-cache-min-free after it, evicts
// nothing for it, and verifications of one image run one at a time.
func TestArtifactCache_VerifyRoomAndSerialised(t *testing.T) {
	const size = 1000
	setup := func(t *testing.T) (*artifactCache, *artifactShock, *model.ImageSpec, artifactSource, *int64) {
		shock, _, host := newArtifactShock(t)
		c := newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{MinFree: 5000})
		free := int64(1 << 30)
		var mu sync.Mutex
		c.freeSpace = func(string) (int64, error) { mu.Lock(); defer mu.Unlock(); return free, nil }
		a := shock.addImage(host, 1, []byte(strings.Repeat("a", size)))
		shock.sums[a.NodeID] = map[string]string{}
		src := artifactSourceFor(host)
		u, err := c.use(context.Background(), imageArtifact(a), src)
		if err != nil {
			t.Fatal(err)
		}
		u.release()
		return c, shock, a, src, &free
	}
	t.Run("min free refused", func(t *testing.T) {
		c, shock, a, src, free := setup(t)
		*free = 5500 // 5500 - 1000 < 5000
		_, err := c.use(context.Background(), imageArtifact(a), src)
		if err == nil || !strings.Contains(err.Error(), "--artifact-cache-min-free") || !strings.Contains(err.Error(), "nothing is evicted") {
			t.Fatalf("err = %v, want a refusal naming --artifact-cache-min-free", err)
		}
		if _, d := shock.counts(); d != 1 {
			t.Errorf("downloads = %d, want 1 (no verification download)", d)
		}
		if !entryExists(c, a.SHA256) {
			t.Error("the entry was removed")
		}
	})
	t.Run("min free kept", func(t *testing.T) {
		c, shock, a, src, free := setup(t)
		*free = 6000
		u, err := c.use(context.Background(), imageArtifact(a), src)
		if err != nil {
			t.Fatal(err)
		}
		u.release()
		if _, d := shock.counts(); d != 2 {
			t.Errorf("downloads = %d, want 2", d)
		}
	})
	t.Run("one at a time", func(t *testing.T) {
		c, shock, a, src, _ := setup(t)
		shock.mu.Lock()
		shock.dlDelay = 100 * time.Millisecond
		shock.dlMaxRun = 0
		shock.mu.Unlock()
		var wg sync.WaitGroup
		errs := make(chan error, 3)
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				u, err := c.use(context.Background(), imageArtifact(a), src)
				if err == nil {
					u.release()
				}
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		shock.mu.Lock()
		defer shock.mu.Unlock()
		if shock.downloads != 4 || shock.dlMaxRun != 1 {
			t.Errorf("downloads = %d (want 4), at once = %d (want 1)", shock.downloads, shock.dlMaxRun)
		}
	})
}
