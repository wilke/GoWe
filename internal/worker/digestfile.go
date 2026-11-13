package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

// DigestFile is a persistent sha256 cache for image files, shared by worker
// processes (and seeded ahead of time with `gowe-worker --record-image-digest`),
// so a multi-GB .sif is hashed once rather than once per worker process.
//
// Entries are keyed on the image's real path plus portableIdentity (inode,
// size, mtime, ctime; no device number, so NFS clients agree). Replacing or
// modifying the image changes the key and the image is hashed again. The file
// is trusted as much as the worker's own key file: it must be a regular file
// owned by the worker's uid with mode 0600 or stricter, and it must sit
// outside every path bound into tool containers (checked by the caller).
// Writes go to a temp file in the same directory and are renamed into place;
// each write re-reads the file first, so concurrent workers lose at most an
// entry (which only costs a re-hash).
type DigestFile struct {
	path string
	mu   sync.Mutex
}

type digestFileDoc struct {
	Version int                         `json:"version"`
	Entries map[string]digestFileRecord `json:"entries"`
}

type digestFileRecord struct {
	SHA256   string `json:"sha256"`
	Recorded string `json:"recorded"`
}

var hexDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// OpenDigestFile checks path (which need not exist yet; its directory must)
// and returns the cache.
func OpenDigestFile(path string) (*DigestFile, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("image digest file: %w", err)
	}
	if fi, err := os.Stat(filepath.Dir(abs)); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("image digest file %s: directory %s does not exist", abs, filepath.Dir(abs))
	}
	f := &DigestFile{path: abs}
	if _, err := f.load(); err != nil {
		return nil, err
	}
	return f, nil
}

// Path returns the absolute path of the digest file.
func (f *DigestFile) Path() string { return f.path }

// load reads the file, checking type, owner and mode every time (it may have
// been replaced since the worker started). A missing file is an empty cache.
func (f *DigestFile) load() (*digestFileDoc, error) {
	doc := &digestFileDoc{Version: 1, Entries: map[string]digestFileRecord{}}
	fi, err := os.Lstat(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return doc, nil
	}
	if err != nil {
		return nil, fmt.Errorf("image digest file: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("image digest file %s is not a regular file", f.path)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("image digest file %s has mode %04o; it must be 0600 or stricter (chmod 600 %s)", f.path, perm, f.path)
	}
	if uid, ok := fileOwnerUID(fi); ok && uid != os.Getuid() {
		return nil, fmt.Errorf("image digest file %s is owned by uid %d, not the worker's uid %d", f.path, uid, os.Getuid())
	}
	data, err := os.ReadFile(f.path)
	if err != nil {
		return nil, fmt.Errorf("read image digest file: %w", err)
	}
	if len(data) == 0 {
		return doc, nil
	}
	if err := json.Unmarshal(data, doc); err != nil {
		return nil, fmt.Errorf("image digest file %s: %w", f.path, err)
	}
	if doc.Entries == nil {
		doc.Entries = map[string]digestFileRecord{}
	}
	return doc, nil
}

func digestFileKey(realPath string) (string, bool) {
	id, ok := portableIdentity(realPath)
	if !ok {
		return "", false
	}
	return realPath + "|" + id, true
}

// Lookup returns the recorded digest for the image at realPath (symlinks
// already resolved) if its current identity matches a recorded entry.
func (f *DigestFile) Lookup(realPath string) (string, bool, error) {
	key, ok := digestFileKey(realPath)
	if !ok {
		return "", false, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	doc, err := f.load()
	if err != nil {
		return "", false, err
	}
	rec, hit := doc.Entries[key]
	if !hit || !hexDigest.MatchString(rec.SHA256) {
		return "", false, nil
	}
	return rec.SHA256, true, nil
}

// Record stores digest for the image at realPath under the identity key
// observed before hashing (identityKey from digestFileKey). Entries for other
// identities of the same path are dropped (the image was replaced).
func (f *DigestFile) Record(identityKey, realPath, digest string) error {
	if !hexDigest.MatchString(digest) {
		return fmt.Errorf("image digest file: refusing malformed digest %q", digest)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	doc, err := f.load()
	if err != nil {
		return err
	}
	prefix := realPath + "|"
	for k := range doc.Entries {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix && k != identityKey {
			delete(doc.Entries, k)
		}
	}
	doc.Version = 1
	doc.Entries[identityKey] = digestFileRecord{SHA256: digest, Recorded: time.Now().UTC().Format(time.RFC3339)}
	data, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.path), ".image-digests-*")
	if err != nil {
		return fmt.Errorf("image digest file: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("image digest file: %w", err)
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("image digest file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("image digest file: %w", err)
	}
	if err := os.Rename(tmp.Name(), f.path); err != nil {
		return fmt.Errorf("image digest file: %w", err)
	}
	return nil
}
