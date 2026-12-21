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

	"golang.org/x/sys/unix"

	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// Artifact cache (--artifact-cache-dir): container images stored as Shock
// nodes (RuntimeHints.Image) and fetch datasets (SquashFS files, mode fetch
// of gowe:ResourceData), fetched once per host and kept for later tasks
// within a size limit. One host only: the locks are flock(2) locks, which a
// start-up probe checks (openArtifactCache). Every artifact is stored the
// same way, by its sha256, whatever it is used as (the same bytes used as an
// image by one task and as a dataset by another are one entry).
//
// Layout, below the cache dir (0700, owned by the worker's user):
//
//	<sha256>/image.sif        the artifact (image or dataset), 0444 once verified
//	<sha256>/image.md5        the MD5 of the downloaded bytes (hex), 0444
//	<sha256>/.used            its mtime is the entry's last use
//	<sha256>/.part-<hex>      a download in progress (preallocated)
//	<sha256>/.verify-<hex>    a verification download (not counted, never evicted for)
//	locks/<sha256>.use        shared by every task using the entry, for the task's life
//	locks/<sha256>.fetch      exclusive while the entry is checked and downloaded
//	locks/cache.lock          exclusive around scan + evict + reserve
//	pins/<sha256>/<task id>   a service's process (pid start-time): kept while it lives
//
// Lock files are never unlinked and no lock is ever converted. Order: shared
// on use, then exclusive on fetch (then cache.lock for the room); the evictor
// takes cache.lock, then tries use exclusively without blocking. Only names
// of the expected form are ever touched or removed, and every directory of
// the cache is opened from the cache's own descriptor without following a
// symbolic link (openDir); files are created, renamed and removed relative
// to that descriptor, so nothing outside the cache is ever reached.

const (
	artifactImageName     = "image.sif"
	artifactMD5Name       = "image.md5"
	artifactUsedName      = ".used"
	artifactPartPrefix    = ".part-"
	artifactVerifyPrefix  = ".verify-"
	artifactLocksDir      = "locks"
	artifactPinsDir       = "pins"
	artifactCacheLockName = "cache.lock"
	artifactProbeLockName = "probe.lock"

	// artifactFirstByteTimeout is how long a fetch waits for the first byte:
	// Shock restores a node evicted to S3 before it answers.
	artifactFirstByteTimeout = 30 * time.Minute

	// artifactPinMaxBytes caps a pin file read.
	artifactPinMaxBytes = 256

	// artifactStalePinPart is the age after which the start-up sweep
	// removes a pin's temporary file (a pin being written by another worker
	// process at that moment is younger).
	artifactStalePinPart = time.Minute
)

// artifactLockPoll is how often a blocked lock is tried again; a variable
// so tests can shrink it.
var artifactLockPoll = 100 * time.Millisecond

// artifactSHAPattern is an entry name: a lower-case hex SHA-256.
var artifactSHAPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// artifactPartPattern is the name of a download in progress.
var artifactPartPattern = regexp.MustCompile(`^\.part-[0-9a-f]{16}$`)

// artifactVerifyPattern is the name of a verification download.
var artifactVerifyPattern = regexp.MustCompile(`^\.verify-[0-9a-f]{16}$`)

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

// openArtifactCache opens (creating when missing) the cache directory: an
// existing one must be a directory (not a symbolic link) owned by the
// worker's user with no group or other permission; its locks and pins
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
	if err := makePrivateRoot(abs); err != nil {
		return nil, fmt.Errorf("artifact cache: %w", err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("artifact cache %s: %w", abs, err)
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
	root, err := c.openDir()
	if err != nil {
		return nil, fmt.Errorf("artifact cache: %w", err)
	}
	defer root.Close()
	for _, sub := range []string{artifactLocksDir, artifactPinsDir} {
		if err := mkPrivateAt(root, sub); err != nil {
			return nil, fmt.Errorf("artifact cache: %w", err)
		}
	}
	if err := c.probeLocks(); err != nil {
		return nil, err
	}
	return c, nil
}

// makePrivateRoot creates dir (its parents 0755, dir itself 0700) or checks
// an existing one: a directory, not a symbolic link, owned by the worker's
// user, without group or other permission bits. It is never changed.
func makePrivateRoot(dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(dir), err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		return &fs.PathError{Op: "lstat", Path: dir, Err: err}
	}
	return checkPrivateDir(dir, &st)
}

// checkPrivateDir checks st (of path, not followed) is a directory owned by
// the worker's user with no group or other permission bit.
func checkPrivateDir(path string, st *unix.Stat_t) error {
	switch {
	case uint32(st.Mode)&unix.S_IFMT == unix.S_IFLNK:
		return fmt.Errorf("%s is a symbolic link", path)
	case uint32(st.Mode)&unix.S_IFMT != unix.S_IFDIR:
		return fmt.Errorf("%s is not a directory", path)
	case int(st.Uid) != os.Getuid():
		return fmt.Errorf("%s is owned by uid %d, not by the worker's user (uid %d)", path, st.Uid, os.Getuid())
	case uint32(st.Mode)&0o077 != 0:
		return fmt.Errorf("%s has mode %#o: it must grant no group or other access (chmod 700)", path, uint32(st.Mode)&0o777)
	}
	return nil
}

// dirFlags open a directory without following a symbolic link.
const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// openDir opens the cache directory, or its subdirectory elems (one name
// per level), each level relative to the one above without following a
// symbolic link.
func (c *artifactCache) openDir(elems ...string) (*os.File, error) {
	fd, err := unix.Open(c.dir, dirFlags, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: c.dir, Err: err}
	}
	for i, e := range elems {
		nfd, err := unix.Openat(fd, e, dirFlags, 0)
		_ = unix.Close(fd)
		if err != nil {
			return nil, &fs.PathError{Op: "open", Path: filepath.Join(append([]string{c.dir}, elems[:i+1]...)...), Err: err}
		}
		fd = nfd
	}
	return os.NewFile(uintptr(fd), filepath.Join(append([]string{c.dir}, elems...)...)), nil
}

// dfd is d's descriptor.
func dfd(d *os.File) int { return int(d.Fd()) }

// mkPrivateAt creates the directory name (0700) in d, or checks the
// existing one (checkPrivateDir).
func mkPrivateAt(d *os.File, name string) error {
	path := filepath.Join(d.Name(), name)
	if err := unix.Mkdirat(dfd(d), name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return &fs.PathError{Op: "mkdir", Path: path, Err: err}
	}
	var st unix.Stat_t
	if err := unix.Fstatat(dfd(d), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &fs.PathError{Op: "lstat", Path: path, Err: err}
	}
	return checkPrivateDir(path, &st)
}

// statAt is name in d, not followed.
func statAt(d *os.File, name string) (unix.Stat_t, error) {
	var st unix.Stat_t
	err := unix.Fstatat(dfd(d), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	return st, err
}

// statMtime is the modification time of st.
func statMtime(st unix.Stat_t) time.Time { return time.Unix(st.Mtim.Unix()) }

// isDirStat and isRegStat report the type of st.
func isDirStat(st unix.Stat_t) bool { return uint32(st.Mode)&unix.S_IFMT == unix.S_IFDIR }
func isRegStat(st unix.Stat_t) bool { return uint32(st.Mode)&unix.S_IFMT == unix.S_IFREG }

// openAt opens name in d (never through a symbolic link).
func openAt(d *os.File, name string, flags int, mode uint32) (*os.File, error) {
	fd, err := unix.Openat(dfd(d), name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: filepath.Join(d.Name(), name), Err: err}
	}
	return os.NewFile(uintptr(fd), filepath.Join(d.Name(), name)), nil
}

// unlinkAt removes the file (or, with dir, the empty directory) name in d;
// a symbolic link is removed itself, never its target.
func unlinkAt(d *os.File, name string, dir bool) error {
	flags := 0
	if dir {
		flags = unix.AT_REMOVEDIR
	}
	if err := unix.Unlinkat(dfd(d), name, flags); err != nil {
		return &fs.PathError{Op: "remove", Path: filepath.Join(d.Name(), name), Err: err}
	}
	return nil
}

// probeLocks checks that flock(2) is enforced on the cache's file system:
// with a shared lock held on the probe file, an exclusive lock through
// another descriptor must be refused.
func (c *artifactCache) probeLocks() error {
	path := c.lockPath(artifactProbeLockName)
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

// openLockFile opens (creating, 0600) the lock file path (c.lockPath) in
// the locks directory, reached without following a symbolic link.
func (c *artifactCache) openLockFile(path string) (*os.File, error) {
	if filepath.Dir(path) != filepath.Join(c.dir, artifactLocksDir) {
		return nil, fmt.Errorf("artifact cache: %s is not a lock file of the cache", path)
	}
	d, err := c.openDir(artifactLocksDir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return openAt(d, filepath.Base(path), unix.O_RDWR|unix.O_CREAT, 0o600)
}

// tryLock locks the lock file path with how without blocking.
func (c *artifactCache) tryLock(path string, how int) (*os.File, error) {
	f, err := c.openLockFile(path)
	if err != nil {
		return nil, err
	}
	if err := flock(f, how|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// lockWait locks the lock file path with how, polling without blocking
// until it gets the lock or ctx ends.
func (c *artifactCache) lockWait(ctx context.Context, path string, how int) (*os.File, error) {
	f, err := c.openLockFile(path)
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

// lockPath is the path of the lock file name.
func (c *artifactCache) lockPath(name string) string {
	return filepath.Join(c.dir, artifactLocksDir, name)
}

// entryDir is the directory of the entry sha.
func (c *artifactCache) entryDir(sha string) string { return filepath.Join(c.dir, sha) }

// imagePath is the cached image of the entry sha.
func (c *artifactCache) imagePath(sha string) string {
	return filepath.Join(c.dir, sha, artifactImageName)
}

// present reports, by stat only (no hashing), whether the entry sha holds a
// regular file of size bytes: the early room check counts the artifacts that
// are not.
func (c *artifactCache) present(sha string, size int64) bool {
	if dfi, err := os.Lstat(c.entryDir(sha)); err != nil || !dfi.IsDir() {
		return false
	}
	fi, err := os.Lstat(c.imagePath(sha))
	return err == nil && fi.Mode().IsRegular() && fi.Size() == size
}

// squashFSMagic is the first four bytes of a SquashFS image.
const squashFSMagic = "hsqs"

// checkSquashFS checks that the cached file of the entry sha (held by the
// caller's use) starts with the SquashFS magic, read again on every use; a
// file that does not stays (it is what the node holds).
func (c *artifactCache) checkSquashFS(sha string) error {
	d, err := c.openDir(sha)
	if err != nil {
		return fmt.Errorf("artifact cache: %w", err)
	}
	defer d.Close()
	f, err := openAt(d, artifactImageName, unix.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("artifact cache: %w", err)
	}
	defer f.Close()
	var b [len(squashFSMagic)]byte
	if _, err := io.ReadFull(f, b[:]); err != nil || string(b[:]) != squashFSMagic {
		return errors.New("the file is not a SquashFS image (it does not start with the SquashFS magic)")
	}
	return nil
}

// artifactAuthError is a use refused by Shock or by the node's metadata
// (final: retrying with the same credential would not help).
type artifactAuthError struct{ msg string }

func (e *artifactAuthError) Error() string { return e.msg }

// artifactSpec is one artifact a task uses from the cache: a container image
// (RuntimeHints.Image) or a fetch dataset. Every artifact is stored the same
// way (<sha>/image.sif); Label names it in messages ("container image",
// "dataset <id>").
type artifactSpec struct {
	Host      string
	NodeID    string
	SHA256    string
	SizeBytes int64 // 0 = not declared
	Label     string
}

// imageArtifact is the artifactSpec of a Shock container image.
func imageArtifact(spec *model.ImageSpec) artifactSpec {
	return artifactSpec{Host: spec.Host, NodeID: spec.NodeID, SHA256: spec.SHA256, SizeBytes: spec.SizeBytes, Label: "container image"}
}

// datasetArtifact is the artifactSpec of a fetch dataset.
func datasetArtifact(ds model.DatasetRequirement) artifactSpec {
	return artifactSpec{Host: ds.Host, NodeID: ds.NodeID, SHA256: ds.SHA256, SizeBytes: ds.SizeBytes, Label: fmt.Sprintf("dataset %q", ds.ID)}
}

// artifactShockRefusal is the artifactAuthError for a Shock answer with status st
// (401, 403, 404) to what (reading the node, the download); nil otherwise.
func artifactShockRefusal(spec artifactSpec, what string, st int, err error) error {
	switch st {
	case 401, 403:
		return &artifactAuthError{msg: fmt.Sprintf("%s node %s on %s: Shock refused the task's credential for %s (HTTP %d): %v", spec.Label, spec.NodeID, spec.Host, what, st, err)}
	case 404:
		return &artifactAuthError{msg: fmt.Sprintf("%s node %s on %s: not found, or not readable with the task's credential (%s, HTTP 404): %v", spec.Label, spec.NodeID, spec.Host, what, err)}
	}
	return nil
}

// authorise reads the node of spec with src (the task's credential, bound to
// its host) and checks it: Shock answers 200, the node's size is not
// negative and equals the declared size_bytes (when given), and its sha256
// (when Shock records one) is the expected one. Shock not reachable:
// refused (fail closed).
func (c *artifactCache) authorise(ctx context.Context, spec artifactSpec, src artifactSource) (*staging.ShockNode, error) {
	node, err := src.GetNodeRetry(ctx, spec.Host, spec.NodeID, staging.StageOptions{})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if r := artifactShockRefusal(spec, "reading the node", staging.ShockHTTPStatus(err), err); r != nil {
			return nil, r
		}
		return nil, fmt.Errorf("%s node %s on %s: cannot read the node to authorise the %s (not started): %w", spec.Label, spec.NodeID, spec.Host, spec.Label, err)
	}
	size := node.File.Size
	if size < 0 {
		return nil, &artifactAuthError{msg: fmt.Sprintf("%s node %s on %s reports a negative size", spec.Label, spec.NodeID, spec.Host)}
	}
	if spec.SizeBytes > 0 && size != spec.SizeBytes {
		return nil, &artifactAuthError{msg: fmt.Sprintf("%s node %s on %s holds %d bytes; the tool's size_bytes is %d", spec.Label, spec.NodeID, spec.Host, size, spec.SizeBytes)}
	}
	if nodeSHA := strings.ToLower(node.File.Checksum["sha256"]); nodeSHA != "" && nodeSHA != spec.SHA256 {
		return nil, &artifactAuthError{msg: fmt.Sprintf("%s node %s on %s does not hold the expected sha256 %s", spec.Label, spec.NodeID, spec.Host, spec.SHA256)}
	}
	return node, nil
}

// use returns the cached artifact of spec for one task, holding its shared
// use lock until the returned use is released. On every use, a hit
// included, the node is read with src and checked (authorise), and the
// entry must match the node's sha256, or (without a sha256 on the node) its
// md5 must equal the MD5 recorded at the entry's download. A node with
// neither checksum costs a full download (the task's own read of the bytes,
// verified in a temporary file and dropped). A missing, wrong or changed
// entry is downloaded (verified) after making room; that download is the
// task's proof of access.
func (c *artifactCache) use(ctx context.Context, spec artifactSpec, src artifactSource) (*artifactUse, error) {
	return c.useNode(ctx, spec, nil, src)
}

// useNode is use with the node already read and checked by authorise for
// this task (nil: read here, under the use lock).
func (c *artifactCache) useNode(ctx context.Context, spec artifactSpec, node *staging.ShockNode, src artifactSource) (_ *artifactUse, retErr error) {
	if !artifactSHAPattern.MatchString(spec.SHA256) {
		return nil, fmt.Errorf("artifact cache: invalid %s sha256", spec.Label)
	}
	sha := spec.SHA256
	useLock, err := c.lockWait(ctx, c.lockPath(sha+".use"), syscall.LOCK_SH)
	if err != nil {
		return nil, fmt.Errorf("artifact cache: lock %s %s: %w", spec.Label, sha, err)
	}
	defer func() {
		if retErr != nil {
			_ = unlockFile(useLock)
		}
	}()

	if node == nil {
		if node, err = c.authorise(ctx, spec, src); err != nil {
			return nil, err
		}
	}
	size := node.File.Size
	nodeSHA := strings.ToLower(node.File.Checksum["sha256"])
	nodeMD5 := strings.ToLower(node.File.Checksum["md5"])

	path := c.imagePath(sha)
	for attempt := 0; ; attempt++ {
		// Checked under the shared use lock only (hashing a large image never
		// holds up another task's fetch of the same entry).
		ent, err := c.inspect(sha, size)
		if err != nil {
			return nil, err
		}
		if ent.ok {
			if nodeSHA == sha || (nodeSHA == "" && nodeMD5 != "" && ent.md5 == nodeMD5) {
				c.touchUsed(sha)
				return &artifactUse{path: path, sha: sha, lock: useLock}, nil
			}
			// No checksum to compare: only the task's own download of the
			// bytes shows it may read them. Verified in a temporary file
			// (not counted, nothing evicted for it); the entry stays.
			if err := c.verifyAccess(ctx, spec, size, src); err != nil {
				return nil, err
			}
			c.touchUsed(sha)
			return &artifactUse{path: path, sha: sha, lock: useLock}, nil
		}
		if attempt >= 2 {
			return nil, fmt.Errorf("artifact cache: %s %s keeps changing while it is checked", spec.Label, sha)
		}
		fetchLock, err := c.lockWait(ctx, c.lockPath(sha+".fetch"), syscall.LOCK_EX)
		if err != nil {
			return nil, fmt.Errorf("artifact cache: lock %s %s for download: %w", spec.Label, sha, err)
		}
		// Another task may have placed or replaced the entry meanwhile: look
		// again (under the use lock only).
		if id, _ := entryIdentity(path); id != ent.identity {
			_ = unlockFile(fetchLock)
			continue
		}
		if ent.bad {
			c.removeBadEntry(sha)
		}
		err = c.download(ctx, spec, size, src)
		_ = unlockFile(fetchLock)
		if err != nil {
			return nil, err
		}
		// Placed by this task's own verified download: its proof of access.
		c.touchUsed(sha)
		return &artifactUse{path: path, sha: sha, lock: useLock}, nil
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
// or not a regular file, or when its directory is not a real directory).
func entryIdentity(path string) (string, error) {
	if dfi, err := os.Lstat(filepath.Dir(path)); err != nil || !dfi.IsDir() {
		return "", nil
	}
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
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

// inspect checks the image of the entry sha: its directory a real
// directory (not a link), the image a regular file (not a link) of size
// bytes whose SHA-256 (digest cache: hashed once per worker process and
// again whenever the file's identity changes) is sha.
func (c *artifactCache) inspect(sha string, size int64) (entryState, error) {
	dfi, err := os.Lstat(c.entryDir(sha))
	if errors.Is(err, fs.ErrNotExist) {
		return entryState{}, nil
	}
	if err != nil {
		return entryState{}, fmt.Errorf("artifact cache: %w", err)
	}
	if !dfi.IsDir() {
		return entryState{bad: true}, nil
	}
	path := c.imagePath(sha)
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
	d, err := c.openDir(sha)
	if err != nil {
		return ""
	}
	defer d.Close()
	f, err := openAt(d, artifactMD5Name, unix.O_RDONLY, 0)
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

// fetchError turns a failed FetchVerified into the use's error.
func (c *artifactCache) fetchError(ctx context.Context, spec artifactSpec, err error) error {
	if errors.Is(err, staging.ErrShockChecksumMismatch) {
		return &artifactAuthError{msg: fmt.Sprintf("%s node %s on %s: the downloaded file does not have the expected sha256 %s", spec.Label, spec.NodeID, spec.Host, spec.SHA256)}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if r := artifactShockRefusal(spec, "the download", staging.ShockHTTPStatus(err), err); r != nil {
		return r
	}
	return fmt.Errorf("%s node %s on %s: download: %w", spec.Label, spec.NodeID, spec.Host, err)
}

// download fetches spec's image (size bytes) into its entry with src:
// room is made and the temporary file preallocated under the cache lock,
// then the verified fetch runs, then the file is made read-only and renamed
// into place. Called with the entry's fetch lock held.
func (c *artifactCache) download(ctx context.Context, spec artifactSpec, size int64, src artifactSource) error {
	sha := spec.SHA256
	part, entry, err := c.reserve(ctx, sha, size)
	if err != nil {
		return err
	}
	defer entry.Close()
	partName := filepath.Base(part.Name())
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
		_ = unlinkAt(entry, partName, false)
		return c.fetchError(ctx, spec, err)
	}
	if c.readMD5(sha) == "" {
		if err := c.writeMD5(entry, got.MD5); err != nil {
			c.logger.Warn("image md5 not recorded; a later use needs the node's sha256 or a full download", "sha256", sha, "error", err)
		}
	}
	if err := unix.Renameat(dfd(entry), partName, dfd(entry), artifactImageName); err != nil {
		_ = unlinkAt(entry, partName, false)
		return fmt.Errorf("artifact cache: place image %s: %w", sha, err)
	}
	path := c.imagePath(sha)
	c.digests.remember(path, sha)
	c.logger.Info("artifact fetched into the artifact cache", "artifact", spec.Label, "sha256", sha, "node_id", spec.NodeID, "host", spec.Host, "bytes", got.Size)
	return nil
}

// verifyAccess downloads spec's image with src into a temporary file of its
// entry (".verify-<hex>", not counted against the size limit, nothing
// evicted for it), checks size and sha256, and removes it: the task's proof
// that it may read the node's bytes when Shock records no checksum.
// Verifications of one image run one at a time (its fetch lock, taken under
// the use lock the caller holds), and one starts only when the file system
// keeps --artifact-cache-min-free after it (checked and the file
// preallocated under the cache lock, so concurrent fetches see it).
func (c *artifactCache) verifyAccess(ctx context.Context, spec artifactSpec, size int64, src artifactSource) error {
	fetchLock, err := c.lockWait(ctx, c.lockPath(spec.SHA256+".fetch"), syscall.LOCK_EX)
	if err != nil {
		return fmt.Errorf("artifact cache: lock image %s for verification: %w", spec.SHA256, err)
	}
	defer unlockFile(fetchLock)
	entry, err := c.openDir(spec.SHA256)
	if err != nil {
		return fmt.Errorf("artifact cache: %w", err)
	}
	defer entry.Close()
	f, err := c.reserveVerify(ctx, entry, size)
	if err != nil {
		return err
	}
	name := filepath.Base(f.Name())
	defer func() { _ = unlinkAt(entry, name, false) }()
	_, err = src.FetchVerified(ctx, spec.Host, spec.NodeID, f, staging.VerifiedFetch{
		Size: size, SHA256: spec.SHA256, FirstByteTimeout: c.firstByte,
	}, staging.StageOptions{})
	_ = f.Close()
	if err != nil {
		return c.fetchError(ctx, spec, err)
	}
	return nil
}

// reserveVerify creates the preallocated ".verify-<hex>" file of a
// verification in entry under the cache lock, after checking that the file
// system keeps --artifact-cache-min-free with it (never evicting for it).
func (c *artifactCache) reserveVerify(ctx context.Context, entry *os.File, size int64) (*os.File, error) {
	lock, err := c.lockWait(ctx, c.lockPath(artifactCacheLockName), syscall.LOCK_EX)
	if err != nil {
		return nil, fmt.Errorf("artifact cache: lock: %w", err)
	}
	defer unlockFile(lock)
	if c.minFree > 0 {
		free, err := c.freeSpace(c.dir)
		if err != nil {
			return nil, fmt.Errorf("artifact cache: cannot read the free space of its file system (--artifact-cache-min-free): %w", err)
		}
		if free-size < c.minFree {
			return nil, fmt.Errorf("artifact cache %s: no room to verify access to the image (%d bytes; Shock records no checksum for it, so the task must download it once): %d bytes free, %d to keep free (--artifact-cache-min-free); nothing is evicted for a verification", c.dir, size, free, c.minFree)
		}
	}
	f, err := createTempAt(entry, artifactVerifyPrefix)
	if err != nil {
		return nil, fmt.Errorf("artifact cache: %w", err)
	}
	if err := staging.PreallocateFile(f, size); err != nil {
		_ = f.Close()
		_ = unlinkAt(entry, filepath.Base(f.Name()), false)
		return nil, fmt.Errorf("artifact cache: no room to verify access to the image (%d bytes) on the cache's file system: %w", size, err)
	}
	return f, nil
}

// writeMD5 records the md5 of the entry's download in its directory entry
// (0444, via a temporary file renamed into place).
func (c *artifactCache) writeMD5(entry *os.File, md5 string) error {
	f, err := createTempAt(entry, artifactPartPrefix)
	if err != nil {
		return err
	}
	tmp := filepath.Base(f.Name())
	_, err = f.WriteString(md5 + "\n")
	if err == nil {
		err = f.Chmod(0o444)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = unix.Renameat(dfd(entry), tmp, dfd(entry), artifactMD5Name)
	}
	if err != nil {
		_ = unlinkAt(entry, tmp, false)
	}
	return err
}

// createTempAt creates a new temporary file "<prefix><16 hex>" in d, 0600,
// O_EXCL|O_NOFOLLOW.
func createTempAt(d *os.File, prefix string) (*os.File, error) {
	for i := 0; i < 10; i++ {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, err
		}
		f, err := openAt(d, prefix+hex.EncodeToString(b[:]), unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0o600)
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
// reservations. It returns the file and the entry's open directory.
func (c *artifactCache) reserve(ctx context.Context, sha string, size int64) (*os.File, *os.File, error) {
	lock, err := c.lockWait(ctx, c.lockPath(artifactCacheLockName), syscall.LOCK_EX)
	if err != nil {
		return nil, nil, fmt.Errorf("artifact cache: lock: %w", err)
	}
	defer unlockFile(lock)
	if err := c.evictLocked(size, sha); err != nil {
		return nil, nil, err
	}
	root, err := c.openDir()
	if err != nil {
		return nil, nil, fmt.Errorf("artifact cache: %w", err)
	}
	err = mkPrivateAt(root, sha)
	_ = root.Close()
	if err != nil {
		return nil, nil, fmt.Errorf("artifact cache: %w", err)
	}
	entry, err := c.openDir(sha)
	if err != nil {
		return nil, nil, fmt.Errorf("artifact cache: %w", err)
	}
	f, err := createTempAt(entry, artifactPartPrefix)
	if err != nil {
		_ = entry.Close()
		return nil, nil, fmt.Errorf("artifact cache: %w", err)
	}
	if err := staging.PreallocateFile(f, size); err != nil {
		_ = f.Close()
		_ = unlinkAt(entry, filepath.Base(f.Name()), false)
		_ = entry.Close()
		return nil, nil, fmt.Errorf("artifact cache: no room for the image (%d bytes) on the cache's file system: %w", size, err)
	}
	return f, entry, nil
}

// cacheEntry is an entry found by a scan.
type cacheEntry struct {
	sha      string
	bytes    int64
	lastUsed time.Time
}

// countedName reports whether a file of an entry counts against the limits.
func countedName(n string) bool {
	return n == artifactImageName || n == artifactMD5Name || n == artifactUsedName || artifactPartPattern.MatchString(n)
}

// removableName reports whether a file of an entry may be removed.
func removableName(n string) bool {
	return countedName(n) || artifactVerifyPattern.MatchString(n)
}

// scan lists the entries (names of the expected form only, directories,
// not links) with the size of their counted files and their last use.
func (c *artifactCache) scan() ([]cacheEntry, error) {
	root, err := c.openDir()
	if err != nil {
		return nil, fmt.Errorf("artifact cache: %w", err)
	}
	defer root.Close()
	names, err := root.Readdirnames(-1)
	if err != nil {
		return nil, fmt.Errorf("artifact cache: %w", err)
	}
	var out []cacheEntry
	for _, name := range names {
		if !artifactSHAPattern.MatchString(name) {
			continue
		}
		if st, err := statAt(root, name); err != nil || !isDirStat(st) {
			continue
		}
		d, err := c.openDir(name)
		if err != nil {
			continue
		}
		e := cacheEntry{sha: name}
		files, _ := d.Readdirnames(-1)
		var newest time.Time
		for _, f := range files {
			st, err := statAt(d, f)
			if err != nil || !isRegStat(st) || !countedName(f) {
				continue
			}
			mtime := statMtime(st)
			e.bytes += st.Size
			if f == artifactUsedName {
				e.lastUsed = mtime
			}
			if mtime.After(newest) {
				newest = mtime
			}
		}
		_ = d.Close()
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
// being fetched) never is. Whether the room can be made is decided first,
// with the entries that could be removed: when it cannot (need above the
// size limit, or not enough to remove), nothing is removed and the error
// names the limits and the entries in use.
func (c *artifactCache) evictLocked(need int64, keep string) error {
	if need > 0 && c.maxBytes > 0 && need > c.maxBytes {
		return fmt.Errorf("artifact cache %s: an image of %d bytes is larger than the cache's limit of %d bytes (--artifact-cache-size); nothing was removed", c.dir, need, c.maxBytes)
	}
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
	fits := func(total, free int64) bool {
		return (c.maxBytes == 0 || total+need <= c.maxBytes) && (c.minFree == 0 || free-need >= c.minFree)
	}

	// Plan: lock each entry to remove (held until it is removed or the plan
	// is dropped), counting the room it frees.
	type planned struct {
		e       cacheEntry
		lock    *os.File
		expired bool
	}
	var plan []planned
	defer func() {
		for _, p := range plan {
			_ = unlockFile(p.lock)
		}
	}()
	now := c.now()
	var inUse []string
	planTotal, planFree := total, free
	for _, e := range entries {
		expired := c.maxAge > 0 && now.Sub(e.lastUsed) > c.maxAge
		if e.sha == keep || (!expired && fits(planTotal, planFree)) {
			continue
		}
		lock, ok := c.lockEvictable(e.sha)
		if !ok {
			inUse = append(inUse, e.sha)
			continue
		}
		plan = append(plan, planned{e: e, lock: lock, expired: expired})
		planTotal -= e.bytes
		if planFree >= 0 {
			planFree += e.bytes
		}
	}
	if need > 0 && !fits(planTotal, planFree) {
		msg := fmt.Sprintf("artifact cache %s cannot make room for an image of %d bytes (nothing was removed)", c.dir, need)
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
	for _, p := range plan {
		if !c.removeEntry(p.e.sha) {
			continue
		}
		total -= p.e.bytes
		if free >= 0 {
			free += p.e.bytes
		}
		c.logger.Info("artifact cache entry removed", "sha256", p.e.sha, "bytes", p.e.bytes, "last_used", p.e.lastUsed.UTC().Format(time.RFC3339), "expired", p.expired)
	}
	if need > 0 && !fits(total, free) {
		return fmt.Errorf("artifact cache %s cannot make room for an image of %d bytes: an entry could not be removed completely", c.dir, need)
	}
	return nil
}

// lockEvictable takes the use lock of the entry sha exclusively without
// blocking and checks that no live pin holds it; the lock is returned held.
func (c *artifactCache) lockEvictable(sha string) (*os.File, bool) {
	lock, err := c.tryLock(c.lockPath(sha+".use"), syscall.LOCK_EX)
	if err != nil {
		return nil, false
	}
	if c.pinned(sha) {
		_ = unlockFile(lock)
		return nil, false
	}
	return lock, true
}

// removeEntry removes the entry sha (called with its use lock held
// exclusively): its files of an expected name, then its directory, then its
// pins directory once empty. False when the entry is not gone (unexpected
// files left).
func (c *artifactCache) removeEntry(sha string) bool {
	root, err := c.openDir()
	if err != nil {
		return false
	}
	defer root.Close()
	if d, err := c.openDir(sha); err == nil {
		names, _ := d.Readdirnames(-1)
		for _, n := range names {
			if removableName(n) {
				if err := unlinkAt(d, n, false); err != nil && !errors.Is(err, fs.ErrNotExist) {
					c.logger.Warn("artifact cache file not removed", "sha256", sha, "file", n, "error", err)
				}
			}
		}
		_ = d.Close()
	}
	if err := unlinkAt(root, sha, true); err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.logger.Warn("artifact cache entry not removed completely (unexpected files left)", "sha256", sha, "error", err)
		return false
	}
	if pins, err := c.openDir(artifactPinsDir); err == nil {
		_ = unlinkAt(pins, sha, true) // empty once its dead pins are gone
		_ = pins.Close()
	}
	return true
}

// removeBadEntry removes what is wrong with the entry sha before it is
// downloaded again: a link in the entry's place (the link itself), or the
// image and its md5.
func (c *artifactCache) removeBadEntry(sha string) {
	root, err := c.openDir()
	if err != nil {
		return
	}
	defer root.Close()
	if st, err := statAt(root, sha); err == nil && !isDirStat(st) {
		if err := unlinkAt(root, sha, false); err != nil {
			c.logger.Warn("artifact cache: a non-directory in an entry's place not removed", "sha256", sha, "error", err)
		}
		return
	}
	c.removeEntryFiles(sha, artifactImageName, artifactMD5Name)
}

// removeEntryFiles removes the named files of the entry sha that have a
// removable name (image, md5, last-use marker, temporary files), relative
// to the entry's directory (a link is removed itself, never its target).
func (c *artifactCache) removeEntryFiles(sha string, names ...string) {
	d, err := c.openDir(sha)
	if err != nil {
		return
	}
	defer d.Close()
	for _, n := range names {
		if removableName(n) {
			if err := unlinkAt(d, n, false); err != nil && !errors.Is(err, fs.ErrNotExist) {
				c.logger.Warn("artifact cache file not removed", "sha256", sha, "file", n, "error", err)
			}
		}
	}
}

// touchUsed records a use of the entry sha (the .used marker's mtime).
func (c *artifactCache) touchUsed(sha string) {
	d, err := c.openDir(sha)
	if err != nil {
		c.logger.Debug("artifact cache: last use not recorded", "sha256", sha, "error", err)
		return
	}
	defer d.Close()
	f, err := openAt(d, artifactUsedName, unix.O_RDWR|unix.O_CREAT, 0o600)
	if err != nil {
		c.logger.Debug("artifact cache: last use not recorded", "sha256", sha, "error", err)
		return
	}
	_ = f.Close()
	ts := unix.NsecToTimespec(c.now().UnixNano())
	_ = unix.UtimesNanoAt(dfd(d), artifactUsedName, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW)
}

// startup runs at the worker's start (after services were taken up): it
// removes the temporary files of interrupted downloads and verifications
// (under each entry's fetch lock, skipped while another process downloads
// it) and stale temporary files of pins, then evicts what the age and size
// limits require.
func (c *artifactCache) startup() error {
	root, err := c.openDir()
	if err != nil {
		return fmt.Errorf("artifact cache: %w", err)
	}
	names, err := root.Readdirnames(-1)
	if err != nil {
		_ = root.Close()
		return fmt.Errorf("artifact cache: %w", err)
	}
	for _, sha := range names {
		if !artifactSHAPattern.MatchString(sha) {
			continue
		}
		if st, err := statAt(root, sha); err != nil || !isDirStat(st) {
			continue
		}
		lock, err := c.tryLock(c.lockPath(sha+".fetch"), syscall.LOCK_EX)
		if err != nil {
			continue
		}
		if d, err := c.openDir(sha); err == nil {
			files, _ := d.Readdirnames(-1)
			var parts []string
			for _, f := range files {
				if artifactPartPattern.MatchString(f) || artifactVerifyPattern.MatchString(f) {
					parts = append(parts, f)
				}
			}
			_ = d.Close()
			c.removeEntryFiles(sha, parts...)
		}
		_ = unlockFile(lock)
	}
	_ = root.Close()
	c.sweepPinParts()

	lock, err := c.lockWait(context.Background(), c.lockPath(artifactCacheLockName), syscall.LOCK_EX)
	if err != nil {
		return fmt.Errorf("artifact cache: lock: %w", err)
	}
	defer unlockFile(lock)
	return c.evictLocked(0, "")
}

// sweepPinParts removes the temporary files of pins (pins/<sha>/.part-*)
// older than artifactStalePinPart, relative to each pin directory.
func (c *artifactCache) sweepPinParts() {
	pins, err := c.openDir(artifactPinsDir)
	if err != nil {
		return
	}
	defer pins.Close()
	shas, _ := pins.Readdirnames(-1)
	for _, sha := range shas {
		if !artifactSHAPattern.MatchString(sha) {
			continue
		}
		d, err := c.openDir(artifactPinsDir, sha)
		if err != nil {
			continue
		}
		files, _ := d.Readdirnames(-1)
		for _, f := range files {
			if !artifactPartPattern.MatchString(f) {
				continue
			}
			st, err := statAt(d, f)
			if err != nil || !isRegStat(st) || c.now().Sub(statMtime(st)) < artifactStalePinPart {
				continue
			}
			_ = unlinkAt(d, f, false)
		}
		_ = d.Close()
	}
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
	pins, err := c.openDir(artifactPinsDir)
	if err != nil {
		return fmt.Errorf("artifact cache: %w", err)
	}
	err = mkPrivateAt(pins, sha)
	_ = pins.Close()
	if err != nil {
		return fmt.Errorf("artifact cache: %w", err)
	}
	d, err := c.openDir(artifactPinsDir, sha)
	if err != nil {
		return fmt.Errorf("artifact cache: %w", err)
	}
	defer d.Close()
	f, err := createTempAt(d, artifactPartPrefix)
	if err != nil {
		return fmt.Errorf("artifact cache: pin: %w", err)
	}
	tmp := filepath.Base(f.Name())
	_, err = fmt.Fprintf(f, "%d %d\n", pid, startTime)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = unix.Renameat(dfd(d), tmp, dfd(d), taskID)
	}
	if err != nil {
		_ = unlinkAt(d, tmp, false)
		return fmt.Errorf("artifact cache: pin: %w", err)
	}
	return nil
}

// unpin removes the pin of taskID on sha.
func (c *artifactCache) unpin(sha, taskID string) {
	if !artifactSHAPattern.MatchString(sha) || !validServiceTaskID(taskID) {
		return
	}
	d, err := c.openDir(artifactPinsDir, sha)
	if err != nil {
		return
	}
	defer d.Close()
	_ = unlinkAt(d, taskID, false)
}

// pinned reports whether a live pin holds the entry sha; pins of processes
// that are gone are removed. A pin that cannot be read or parsed holds the
// entry (WARN: remove it by hand once its service is gone); a symbolic link
// in a pin's place is no pin (removed itself, with a WARN), and a pins
// directory that is not a directory holds nothing.
func (c *artifactCache) pinned(sha string) bool {
	d, err := c.openDir(artifactPinsDir, sha)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			c.logger.Warn("artifact cache pins of an entry not readable (not a directory?); not counted", "sha256", sha, "error", err)
		}
		return false
	}
	defer d.Close()
	names, _ := d.Readdirnames(-1)
	held := false
	for _, name := range names {
		if !validServiceTaskID(name) || artifactPartPattern.MatchString(name) {
			continue
		}
		if st, err := statAt(d, name); err == nil && !isRegStat(st) {
			c.logger.Warn("artifact cache: not a pin file (removed if a link)", "sha256", sha, "pin", name)
			if uint32(st.Mode)&unix.S_IFMT == unix.S_IFLNK {
				_ = unlinkAt(d, name, false)
			}
			continue
		}
		f, err := openAt(d, name, unix.O_RDONLY, 0)
		var pid int
		var start uint64
		if err == nil {
			pid, start, err = parsePin(f)
			_ = f.Close()
		}
		if err != nil {
			c.logger.Warn("artifact cache pin not readable; its entry is kept", "sha256", sha, "pin", name, "error", err)
			held = true
			continue
		}
		if c.procAlive(pid, start) {
			held = true
			continue
		}
		_ = unlinkAt(d, name, false)
	}
	return held
}

// parsePin parses a pin's content "<pid> <start time>".
func parsePin(r io.Reader) (int, uint64, error) {
	b, err := io.ReadAll(io.LimitReader(r, artifactPinMaxBytes))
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
