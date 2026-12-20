package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// Artifact cache (--artifact-cache-dir): container images stored as Shock
// nodes (RuntimeHints.Image), fetched once per host and kept for later tasks
// within a size limit. One host only: the locks are flock(2) locks, which a
// start-up probe checks (openArtifactCache).
//
// Layout, below the cache dir (0700):
//
//	<sha256>/image.sif        the image, 0444 once verified
//	<sha256>/image.md5        the MD5 of the downloaded bytes (hex), 0444
//	<sha256>/.used            its mtime is the entry's last use
//	<sha256>/.part-<hex>      a download in progress (preallocated)
//	locks/<sha256>.use        shared by every task using the entry, for the task's life
//	locks/<sha256>.fetch      exclusive while the entry is checked and downloaded
//	locks/cache.lock          exclusive around scan + evict + reserve
//	pins/<sha256>/<task id>   a service's process (pid start-time): kept while it lives
//
// Lock files are never unlinked and no lock is ever converted. Order: shared
// on use, then exclusive on fetch (then cache.lock for the room); the evictor
// takes cache.lock, then tries use exclusively without blocking. Only names
// of the expected form are ever touched or removed; nothing follows a
// symbolic link.

const (
	artifactImageName     = "image.sif"
	artifactMD5Name       = "image.md5"
	artifactUsedName      = ".used"
	artifactPartPrefix    = ".part-"
	artifactLocksDir      = "locks"
	artifactPinsDir       = "pins"
	artifactCacheLockName = "cache.lock"
	artifactProbeLockName = "probe.lock"

	// artifactFirstByteTimeout is how long a fetch waits for the first byte:
	// Shock restores a node evicted to S3 before it answers.
	artifactFirstByteTimeout = 30 * time.Minute

	// artifactPinMaxBytes caps a pin file read.
	artifactPinMaxBytes = 256
)

// artifactLockPoll is how often a blocked lock is tried again; a variable
// so tests can shrink it.
var artifactLockPoll = 100 * time.Millisecond

// artifactSHAPattern is an entry name: a lower-case hex SHA-256.
var artifactSHAPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// artifactPartPattern is the name of a download in progress.
var artifactPartPattern = regexp.MustCompile(`^\.part-[0-9a-f]{16}$`)

// artifactSource is the Shock client a use authorises and fetches with: a
// staging.ShockStager carrying the task's credential bound to the image's
// host (WithTokenForHost).
type artifactSource interface {
	GetNodeRetry(ctx context.Context, host, nodeID string, opts staging.StageOptions) (*staging.ShockNode, error)
	FetchVerified(ctx context.Context, host, nodeID string, f *os.File, want staging.VerifiedFetch, opts staging.StageOptions) (staging.FetchedFile, error)
}

// artifactCacheConfig configures openArtifactCache.
type artifactCacheConfig struct {
	Dir      string        // the cache directory (created 0700 when missing)
	MaxBytes int64         // size limit of the entries (0 = none)
	MinFree  int64         // free space to keep on the cache's file system (0 = none)
	MaxAge   time.Duration // remove entries unused for longer (0 = never)
}

// artifactCache is a worker's artifact cache.
type artifactCache struct {
	dir       string // absolute, symlinks resolved
	maxBytes  int64
	minFree   int64
	maxAge    time.Duration
	digests   *digestCache
	firstByte time.Duration
	logger    *slog.Logger

	// Injectable for tests.
	now       func() time.Time
	freeSpace func(dir string) (int64, error)
	procAlive func(pid int, startTime uint64) bool
}

// artifactUse is a task's use of a cached image: the shared use lock is
// held until release.
type artifactUse struct {
	path string // <cache>/<sha>/image.sif
	sha  string
	lock *os.File
	once sync.Once
}

// release ends the use (idempotent; nil-safe).
func (u *artifactUse) release() {
	if u == nil {
		return
	}
	u.once.Do(func() {
		if u.lock != nil {
			_ = unlockFile(u.lock)
		}
	})
}

// openArtifactCache opens (creating when missing) the cache directory: it
// must not be a symbolic link and is set to 0700; its locks and pins
// directories likewise. A probe checks that flock(2) locks are enforced on
// its file system (a second, exclusive lock on a file held shared must be
// refused); without that the cache is refused.
func openArtifactCache(cfg artifactCacheConfig, digests *digestCache, logger *slog.Logger) (*artifactCache, error) {
	if cfg.Dir == "" {
		return nil, errors.New("artifact cache: no directory")
	}
	if cfg.MaxBytes < 0 || cfg.MinFree < 0 || cfg.MaxAge < 0 {
		return nil, errors.New("artifact cache: negative size, free space or age")
	}
	abs, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return nil, fmt.Errorf("artifact cache %s: %w", cfg.Dir, err)
	}
	if err := makePrivateDir(abs, true); err != nil {
		return nil, fmt.Errorf("artifact cache: %w", err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("artifact cache %s: %w", abs, err)
	}
	for _, sub := range []string{artifactLocksDir, artifactPinsDir} {
		if err := makePrivateDir(filepath.Join(real, sub), false); err != nil {
			return nil, fmt.Errorf("artifact cache: %w", err)
		}
	}
	c := &artifactCache{
		dir:       real,
		maxBytes:  cfg.MaxBytes,
		minFree:   cfg.MinFree,
		maxAge:    cfg.MaxAge,
		digests:   digests,
		firstByte: artifactFirstByteTimeout,
		logger:    logger,
		now:       time.Now,
		freeSpace: fsFreeBytes,
		procAlive: pinProcessAlive,
	}
	if err := c.probeLocks(); err != nil {
		return nil, err
	}
	return c, nil
}

// makePrivateDir creates dir with mode 0700 (with its parents when parents)
// or checks an existing one: a directory, not a symbolic link; set to 0700.
func makePrivateDir(dir string, parents bool) error {
	var err error
	if parents {
		err = os.MkdirAll(filepath.Dir(dir), 0o755)
		if err == nil {
			err = os.Mkdir(dir, 0o700)
		}
	} else {
		err = os.Mkdir(dir, 0o700)
	}
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symbolic link", dir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return os.Chmod(dir, 0o700)
}

// probeLocks checks that flock(2) is enforced on the cache's file system:
// with a shared lock held on the probe file, an exclusive lock through
// another descriptor must be refused.
func (c *artifactCache) probeLocks() error {
	path := filepath.Join(c.dir, artifactLocksDir, artifactProbeLockName)
	shared, err := c.tryLock(path, syscall.LOCK_SH)
	if err != nil {
		return fmt.Errorf("artifact cache %s: %w(2) does not work on its file system: %w", c.dir, errArtifactFlock, err)
	}
	defer unlockFile(shared)
	excl, err := c.tryLock(path, syscall.LOCK_EX)
	if err == nil {
		_ = unlockFile(excl)
		return fmt.Errorf("artifact cache %s: %w(2) locks are not enforced on its file system (an exclusive lock was granted next to a shared one); use a local directory", c.dir, errArtifactFlock)
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		return fmt.Errorf("artifact cache %s: %w(2) probe: %w", c.dir, errArtifactFlock, err)
	}
	return nil
}

// openCacheFile opens (creating, 0600) a lock or marker file of the cache,
// never through a symbolic link.
func openCacheFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
}

// tryLock locks path (openCacheFile) with how without blocking.
func (c *artifactCache) tryLock(path string, how int) (*os.File, error) {
	f, err := openCacheFile(path)
	if err != nil {
		return nil, err
	}
	if err := flock(f, how|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// lockWait locks path with how, polling without blocking until it gets the
// lock or ctx ends.
func (c *artifactCache) lockWait(ctx context.Context, path string, how int) (*os.File, error) {
	f, err := openCacheFile(path)
	if err != nil {
		return nil, err
	}
	for {
		err := flock(f, how|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(artifactLockPoll):
		}
	}
}

func (c *artifactCache) lockPath(name string) string {
	return filepath.Join(c.dir, artifactLocksDir, name)
}

// entryDir is the directory of the entry sha.
func (c *artifactCache) entryDir(sha string) string { return filepath.Join(c.dir, sha) }

// imagePath is the cached image of the entry sha.
func (c *artifactCache) imagePath(sha string) string {
	return filepath.Join(c.dir, sha, artifactImageName)
}

// artifactAuthError is a use refused by Shock or by the node's metadata
// (final: retrying with the same credential would not help).
type artifactAuthError struct{ msg string }

func (e *artifactAuthError) Error() string { return e.msg }

// use returns the cached image of spec for one task, holding its shared use
// lock until the returned use is released. On every use, a hit included,
// the node is read with src (the task's credential, bound to the image's
// host): Shock must answer 200 with the node's size equal to the tool's
// size_bytes (when given) and to the entry, and the node's sha256 equal to
// the expected one, or (without a sha256 on the node) its md5 equal to the
// MD5 recorded at the entry's download. A node with neither checksum costs a
// full download (the task's own read of the bytes). A missing, wrong or
// changed entry is downloaded (verified) after making room. Shock not
// reachable: refused (fail closed).
func (c *artifactCache) use(ctx context.Context, spec *model.ImageSpec, src artifactSource) (_ *artifactUse, retErr error) {
	if spec == nil || !artifactSHAPattern.MatchString(spec.SHA256) {
		return nil, errors.New("artifact cache: invalid image sha256")
	}
	sha := spec.SHA256
	useLock, err := c.lockWait(ctx, c.lockPath(sha+".use"), syscall.LOCK_SH)
	if err != nil {
		return nil, fmt.Errorf("artifact cache: lock image %s: %w", sha, err)
	}
	defer func() {
		if retErr != nil {
			_ = unlockFile(useLock)
		}
	}()

	node, err := src.GetNodeRetry(ctx, spec.Host, spec.NodeID, staging.StageOptions{})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		switch st := staging.ShockHTTPStatus(err); st {
		case 401, 403, 404:
			return nil, &artifactAuthError{msg: fmt.Sprintf("image node %s on %s: Shock refused the task's credential (HTTP %d): %v", spec.NodeID, spec.Host, st, err)}
		}
		return nil, fmt.Errorf("image node %s on %s: cannot read the node to authorise the image (not started): %w", spec.NodeID, spec.Host, err)
	}
	size := node.File.Size
	if size < 0 {
		return nil, &artifactAuthError{msg: fmt.Sprintf("image node %s on %s reports a negative size", spec.NodeID, spec.Host)}
	}
	if spec.SizeBytes > 0 && size != spec.SizeBytes {
		return nil, &artifactAuthError{msg: fmt.Sprintf("image node %s on %s holds %d bytes; the tool's gowe:Image.size_bytes is %d", spec.NodeID, spec.Host, size, spec.SizeBytes)}
	}
	nodeSHA := strings.ToLower(node.File.Checksum["sha256"])
	nodeMD5 := strings.ToLower(node.File.Checksum["md5"])
	if nodeSHA != "" && nodeSHA != sha {
		return nil, &artifactAuthError{msg: fmt.Sprintf("image node %s on %s does not hold the expected sha256 %s", spec.NodeID, spec.Host, sha)}
	}

	path := c.imagePath(sha)
	for attempt := 0; ; attempt++ {
		// Checked under the shared use lock only (hashing a large image never
		// holds up another task's fetch of the same entry).
		ent, err := c.inspect(path, size, sha)
		if err != nil {
			return nil, err
		}
		forceFull := false
		if ent.ok {
			if nodeSHA == sha || (nodeSHA == "" && nodeMD5 != "" && ent.md5 == nodeMD5) {
				c.touchUsed(sha)
				return &artifactUse{path: path, sha: sha, lock: useLock}, nil
			}
			// No checksum to compare: only a full download shows the task
			// may read these bytes.
			forceFull = true
		}
		if attempt >= 2 {
			return nil, fmt.Errorf("artifact cache: image %s keeps changing while it is checked", sha)
		}
		fetchLock, err := c.lockWait(ctx, c.lockPath(sha+".fetch"), syscall.LOCK_EX)
		if err != nil {
			return nil, fmt.Errorf("artifact cache: lock image %s for download: %w", sha, err)
		}
		// Another task may have placed or replaced the entry meanwhile: look
		// again (under the use lock only).
		if id, _ := entryIdentity(path); id != ent.identity && !forceFull {
			_ = unlockFile(fetchLock)
			continue
		}
		if ent.bad {
			c.removeEntryFiles(sha, artifactImageName, artifactMD5Name)
		}
		err = c.download(ctx, spec, size, src, forceFull)
		_ = unlockFile(fetchLock)
		if err != nil {
			return nil, err
		}
		if forceFull {
			// Placed earlier and verified now by the task's own download.
			c.touchUsed(sha)
			return &artifactUse{path: path, sha: sha, lock: useLock}, nil
		}
	}
}

// entryState is what inspect found of an entry's image.
type entryState struct {
	ok       bool   // regular file, the size, the sha256
	bad      bool   // present but wrong (a link, another size, another sha256)
	md5      string // recorded md5 ("" = none)
	identity string // the file's identity when inspected ("" = missing)
}

// entryIdentity is the identity of a regular file at path ("" when missing
// or not a regular file).
func entryIdentity(path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", nil
	}
	id, _ := fileIdentity(path)
	return id, nil
}

// inspect checks the image at path: a regular file (not a link) of size
// bytes whose SHA-256 (digest cache: hashed once per worker process and
// again whenever the file's identity changes) is sha.
func (c *artifactCache) inspect(path string, size int64, sha string) (entryState, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return entryState{}, nil
	}
	if err != nil {
		return entryState{}, fmt.Errorf("artifact cache: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return entryState{bad: true}, nil
	}
	id, _ := fileIdentity(path)
	st := entryState{identity: id}
	if fi.Size() != size {
		st.bad = true
		return st, nil
	}
	d, err := c.digests.digest(path)
	if err != nil {
		return entryState{}, fmt.Errorf("artifact cache: hash image %s: %w", sha, err)
	}
	if d != sha {
		c.logger.Warn("cached image has another sha256 than its name; downloading it again", "sha256", sha)
		st.bad = true
		return st, nil
	}
	st.ok = true
	st.md5 = c.readMD5(sha)
	return st, nil
}

// readMD5 returns the recorded md5 of the entry sha ("" when none).
func (c *artifactCache) readMD5(sha string) string {
	f, err := os.OpenFile(filepath.Join(c.entryDir(sha), artifactMD5Name), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 64))
	s := strings.TrimSpace(string(b))
	if len(s) != 32 {
		return ""
	}
	if _, err := hex.DecodeString(s); err != nil {
		return ""
	}
	return strings.ToLower(s)
}

// download fetches spec's image (size bytes) into its entry with src:
// room is made and the temporary file preallocated under the cache lock,
// then the verified fetch runs, then the file is made read-only and renamed
// into place. keepExisting: an image already in place stays (the download
// only proved the task may read it); the temporary file is removed. Called
// with the entry's fetch lock held.
func (c *artifactCache) download(ctx context.Context, spec *model.ImageSpec, size int64, src artifactSource, keepExisting bool) error {
	sha := spec.SHA256
	part, err := c.reserve(ctx, sha, size)
	if err != nil {
		return err
	}
	partPath := part.Name()
	got, err := src.FetchVerified(ctx, spec.Host, spec.NodeID, part, staging.VerifiedFetch{
		Size: size, SHA256: sha, FirstByteTimeout: c.firstByte,
	}, staging.StageOptions{})
	if err == nil {
		err = part.Chmod(0o444)
	}
	if cerr := part.Close(); err == nil && cerr != nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(partPath)
		if errors.Is(err, staging.ErrShockChecksumMismatch) {
			return &artifactAuthError{msg: fmt.Sprintf("image node %s on %s: the downloaded file does not have the expected sha256 %s", spec.NodeID, spec.Host, sha)}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if st := staging.ShockHTTPStatus(err); st == 401 || st == 403 || st == 404 {
			return &artifactAuthError{msg: fmt.Sprintf("image node %s on %s: Shock refused the download (HTTP %d): %v", spec.NodeID, spec.Host, st, err)}
		}
		return fmt.Errorf("image node %s on %s: download: %w", spec.NodeID, spec.Host, err)
	}
	if c.readMD5(sha) == "" {
		if err := c.writeMD5(sha, got.MD5); err != nil {
			c.logger.Warn("image md5 not recorded; a later use needs the node's sha256 or a full download", "sha256", sha, "error", err)
		}
	}
	path := c.imagePath(sha)
	if keepExisting {
		if id, _ := entryIdentity(path); id != "" {
			_ = os.Remove(partPath)
			return nil
		}
	}
	if err := os.Rename(partPath, path); err != nil {
		_ = os.Remove(partPath)
		return fmt.Errorf("artifact cache: place image %s: %w", sha, err)
	}
	c.digests.remember(path, sha)
	c.logger.Info("image fetched into the artifact cache", "sha256", sha, "node_id", spec.NodeID, "host", spec.Host, "bytes", got.Size)
	return nil
}

// writeMD5 records the md5 of the entry's download (0444, via a temporary
// file renamed into place).
func (c *artifactCache) writeMD5(sha, md5 string) error {
	dir := c.entryDir(sha)
	f, err := createPart(dir)
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.WriteString(md5 + "\n")
	if err == nil {
		err = f.Chmod(0o444)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, artifactMD5Name))
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// createPart creates a new temporary file ".part-<16 hex>" in dir, 0600,
// O_EXCL|O_NOFOLLOW.
func createPart(dir string) (*os.File, error) {
	for i := 0; i < 10; i++ {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, err
		}
		p := filepath.Join(dir, artifactPartPrefix+hex.EncodeToString(b[:]))
		f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	return nil, errors.New("no free temporary file name")
}

// reserve makes room for size bytes of the entry sha and creates its
// preallocated temporary file, all under the cache lock, so concurrent
// fetches (also of other worker processes on this host) see each other's
// reservations.
func (c *artifactCache) reserve(ctx context.Context, sha string, size int64) (*os.File, error) {
	lock, err := c.lockWait(ctx, c.lockPath(artifactCacheLockName), syscall.LOCK_EX)
	if err != nil {
		return nil, fmt.Errorf("artifact cache: lock: %w", err)
	}
	defer unlockFile(lock)
	if err := c.evictLocked(size, sha); err != nil {
		return nil, err
	}
	if err := makePrivateDir(c.entryDir(sha), false); err != nil {
		return nil, fmt.Errorf("artifact cache: %w", err)
	}
	f, err := createPart(c.entryDir(sha))
	if err != nil {
		return nil, fmt.Errorf("artifact cache: %w", err)
	}
	if err := staging.PreallocateFile(f, size); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, fmt.Errorf("artifact cache: no room for the image (%d bytes) on the cache's file system: %w", size, err)
	}
	return f, nil
}

// cacheEntry is an entry found by a scan.
type cacheEntry struct {
	sha      string
	bytes    int64
	lastUsed time.Time
}

// scan lists the entries (names of the expected form only, directories,
// not links) with their size and last use.
func (c *artifactCache) scan() ([]cacheEntry, error) {
	des, err := os.ReadDir(c.dir)
	if err != nil {
		return nil, fmt.Errorf("artifact cache: %w", err)
	}
	var out []cacheEntry
	for _, de := range des {
		if !artifactSHAPattern.MatchString(de.Name()) || de.Type() != fs.ModeDir {
			continue
		}
		e := cacheEntry{sha: de.Name()}
		dir := c.entryDir(e.sha)
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var newest time.Time
		for _, f := range files {
			fi, err := os.Lstat(filepath.Join(dir, f.Name()))
			if err != nil || !fi.Mode().IsRegular() {
				continue
			}
			e.bytes += fi.Size()
			if f.Name() == artifactUsedName {
				e.lastUsed = fi.ModTime()
			}
			if fi.ModTime().After(newest) {
				newest = fi.ModTime()
			}
		}
		if e.lastUsed.IsZero() {
			e.lastUsed = newest
		}
		out = append(out, e)
	}
	return out, nil
}

// evictLocked removes entries, called with the cache lock held: every entry
// unused for longer than the maximum age, then the least recently used ones
// until need more bytes fit within the size limit and leave the minimum
// free space. An entry is removed only when its use lock can be taken
// exclusively without blocking and no live pin holds it; keep (the entry
// being fetched) never is. When the room cannot be made, the error names
// the limits and the entries in use.
func (c *artifactCache) evictLocked(need int64, keep string) error {
	entries, err := c.scan()
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].lastUsed.Before(entries[j].lastUsed) })
	var total int64
	for _, e := range entries {
		total += e.bytes
	}
	free := int64(-1)
	if c.minFree > 0 {
		if free, err = c.freeSpace(c.dir); err != nil {
			return fmt.Errorf("artifact cache: cannot read the free space of its file system (--artifact-cache-min-free): %w", err)
		}
	}
	fits := func() bool {
		return (c.maxBytes == 0 || total+need <= c.maxBytes) && (c.minFree == 0 || free-need >= c.minFree)
	}
	now := c.now()
	var inUse []string
	for _, e := range entries {
		expired := c.maxAge > 0 && now.Sub(e.lastUsed) > c.maxAge
		if e.sha == keep || (!expired && fits()) {
			continue
		}
		if !c.tryEvict(e.sha) {
			inUse = append(inUse, e.sha)
			continue
		}
		total -= e.bytes
		if free >= 0 {
			free += e.bytes
		}
		c.logger.Info("artifact cache entry removed", "sha256", e.sha, "bytes", e.bytes, "last_used", e.lastUsed.UTC().Format(time.RFC3339), "expired", expired)
	}
	if need > 0 && !fits() {
		msg := fmt.Sprintf("artifact cache %s cannot make room for an image of %d bytes", c.dir, need)
		if c.maxBytes > 0 {
			msg += fmt.Sprintf("; limit %d bytes (--artifact-cache-size), %d in use by entries", c.maxBytes, total)
		}
		if c.minFree > 0 {
			msg += fmt.Sprintf("; keeping %d bytes free (--artifact-cache-min-free), %d free", c.minFree, free)
		}
		if len(inUse) > 0 {
			msg += "; entries in use: " + strings.Join(inUse, ", ")
		}
		return errors.New(msg)
	}
	return nil
}

// tryEvict removes the entry sha when nothing uses it: its use lock taken
// exclusively without blocking, and no live pin.
func (c *artifactCache) tryEvict(sha string) bool {
	lock, err := c.tryLock(c.lockPath(sha+".use"), syscall.LOCK_EX)
	if err != nil {
		return false
	}
	defer unlockFile(lock)
	if c.pinned(sha) {
		return false
	}
	dir := c.entryDir(sha)
	des, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	var names []string
	for _, de := range des {
		names = append(names, de.Name())
	}
	c.removeEntryFiles(sha, names...)
	if err := os.Remove(dir); err != nil {
		c.logger.Warn("artifact cache entry not removed completely (unexpected files left)", "sha256", sha, "error", err)
		return false
	}
	_ = os.Remove(filepath.Join(c.dir, artifactPinsDir, sha)) // empty once its dead pins are gone
	return true
}

// removeEntryFiles removes the named files of the entry sha that have an
// expected name (image, md5, last-use marker, temporary files). os.Remove
// removes a link itself, never its target.
func (c *artifactCache) removeEntryFiles(sha string, names ...string) {
	dir := c.entryDir(sha)
	for _, n := range names {
		if n == artifactImageName || n == artifactMD5Name || n == artifactUsedName || artifactPartPattern.MatchString(n) {
			if err := os.Remove(filepath.Join(dir, n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				c.logger.Warn("artifact cache file not removed", "sha256", sha, "file", n, "error", err)
			}
		}
	}
}

// touchUsed records a use of the entry sha (the .used marker's mtime).
func (c *artifactCache) touchUsed(sha string) {
	p := filepath.Join(c.entryDir(sha), artifactUsedName)
	f, err := openCacheFile(p)
	if err != nil {
		c.logger.Debug("artifact cache: last use not recorded", "sha256", sha, "error", err)
		return
	}
	_ = f.Close()
	now := c.now()
	_ = os.Chtimes(p, now, now)
}

// startup runs at the worker's start (after services were taken up): it
// removes the temporary files of interrupted downloads (under each entry's
// fetch lock, skipped while another process downloads it) and evicts what
// the age and size limits require.
func (c *artifactCache) startup() error {
	des, err := os.ReadDir(c.dir)
	if err != nil {
		return fmt.Errorf("artifact cache: %w", err)
	}
	for _, de := range des {
		if !artifactSHAPattern.MatchString(de.Name()) || de.Type() != fs.ModeDir {
			continue
		}
		sha := de.Name()
		lock, err := c.tryLock(c.lockPath(sha+".fetch"), syscall.LOCK_EX)
		if err != nil {
			continue
		}
		files, _ := os.ReadDir(c.entryDir(sha))
		var parts []string
		for _, f := range files {
			if artifactPartPattern.MatchString(f.Name()) {
				parts = append(parts, f.Name())
			}
		}
		c.removeEntryFiles(sha, parts...)
		_ = unlockFile(lock)
	}
	lock, err := c.lockWait(context.Background(), c.lockPath(artifactCacheLockName), syscall.LOCK_EX)
	if err != nil {
		return fmt.Errorf("artifact cache: lock: %w", err)
	}
	defer unlockFile(lock)
	return c.evictLocked(0, "")
}

// Pins: a service's image stays while the service's process lives, also
// after the worker that launched it exited (--keep-services). A pin is
// pins/<sha>/<task id> holding "<pid> <start time>".

// pin records that the service task taskID (process pid, started at
// startTime, /proc stat field 22) uses the entry sha.
func (c *artifactCache) pin(sha, taskID string, pid int, startTime uint64) error {
	if !artifactSHAPattern.MatchString(sha) || !validServiceTaskID(taskID) {
		return errors.New("artifact cache: invalid pin")
	}
	dir := filepath.Join(c.dir, artifactPinsDir, sha)
	if err := makePrivateDir(dir, false); err != nil {
		return fmt.Errorf("artifact cache: %w", err)
	}
	f, err := createPart(dir)
	if err != nil {
		return fmt.Errorf("artifact cache: pin: %w", err)
	}
	tmp := f.Name()
	_, err = fmt.Fprintf(f, "%d %d\n", pid, startTime)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, taskID))
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("artifact cache: pin: %w", err)
	}
	return nil
}

// unpin removes the pin of taskID on sha.
func (c *artifactCache) unpin(sha, taskID string) {
	if !artifactSHAPattern.MatchString(sha) || !validServiceTaskID(taskID) {
		return
	}
	_ = os.Remove(filepath.Join(c.dir, artifactPinsDir, sha, taskID))
}

// pinned reports whether a live pin holds the entry sha; pins of processes
// that are gone are removed. A pin that cannot be read or parsed holds the
// entry (WARN: remove it by hand once its service is gone).
func (c *artifactCache) pinned(sha string) bool {
	dir := filepath.Join(c.dir, artifactPinsDir, sha)
	des, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	held := false
	for _, de := range des {
		name := de.Name()
		if !validServiceTaskID(name) || artifactPartPattern.MatchString(name) {
			continue
		}
		p := filepath.Join(dir, name)
		pid, start, err := readPin(p)
		if err != nil {
			c.logger.Warn("artifact cache pin not readable; its entry is kept", "pin", p, "error", err)
			held = true
			continue
		}
		if c.procAlive(pid, start) {
			held = true
			continue
		}
		_ = os.Remove(p)
	}
	return held
}

// readPin reads a pin file (never through a link).
func readPin(p string) (int, uint64, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, artifactPinMaxBytes))
	if err != nil {
		return 0, 0, err
	}
	fields := strings.Fields(string(b))
	if len(fields) != 2 {
		return 0, 0, errors.New("want \"<pid> <start time>\"")
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return 0, 0, errors.New("invalid pid")
	}
	start, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, 0, errors.New("invalid start time")
	}
	return pid, start, nil
}

// pinProcessAlive reports whether process pid with that start time runs
// (not a zombie). Unknown (no /proc, a read error other than a missing
// process) counts as alive.
func pinProcessAlive(pid int, startTime uint64) bool {
	ps, err := readProcStat(pid)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ESRCH)
	}
	return ps.startTime == startTime && ps.state != "Z" && ps.state != "X"
}

// adoptUse takes up the use of a cached image an adopted service runs
// (its state file's image path): the shared use lock, without a fetch or a
// Shock request. nil when path is not an image of this cache.
func (c *artifactCache) adoptUse(ctx context.Context, path string) (*artifactUse, error) {
	sha, ok := c.shaOfImage(path)
	if !ok {
		return nil, fmt.Errorf("%s is not an image of the artifact cache %s", path, c.dir)
	}
	lock, err := c.lockWait(ctx, c.lockPath(sha+".use"), syscall.LOCK_SH)
	if err != nil {
		return nil, err
	}
	return &artifactUse{path: path, sha: sha, lock: lock}, nil
}

// shaOfImage returns the entry of an image path of this cache.
func (c *artifactCache) shaOfImage(path string) (string, bool) {
	rel, err := filepath.Rel(c.dir, path)
	if err != nil {
		return "", false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 2 || parts[1] != artifactImageName || !artifactSHAPattern.MatchString(parts[0]) {
		return "", false
	}
	return parts[0], true
}

// remember records sha as the digest of path at its current identity (the
// downloader hashed the bytes as it wrote them).
func (c *digestCache) remember(path, sha string) {
	if c == nil {
		return
	}
	key, ok := fileIdentity(path)
	if !ok {
		return
	}
	c.mu.Lock()
	if c.m == nil {
		c.m = make(map[string]string)
	}
	c.m[path+"|"+key] = sha
	c.mu.Unlock()
}
