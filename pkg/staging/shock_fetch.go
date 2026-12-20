package staging

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// ErrShockChecksumMismatch is wrapped by FetchVerified's error when the
// downloaded bytes do not have the expected SHA-256. It is final: the
// download is not retried.
var ErrShockChecksumMismatch = errors.New("checksum mismatch")

// errShockUnbound is FetchVerified's refusal of a stager whose credential is
// not bound to one host (WithTokenForHost).
var errShockUnbound = errors.New("a verified fetch needs a credential bound to the Shock host (WithTokenForHost)")

// VerifiedFetch is what FetchVerified expects of the node's file.
type VerifiedFetch struct {
	// Size is the exact size in bytes the file must have (the node's size,
	// checked by the caller against what it expects).
	Size int64
	// SHA256 is the expected SHA-256 of the file, 64 lower-case hex digits.
	SHA256 string
	// FirstByteTimeout bounds the wait for the first byte of the download
	// (Shock may restore an evicted node from S3 before it sends anything);
	// after the first byte the stager's stall timeout applies. 0: the stall
	// timeout from the start.
	FirstByteTimeout time.Duration
}

// FetchedFile is the size and the checksums of the bytes FetchVerified
// wrote.
type FetchedFile struct {
	Size   int64
	SHA256 string
	MD5    string
}

// ShockHTTPStatus returns the HTTP status of a Shock answer that failed a
// request of this package (401, 403, 404, ...), 0 when err holds none.
func ShockHTTPStatus(err error) int {
	var he *shockHTTPError
	if errors.As(err, &he) {
		return he.StatusCode
	}
	return 0
}

// GetNodeRetry is GetNode with the stager's retry rules (network errors,
// stalls, 5xx, 408 and 429 are repeated up to MaxRetries attempts).
func (s *ShockStager) GetNodeRetry(ctx context.Context, host, nodeID string, opts StageOptions) (*ShockNode, error) {
	var node *ShockNode
	err := s.retry(ctx, func() error {
		var e error
		node, e = s.GetNode(ctx, host, nodeID, opts)
		return e
	})
	return node, err
}

// FetchVerified downloads the file of node nodeID on host into f (an open,
// writable, empty or preallocated regular file the caller created), from the
// start: it preallocates want.Size bytes (PreallocateFile), computes SHA-256
// and MD5 while writing, and requires exactly want.Size bytes (and the
// Content-Length when the answer sends one) and the SHA-256 want.SHA256. A
// broken transfer is repeated from byte zero by the stager's retry rules (no
// resume); a checksum mismatch is final (ErrShockChecksumMismatch; the
// message names only the expected value). The stager must carry a
// credential bound to host (WithTokenForHost): an unbound or anonymous
// stager is refused before anything is sent. f is synced; the caller closes,
// renames or removes it.
func (s *ShockStager) FetchVerified(ctx context.Context, host, nodeID string, f *os.File, want VerifiedFetch, opts StageOptions) (FetchedFile, error) {
	if !validShockNodeID(nodeID) {
		return FetchedFile{}, fmt.Errorf("shock fetch: invalid Shock node id %q", nodeID)
	}
	if want.Size < 0 {
		return FetchedFile{}, fmt.Errorf("shock fetch: negative size %d", want.Size)
	}
	if !s.tokenBound {
		return FetchedFile{}, fmt.Errorf("shock fetch: %w", errShockUnbound)
	}
	if err := s.checkHost(host); err != nil {
		return FetchedFile{}, fmt.Errorf("shock fetch: %w", err)
	}
	if s.authToken(opts) == "" {
		return FetchedFile{}, errors.New("shock fetch: no credential: Shock is never used anonymously")
	}
	if err := PreallocateFile(f, want.Size); err != nil {
		return FetchedFile{}, fmt.Errorf("shock fetch: preallocate %d bytes: %w", want.Size, err)
	}
	url := s.nodeURL(host, nodeID, "download")
	var got FetchedFile
	err := s.retry(ctx, func() error {
		var e error
		got, e = s.fetchOnce(ctx, url, f, want, opts)
		return e
	})
	if err != nil {
		return FetchedFile{}, fmt.Errorf("shock fetch: node %s on %s: %w", nodeID, host, err)
	}
	if got.SHA256 != want.SHA256 {
		return FetchedFile{}, fmt.Errorf("shock fetch: node %s on %s: %w: the downloaded file does not have the expected sha256 %s", nodeID, host, ErrShockChecksumMismatch, want.SHA256)
	}
	return got, nil
}

// fetchOnce is one attempt of FetchVerified: from byte zero of f.
func (s *ShockStager) fetchOnce(ctx context.Context, url string, f *os.File, want VerifiedFetch, opts StageOptions) (FetchedFile, error) {
	first := want.FirstByteTimeout
	if first <= 0 {
		first = s.config.Timeout
	}
	watch := newStallWatch(ctx, first)
	defer watch.stop()

	req, err := http.NewRequestWithContext(watch.ctx, http.MethodGet, url, nil)
	if err != nil {
		return FetchedFile{}, fmt.Errorf("create request: %w", err)
	}
	if err := s.applyAuth(req, opts); err != nil {
		return FetchedFile{}, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if watch.stalled() {
			return FetchedFile{}, fmt.Errorf("%w: no answer within %s", errShockStalled, first)
		}
		return FetchedFile{}, s.requestError(ctx, watch, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return FetchedFile{}, &shockHTTPError{StatusCode: resp.StatusCode, Body: string(body), RetryAfter: retryAfter(resp.Header)}
	}
	if resp.ContentLength >= 0 && resp.ContentLength != want.Size {
		return FetchedFile{}, fmt.Errorf("the answer announces %d bytes (Content-Length), the node's size is %d", resp.ContentLength, want.Size)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return FetchedFile{}, fmt.Errorf("rewind file: %w", err)
	}
	sh, mh := sha256.New(), md5.New()
	r := &fetchReader{r: resp.Body, watch: watch, stall: s.config.Timeout}
	dst := &localWriter{w: fetchDest(f)}
	written, err := io.Copy(io.MultiWriter(dst, sh, mh), io.LimitReader(r, want.Size+1))
	if err != nil {
		switch {
		case dst.err != nil:
			// The local file (a full disk): final, not a network failure.
			return FetchedFile{}, fmt.Errorf("write file: %w", dst.err)
		case watch.stalled() && !r.started:
			return FetchedFile{}, fmt.Errorf("%w: no first byte within %s", errShockStalled, first)
		case watch.stalled():
			return FetchedFile{}, fmt.Errorf("%w: no progress for %s (got %d bytes)", errShockStalled, s.config.Timeout, written)
		case ctx.Err() != nil:
			return FetchedFile{}, ctx.Err()
		}
		return FetchedFile{}, &shockNetError{err: fmt.Errorf("download: %w", err)}
	}
	if written > want.Size {
		return FetchedFile{}, fmt.Errorf("the download sent more bytes than the node's size (%d)", want.Size)
	}
	if written != want.Size {
		return FetchedFile{}, &shockNetError{err: fmt.Errorf("download truncated: expected %d bytes, got %d", want.Size, written)}
	}
	// An earlier attempt may have written more (at most one byte past the
	// size); the preallocation never extends past it.
	if err := f.Truncate(written); err != nil {
		return FetchedFile{}, fmt.Errorf("truncate file: %w", err)
	}
	if err := f.Sync(); err != nil {
		return FetchedFile{}, fmt.Errorf("sync file: %w", err)
	}
	return FetchedFile{
		Size:   written,
		SHA256: hex.EncodeToString(sh.Sum(nil)),
		MD5:    hex.EncodeToString(mh.Sum(nil)),
	}, nil
}

// fetchDest is where fetchOnce writes the bytes of f; a variable so tests
// can make the local write fail.
var fetchDest = func(f *os.File) io.Writer { return f }

// localWriter records the error of a write to the local file, so that it is
// told apart from a failed read of the answer.
type localWriter struct {
	w   io.Writer
	err error
}

func (l *localWriter) Write(b []byte) (int, error) {
	n, err := l.w.Write(b)
	if err != nil && l.err == nil {
		l.err = err
	}
	return n, err
}

// fetchReader reports reads to its watch: the first byte switches the watch
// from the first-byte timeout to the stall timeout.
type fetchReader struct {
	r       io.Reader
	watch   *stallWatch
	stall   time.Duration
	started bool
}

func (p *fetchReader) Read(b []byte) (int, error) {
	if err := p.watch.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := p.r.Read(b)
	if n > 0 {
		if !p.started {
			p.started = true
			p.watch.setInterval(p.stall)
		} else {
			p.watch.progress()
		}
	}
	return n, err
}

// setInterval changes the watch's interval to d and restarts it.
func (w *stallWatch) setInterval(d time.Duration) {
	w.mu.Lock()
	if !w.stopped {
		w.d = d
		w.timer.Reset(d)
	}
	w.mu.Unlock()
}
