package worker

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

const artifactTestNode = "0b3f6d6e-1c2d-4e5f-8a9b-0c1d2e3f4a5b"

// artifactShock is a fake Shock server holding image nodes by id.
type artifactShock struct {
	mu             sync.Mutex
	nodes          map[string][]byte
	sums           map[string]map[string]string // per node: checksums reported (nil = real sha256 and md5)
	sizes          map[string]int64             // per node: size reported instead of the real one
	nodeReads      int
	downloads      int
	auth           []string
	hosts          []string
	status         int            // != 0: every request answers this
	refuse         map[string]int // per node: status every request for it answers (!= 0)
	refuseDownload map[string]int // per node: status its downloads answer (!= 0)
	refuseFromRead map[string]int // per node: its node reads from this one on (1-based) answer 403
	readsOf        map[string]int // per node: node reads so far
	echoAuth       bool           // an error answer quotes the Authorization header
	dlDelay        time.Duration  // wait before a download's answer
	dlActive       int            // downloads being answered now
	dlMaxRun       int            // most downloads answered at once
}

func (f *artifactShock) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.hosts = append(f.hosts, r.Host)
	status := f.status
	id := strings.TrimPrefix(r.URL.Path, "/node/")
	content, ok := f.nodes[id]
	download := r.URL.RawQuery == "download"
	if download {
		f.downloads++
	} else {
		f.nodeReads++
		if f.readsOf == nil {
			f.readsOf = map[string]int{}
		}
		f.readsOf[id]++
		if n := f.refuseFromRead[id]; n != 0 && f.readsOf[id] >= n && status == 0 {
			status = http.StatusForbidden
		}
	}
	if s := f.refuse[id]; s != 0 && status == 0 {
		status = s
	}
	if s := f.refuseDownload[id]; s != 0 && status == 0 && download {
		status = s
	}
	sums := f.sums[id]
	size, sized := f.sizes[id]
	delay, echo := f.dlDelay, f.echoAuth
	f.mu.Unlock()
	if status != 0 {
		msg := "refused"
		if echo {
			msg += " " + r.Header.Get("Authorization")
		}
		http.Error(w, `{"status":`+strconv.Itoa(status)+`,"error":["`+msg+`"]}`, status)
		return
	}
	if !ok {
		http.Error(w, `{"status":404,"error":["Node not found"]}`, http.StatusNotFound)
		return
	}
	if download {
		f.mu.Lock()
		f.dlActive++
		f.dlMaxRun = max(f.dlMaxRun, f.dlActive)
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			f.dlActive--
			f.mu.Unlock()
		}()
		if delay > 0 {
			time.Sleep(delay)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		_, _ = w.Write(content)
		return
	}
	if sums == nil {
		s := sha256.Sum256(content)
		m := md5.Sum(content)
		sums = map[string]string{"sha256": hex.EncodeToString(s[:]), "md5": hex.EncodeToString(m[:])}
	}
	if !sized {
		size = int64(len(content))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "error": nil, "data": staging.ShockNode{
		ID: id, File: staging.ShockFile{Name: "image.sif", Size: size, Checksum: sums},
	}})
}

func (f *artifactShock) counts() (reads, downloads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nodeReads, f.downloads
}

func newArtifactShock(t *testing.T) (*artifactShock, *httptest.Server, string) {
	t.Helper()
	f := &artifactShock{nodes: map[string][]byte{}, sums: map[string]map[string]string{}, sizes: map[string]int64{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv, strings.TrimPrefix(srv.URL, "http://")
}

// addImage stores content under a new node id and returns its spec.
func (f *artifactShock) addImage(host string, n int, content []byte) *model.ImageSpec {
	id := artifactTestNode[:len(artifactTestNode)-2] + strconv.Itoa(10+n)
	f.mu.Lock()
	f.nodes[id] = content
	f.mu.Unlock()
	s := sha256.Sum256(content)
	return &model.ImageSpec{Host: host, NodeID: id, SHA256: hex.EncodeToString(s[:]), SizeBytes: int64(len(content))}
}

func artifactSourceFor(host string) *staging.ShockStager {
	return staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true, Timeout: 5 * time.Second, MaxRetries: 2}).
		WithTokenForHost("task-token-0123456789", host)
}

func newTestArtifactCache(t *testing.T, dir string, cfg artifactCacheConfig) *artifactCache {
	t.Helper()
	cfg.Dir = dir
	c, err := openArtifactCache(cfg, &digestCache{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("openArtifactCache: %v", err)
	}
	return c
}

func shortLockPoll(t *testing.T) {
	old := artifactLockPoll
	artifactLockPoll = 5 * time.Millisecond
	t.Cleanup(func() { artifactLockPoll = old })
}

func TestArtifactCache_FetchThenHit(t *testing.T) {
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte(strings.Repeat("sif", 4000)))
	c := newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
	src := artifactSourceFor(host)

	u, err := c.use(context.Background(), imageArtifact(spec), src)
	if err != nil {
		t.Fatalf("first use: %v", err)
	}
	if r, d := shock.counts(); r != 1 || d != 1 {
		t.Errorf("after the fetch: node reads %d, downloads %d; want 1, 1", r, d)
	}
	fi, err := os.Lstat(u.path)
	if err != nil || fi.Mode().Perm() != 0o444 || !fi.Mode().IsRegular() {
		t.Fatalf("cached image: %v, mode %v", err, fi.Mode())
	}
	if want := filepath.Join(c.dir, spec.SHA256, artifactImageName); u.path != want {
		t.Errorf("path = %s, want %s", u.path, want)
	}
	di, _ := os.Lstat(c.dir)
	if di.Mode().Perm() != 0o700 {
		t.Errorf("cache dir mode %v, want 0700", di.Mode().Perm())
	}
	u.release()
	u.release() // idempotent

	u2, err := c.use(context.Background(), imageArtifact(spec), src)
	if err != nil {
		t.Fatalf("second use: %v", err)
	}
	u2.release()
	if r, d := shock.counts(); r != 2 || d != 1 {
		t.Errorf("after the hit: node reads %d, downloads %d; want 2 (authorised again), 1", r, d)
	}
	for _, a := range shock.auth {
		if a != "OAuth task-token-0123456789" {
			t.Errorf("Authorization %q", a)
		}
	}
	// No temporary file is left.
	des, _ := os.ReadDir(filepath.Join(c.dir, spec.SHA256))
	for _, de := range des {
		if strings.HasPrefix(de.Name(), artifactPartPrefix) {
			t.Errorf("temporary file left: %s", de.Name())
		}
	}
}

func TestArtifactCache_HitAuthorisation(t *testing.T) {
	content := []byte(strings.Repeat("image", 3000))
	s := sha256.Sum256(content)
	m := md5.Sum(content)
	sha, md5hex := hex.EncodeToString(s[:]), hex.EncodeToString(m[:])

	tests := []struct {
		name          string
		mutate        func(f *artifactShock, spec *model.ImageSpec)
		shockDown     bool
		wantErr       string
		wantDownloads int // downloads by the second use (the first always downloads once)
	}{
		{name: "sha256 on the node: hit", wantDownloads: 0},
		{name: "401", mutate: func(f *artifactShock, _ *model.ImageSpec) { f.status = 401 }, wantErr: "HTTP 401"},
		{name: "403", mutate: func(f *artifactShock, _ *model.ImageSpec) { f.status = 403 }, wantErr: "HTTP 403"},
		{name: "404", mutate: func(f *artifactShock, spec *model.ImageSpec) { delete(f.nodes, spec.NodeID) }, wantErr: "HTTP 404"},
		{name: "wrong size on the node", mutate: func(f *artifactShock, spec *model.ImageSpec) { f.sizes[spec.NodeID] = 7 }, wantErr: "size_bytes"},
		{
			name: "another sha256 on the node",
			mutate: func(f *artifactShock, spec *model.ImageSpec) {
				f.sums[spec.NodeID] = map[string]string{"sha256": strings.Repeat("a", 64)}
			},
			wantErr: "does not hold the expected sha256 " + sha,
		},
		{
			name:          "md5 only, equal to the recorded one: hit",
			mutate:        func(f *artifactShock, spec *model.ImageSpec) { f.sums[spec.NodeID] = map[string]string{"md5": md5hex} },
			wantDownloads: 0,
		},
		{
			name: "md5 only, another value: full download",
			mutate: func(f *artifactShock, spec *model.ImageSpec) {
				f.sums[spec.NodeID] = map[string]string{"md5": strings.Repeat("b", 32)}
			},
			wantDownloads: 1,
		},
		{
			name:          "no checksum on the node: full download",
			mutate:        func(f *artifactShock, spec *model.ImageSpec) { f.sums[spec.NodeID] = map[string]string{} },
			wantDownloads: 1,
		},
		{name: "Shock down: fail closed", shockDown: true, wantErr: "cannot read the node"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			shock, srv, host := newArtifactShock(t)
			spec := shock.addImage(host, 1, content)
			if spec.SHA256 != sha {
				t.Fatal("sha")
			}
			c := newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
			src := artifactSourceFor(host)
			u, err := c.use(context.Background(), imageArtifact(spec), src)
			if err != nil {
				t.Fatalf("first use: %v", err)
			}
			u.release()
			shock.mu.Lock()
			if tc.mutate != nil {
				tc.mutate(shock, spec)
			}
			shock.mu.Unlock()
			if tc.shockDown {
				srv.Close()
			}
			_, before := shock.counts()
			u2, err := c.use(context.Background(), imageArtifact(spec), src)
			_, after := shock.counts()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if after != before {
					t.Errorf("a refused use downloaded")
				}
				// The use lock is released: an exclusive lock is possible.
				l, lerr := c.tryLock(c.lockPath(sha+".use"), syscall.LOCK_EX)
				if lerr != nil {
					t.Errorf("use lock still held after a refusal: %v", lerr)
				} else {
					_ = unlockFile(l)
				}
				return
			}
			if err != nil {
				t.Fatalf("second use: %v", err)
			}
			u2.release()
			if after-before != tc.wantDownloads {
				t.Errorf("downloads by the second use = %d, want %d", after-before, tc.wantDownloads)
			}
		})
	}
}

func TestArtifactCache_ChecksumMismatchPlacesNothing(t *testing.T) {
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte("real content"))
	// The node claims no sha256, and the tool pins another value.
	shock.sums[spec.NodeID] = map[string]string{}
	actual := spec.SHA256
	spec.SHA256 = strings.Repeat("c", 64)
	c := newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
	_, err := c.use(context.Background(), imageArtifact(spec), artifactSourceFor(host))
	if err == nil || !strings.Contains(err.Error(), spec.SHA256) || strings.Contains(err.Error(), actual) {
		t.Fatalf("err = %v: want it to name the expected sha256 only", err)
	}
	var ae *artifactAuthError
	if !errors.As(err, &ae) {
		t.Errorf("err = %T, want *artifactAuthError (final)", err)
	}
	des, _ := os.ReadDir(filepath.Join(c.dir, spec.SHA256))
	for _, de := range des {
		if de.Name() == artifactImageName || strings.HasPrefix(de.Name(), artifactPartPrefix) {
			t.Errorf("left %s", de.Name())
		}
	}
}

func TestArtifactCache_ChangedFileFetchedAgain(t *testing.T) {
	shock, _, host := newArtifactShock(t)
	content := []byte(strings.Repeat("x", 5000))
	spec := shock.addImage(host, 1, content)
	c := newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
	src := artifactSourceFor(host)
	u, err := c.use(context.Background(), imageArtifact(spec), src)
	if err != nil {
		t.Fatal(err)
	}
	u.release()
	// Same size, other bytes, after a coarse timestamp tick (the kernel
	// stamps ctime/mtime with a few milliseconds' granularity: a change
	// within the same tick keeps the file's identity).
	time.Sleep(20 * time.Millisecond)
	if err := os.Chmod(u.path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(u.path, []byte(strings.Repeat("y", 5000)), 0o644); err != nil {
		t.Fatal(err)
	}
	u2, err := c.use(context.Background(), imageArtifact(spec), src)
	if err != nil {
		t.Fatalf("use after the change: %v", err)
	}
	defer u2.release()
	if _, d := shock.counts(); d != 2 {
		t.Errorf("downloads = %d, want 2", d)
	}
	got, _ := os.ReadFile(u2.path)
	if string(got) != string(content) {
		t.Error("the changed file was not replaced")
	}
}

func TestArtifactCache_OneDownloadForConcurrentUses(t *testing.T) {
	shortLockPoll(t)
	for _, twoInstances := range []bool{false, true} {
		t.Run("two instances="+strconv.FormatBool(twoInstances), func(t *testing.T) {
			shock, _, host := newArtifactShock(t)
			shock.dlDelay = 200 * time.Millisecond
			spec := shock.addImage(host, 1, []byte(strings.Repeat("z", 10000)))
			dir := filepath.Join(t.TempDir(), "cache")
			caches := []*artifactCache{newTestArtifactCache(t, dir, artifactCacheConfig{})}
			if twoInstances {
				caches = append(caches, newTestArtifactCache(t, dir, artifactCacheConfig{}))
			} else {
				caches = append(caches, caches[0])
			}
			var wg sync.WaitGroup
			errs := make([]error, 2)
			uses := make([]*artifactUse, 2)
			for i := range 2 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					uses[i], errs[i] = caches[i].use(context.Background(), imageArtifact(spec), artifactSourceFor(host))
				}()
			}
			wg.Wait()
			for i := range 2 {
				if errs[i] != nil {
					t.Fatalf("use %d: %v", i, errs[i])
				}
				uses[i].release()
			}
			if _, d := shock.counts(); d != 1 {
				t.Errorf("downloads = %d, want 1", d)
			}
		})
	}
}

func TestArtifactCache_LockOrderWaitsForFetch(t *testing.T) {
	shortLockPoll(t)
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte("abc"))
	c := newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
	// Another holder of the fetch lock: a use waits, and gives up with its
	// context.
	held, err := c.tryLock(c.lockPath(spec.SHA256+".fetch"), syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.use(ctx, imageArtifact(spec), artifactSourceFor(host)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context's deadline", err)
	}
	_ = unlockFile(held)
	u, err := c.use(context.Background(), imageArtifact(spec), artifactSourceFor(host))
	if err != nil {
		t.Fatal(err)
	}
	u.release()
}

// fill caches n images of size bytes each (released), oldest first, and
// returns their specs.
func fillCache(t *testing.T, c *artifactCache, shock *artifactShock, host string, n, size int, now *time.Time) []*model.ImageSpec {
	t.Helper()
	var specs []*model.ImageSpec
	for i := range n {
		spec := shock.addImage(host, i, []byte(strings.Repeat(strconv.Itoa(i), size)))
		u, err := c.use(context.Background(), imageArtifact(spec), artifactSourceFor(host))
		if err != nil {
			t.Fatalf("fill %d: %v", i, err)
		}
		u.release()
		*now = now.Add(time.Minute)
		specs = append(specs, spec)
	}
	return specs
}

func entryExists(c *artifactCache, sha string) bool {
	_, err := os.Lstat(c.entryDir(sha))
	return err == nil
}

func TestArtifactCache_Eviction(t *testing.T) {
	shortLockPoll(t)
	const size = 1000
	setup := func(t *testing.T, cfg artifactCacheConfig) (*artifactCache, *artifactShock, string, *time.Time) {
		shock, _, host := newArtifactShock(t)
		c := newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), cfg)
		now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		c.now = func() time.Time { return now }
		c.procAlive = func(int, uint64) bool { return false }
		return c, shock, host, &now
	}
	t.Run("oldest first", func(t *testing.T) {
		c, shock, host, now := setup(t, artifactCacheConfig{MaxBytes: 2*size + 200})
		specs := fillCache(t, c, shock, host, 2, size, now)
		// Use the first again: the second is now the oldest.
		u, err := c.use(context.Background(), imageArtifact(specs[0]), artifactSourceFor(host))
		if err != nil {
			t.Fatal(err)
		}
		u.release()
		*now = now.Add(time.Minute)
		third := shock.addImage(host, 7, []byte(strings.Repeat("q", size)))
		u3, err := c.use(context.Background(), imageArtifact(third), artifactSourceFor(host))
		if err != nil {
			t.Fatal(err)
		}
		u3.release()
		if !entryExists(c, specs[0].SHA256) || entryExists(c, specs[1].SHA256) || !entryExists(c, third.SHA256) {
			t.Errorf("want entry 1 evicted (least recently used), 0 and 2 kept")
		}
	})
	t.Run("in use is kept", func(t *testing.T) {
		c, shock, host, now := setup(t, artifactCacheConfig{MaxBytes: 2*size + 200})
		specs := fillCache(t, c, shock, host, 2, size, now)
		held, err := c.use(context.Background(), imageArtifact(specs[0]), artifactSourceFor(host)) // oldest, held
		if err != nil {
			t.Fatal(err)
		}
		defer held.release()
		// Recorded as used now: make it the oldest again.
		old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		_ = os.Chtimes(filepath.Join(c.entryDir(specs[0].SHA256), artifactUsedName), old, old)
		third := shock.addImage(host, 7, []byte(strings.Repeat("q", size)))
		u, err := c.use(context.Background(), imageArtifact(third), artifactSourceFor(host))
		if err != nil {
			t.Fatal(err)
		}
		u.release()
		if !entryExists(c, specs[0].SHA256) || entryExists(c, specs[1].SHA256) {
			t.Errorf("want the held entry kept and the other one evicted")
		}
	})
	t.Run("no room: error names the limit and the entries in use", func(t *testing.T) {
		c, shock, host, now := setup(t, artifactCacheConfig{MaxBytes: size + 200})
		specs := fillCache(t, c, shock, host, 1, size, now)
		held, err := c.use(context.Background(), imageArtifact(specs[0]), artifactSourceFor(host))
		if err != nil {
			t.Fatal(err)
		}
		defer held.release()
		other := shock.addImage(host, 8, []byte(strings.Repeat("r", size)))
		_, err = c.use(context.Background(), imageArtifact(other), artifactSourceFor(host))
		if err == nil || !strings.Contains(err.Error(), "--artifact-cache-size") || !strings.Contains(err.Error(), specs[0].SHA256) {
			t.Fatalf("err = %v", err)
		}
		if !entryExists(c, specs[0].SHA256) {
			t.Error("held entry removed")
		}
	})
	t.Run("live pin is kept, dead pin is not", func(t *testing.T) {
		c, shock, host, now := setup(t, artifactCacheConfig{MaxBytes: size + 200})
		specs := fillCache(t, c, shock, host, 1, size, now)
		if err := c.pin(specs[0].SHA256, "task_1", 4242, 99); err != nil {
			t.Fatal(err)
		}
		c.procAlive = func(pid int, start uint64) bool { return pid == 4242 && start == 99 }
		other := shock.addImage(host, 8, []byte(strings.Repeat("r", size)))
		if _, err := c.use(context.Background(), imageArtifact(other), artifactSourceFor(host)); err == nil {
			t.Fatal("pinned entry evicted")
		}
		c.procAlive = func(int, uint64) bool { return false }
		u, err := c.use(context.Background(), imageArtifact(other), artifactSourceFor(host))
		if err != nil {
			t.Fatalf("after the pinned process ended: %v", err)
		}
		u.release()
		if entryExists(c, specs[0].SHA256) {
			t.Error("entry of a dead pin kept")
		}
		if _, err := os.Lstat(filepath.Join(c.dir, artifactPinsDir, specs[0].SHA256, "task_1")); !errors.Is(err, os.ErrNotExist) {
			t.Error("dead pin not removed")
		}
	})
	t.Run("min free", func(t *testing.T) {
		c, shock, host, now := setup(t, artifactCacheConfig{MinFree: 5000})
		free := int64(1_000_000)
		c.freeSpace = func(string) (int64, error) { return free, nil }
		specs := fillCache(t, c, shock, host, 2, size, now)
		free = 5000 + size + 10 // room for one more only after removing one
		free -= size
		third := shock.addImage(host, 9, []byte(strings.Repeat("s", size)))
		u, err := c.use(context.Background(), imageArtifact(third), artifactSourceFor(host))
		if err != nil {
			t.Fatal(err)
		}
		u.release()
		if entryExists(c, specs[0].SHA256) || !entryExists(c, specs[1].SHA256) {
			t.Error("want the oldest entry removed to keep the minimum free space")
		}
		free = 10
		fourth := shock.addImage(host, 10, []byte(strings.Repeat("t", size)))
		c.procAlive = func(int, uint64) bool { return false }
		if _, err := c.use(context.Background(), imageArtifact(fourth), artifactSourceFor(host)); err == nil || !strings.Contains(err.Error(), "--artifact-cache-min-free") {
			t.Errorf("err = %v, want a min-free refusal", err)
		}
	})
	t.Run("max age at start-up", func(t *testing.T) {
		c, shock, host, now := setup(t, artifactCacheConfig{MaxAge: time.Hour})
		specs := fillCache(t, c, shock, host, 2, size, now)
		// Entry 0 used long ago.
		old := now.Add(-3 * time.Hour)
		_ = os.Chtimes(filepath.Join(c.entryDir(specs[0].SHA256), artifactUsedName), old, old)
		// Unexpected names are never touched.
		_ = os.Mkdir(filepath.Join(c.dir, "not-an-entry"), 0o700)
		_ = os.WriteFile(filepath.Join(c.dir, strings.Repeat("d", 64)), []byte("file, not dir"), 0o600)
		// A stale temporary file of an interrupted download.
		stale := filepath.Join(c.entryDir(specs[1].SHA256), ".part-0123456789abcdef")
		_ = os.WriteFile(stale, []byte("x"), 0o600)
		if err := c.startup(); err != nil {
			t.Fatal(err)
		}
		if entryExists(c, specs[0].SHA256) || !entryExists(c, specs[1].SHA256) {
			t.Error("want the expired entry removed and the recent one kept")
		}
		if _, err := os.Lstat(stale); !errors.Is(err, os.ErrNotExist) {
			t.Error("stale temporary file kept")
		}
		for _, n := range []string{"not-an-entry", strings.Repeat("d", 64)} {
			if _, err := os.Lstat(filepath.Join(c.dir, n)); err != nil {
				t.Errorf("%s touched: %v", n, err)
			}
		}
	})
}

func TestOpenArtifactCache_Refusals(t *testing.T) {
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := openArtifactCache(artifactCacheConfig{Dir: link}, &digestCache{}, lg); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("symlinked cache dir: err = %v", err)
	}
	file := filepath.Join(base, "file")
	_ = os.WriteFile(file, nil, 0o600)
	if _, err := openArtifactCache(artifactCacheConfig{Dir: file}, &digestCache{}, lg); err == nil {
		t.Error("cache dir that is a file accepted")
	}
	// An existing directory with group or other access is refused, not
	// changed.
	if _, err := openArtifactCache(artifactCacheConfig{Dir: real}, &digestCache{}, lg); err == nil || !strings.Contains(err.Error(), "mode 0755") {
		t.Errorf("0755 cache dir: err = %v", err)
	}
	if fi, _ := os.Lstat(real); fi.Mode().Perm() != 0o755 {
		t.Errorf("the refused dir was changed to %v", fi.Mode().Perm())
	}
	// A subdirectory likewise.
	if err := os.Chmod(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(real, artifactLocksDir), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := openArtifactCache(artifactCacheConfig{Dir: real}, &digestCache{}, lg); err == nil || !strings.Contains(err.Error(), "mode 0750") {
		t.Errorf("0750 locks dir: err = %v", err)
	}
	if err := os.Chmod(filepath.Join(real, artifactLocksDir), 0o700); err != nil {
		t.Fatal(err)
	}
	c, err := openArtifactCache(artifactCacheConfig{Dir: real}, &digestCache{}, lg)
	if err != nil {
		t.Fatal(err)
	}
	// A missing one is created 0700.
	created := filepath.Join(base, "new", "cache")
	if _, err := openArtifactCache(artifactCacheConfig{Dir: created}, &digestCache{}, lg); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(created); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("created dir: %v, %v; want mode 0700", fi, err)
	}
	if _, ok := c.shaOfImage(filepath.Join(c.dir, strings.Repeat("e", 64), artifactImageName)); !ok {
		t.Error("shaOfImage")
	}
	if _, ok := c.shaOfImage(filepath.Join(c.dir, "x", artifactImageName)); ok {
		t.Error("shaOfImage accepted a bad name")
	}
}
