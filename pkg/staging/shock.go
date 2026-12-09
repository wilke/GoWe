package staging

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ShockExpirationKey is the StageOptions.Metadata key holding the expiration
// of a node created by StageOut, in Shock's form (^\d+(M|H|D)$, e.g. "30D").
// It is sent as the node's "expiration" form field, never as an attribute.
// Absent or empty: the node does not expire.
const ShockExpirationKey = "shock_expiration"

// ShockConfig contains Shock stager configuration.
type ShockConfig struct {
	// DefaultHost is the Shock host used for shock://<node id> locations and
	// for uploads without a shock:// destination (e.g., "p3.theseed.org").
	DefaultHost string

	// Hosts lists the Shock hosts ("host" or "host:port") requests may go
	// to, compared case-insensitively, the scheme's default port implied when
	// absent. Every request is checked before it is sent (StageIn, StageOut,
	// GetNode, DeleteNode, SetACL and redirects). Empty: DefaultHost only.
	Hosts []string

	// Token is the default authentication token, sent as "OAuth <token>".
	// The server's upload proxy uses it; the worker never sets it (it uses
	// the task's credential, see WithToken). Empty: anonymous reads; an
	// upload (StageOut) without any token is refused.
	Token string

	// Timeout is the stall timeout: a request or transfer that makes no
	// progress for this long fails (default 5 minutes). A transfer has no
	// total time limit; the caller's context ends it.
	Timeout time.Duration

	// MaxRetries is the number of attempts per operation (default 3).
	MaxRetries int

	// UseHTTP uses HTTP instead of HTTPS (for local development).
	UseHTTP bool

	// TLSConfig is the TLS client configuration for https (CA pool,
	// verification). nil: system defaults. With InsecureSkipVerify no
	// credential is ever sent over https (the request is refused).
	TLSConfig *tls.Config
}

// ShockStager handles Shock data storage (BV-BRC).
type ShockStager struct {
	config ShockConfig
	client *http.Client
	// allowed holds the shockHostKey of every host requests may go to.
	allowed map[string]bool
	// token is the task's credential bound by WithToken ("" = config.Token).
	token string
	// tokenBound is set by WithTokenForHost: every request must go to the
	// host whose shockHostKey is tokenHostKey ("" = an invalid host: none).
	tokenBound   bool
	tokenHostKey string
	tokenHost    string // as given, for messages
}

// ShockNode represents a Shock node response.
type ShockNode struct {
	ID         string         `json:"id"`
	File       ShockFile      `json:"file"`
	Attributes map[string]any `json:"attributes"`
	ACL        ShockACL       `json:"acl,omitempty"`
}

// ShockFile represents file metadata in a Shock node.
type ShockFile struct {
	Name     string            `json:"name"`
	Size     int64             `json:"size"`
	Checksum map[string]string `json:"checksum,omitempty"`
}

// ShockACL represents access control for a Shock node.
type ShockACL struct {
	Read   []string `json:"read,omitempty"`
	Write  []string `json:"write,omitempty"`
	Delete []string `json:"delete,omitempty"`
	Owner  string   `json:"owner,omitempty"`
	Public struct {
		Read   bool `json:"read"`
		Write  bool `json:"write"`
		Delete bool `json:"delete"`
	} `json:"public,omitempty"`
}

// shockResponse is the standard Shock API response wrapper.
type shockResponse struct {
	Status int            `json:"status"`
	Error  shockErrorList `json:"error"`
	Data   *ShockNode     `json:"data"`
}

// shockErrorList accepts Shock's "error" field as null, a string or a list.
type shockErrorList []string

func (e *shockErrorList) UnmarshalJSON(b []byte) error {
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		*e = nil
		return nil
	}
	var list []string
	if err := json.Unmarshal(b, &list); err == nil {
		*e = list
		return nil
	}
	var single string
	if err := json.Unmarshal(b, &single); err != nil {
		return err
	}
	*e = []string{single}
	return nil
}

// ShockHostError is returned for a request to a Shock host that is not
// allowed (ShockConfig.Hosts). Nothing was sent to the host.
type ShockHostError struct {
	Host string
}

func (e *ShockHostError) Error() string {
	return fmt.Sprintf("shock host %q is not allowed (not on the --shock-host list); no request was sent to it", e.Host)
}

// ShockCredentialHostError is returned for a request of a stager whose
// credential is bound to one host (WithTokenForHost) to any other host.
// Nothing was sent to the host.
type ShockCredentialHostError struct {
	Host  string // the host of the refused request
	Bound string // the host the credential is bound to
}

func (e *ShockCredentialHostError) Error() string {
	return fmt.Sprintf("shock host %q is not the host the credential is bound to (%q); no request was sent to it", e.Host, e.Bound)
}

// shockHTTPError is a Shock answer with an unexpected HTTP status.
type shockHTTPError struct {
	StatusCode int
	Body       string
	// RetryAfter is the delay a 503 or 429 answer asked for (0 = none).
	RetryAfter time.Duration
}

func (e *shockHTTPError) Error() string {
	msg := fmt.Sprintf("HTTP %d", e.StatusCode)
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

// shockNetError is a request that failed without an answer (network error).
type shockNetError struct{ err error }

func (e *shockNetError) Error() string { return "request failed: " + e.err.Error() }
func (e *shockNetError) Unwrap() error { return e.err }

var (
	// errShockStalled: no progress for the stall timeout.
	errShockStalled = errors.New("shock transfer stalled")
	// errShockRedirect: a redirect to another scheme, host or port.
	errShockRedirect = errors.New("redirect to another scheme, host or port refused")
	// errShockMismatch: the stored file does not match the local one.
	errShockMismatch = errors.New("stored file does not match the local file")
	// errShockInsecure: a credential would go over https without TLS
	// verification.
	errShockInsecure = errors.New("the credential is never sent to Shock over https with TLS verification off (--insecure); drop --insecure")
	// errShockNoToken: an upload without a credential.
	errShockNoToken = errors.New("no credential: an upload to Shock needs the submitter's token (anonymous uploads are refused)")
)

// shockRetryDelay is the base delay between attempts (attempt n waits
// (n-1)×this, or what a 503/429 Retry-After asked for). A variable so tests
// can shrink it.
var shockRetryDelay = time.Second

// shockMaxRetryAfter caps the delay a Retry-After header may ask for.
const shockMaxRetryAfter = 60 * time.Second

const (
	// shockMaxReply caps the reply read for a request (and every error
	// reply).
	shockMaxReply = 1 << 20
	// shockMaxNodeReply caps the node reply read before a download: a node
	// may carry large attributes.
	shockMaxNodeReply = 16 << 20
)

// shockOpenFile opens an upload source; a variable so tests can observe how
// the file is read.
var shockOpenFile = func(path string) (io.ReadCloser, error) { return os.Open(path) }

// NewShockStager creates a ShockStager with the given configuration.
func NewShockStager(cfg ShockConfig) *ShockStager {
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Minute
	}
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = 3
	}

	s := &ShockStager{config: cfg}
	hosts := cfg.Hosts
	if len(hosts) == 0 && cfg.DefaultHost != "" {
		hosts = []string{cfg.DefaultHost}
	}
	s.allowed = make(map[string]bool, len(hosts))
	for _, h := range hosts {
		if k, ok := shockHostKey(s.scheme(), h); ok {
			s.allowed[k] = true
		}
	}

	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		TLSClientConfig:     cfg.TLSConfig,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
		// HTTP/1.1 only (an empty, non-nil map disables HTTP/2, also with a
		// custom TLS config): the upload body bookkeeping (uploadBody) relies
		// on HTTP/1.1 request body handling.
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	s.client = &http.Client{
		Transport:     &shockHostCheck{next: transport, allowed: s.allowed},
		CheckRedirect: shockCheckRedirect,
	}
	return s
}

// WithToken returns a copy of the stager that sends token (the task's
// credential) as "OAuth <token>", only to the allowed hosts. The copy shares
// the HTTP client and the allow-list.
func (s *ShockStager) WithToken(token string) *ShockStager {
	clone := *s
	clone.token = token
	return &clone
}

// WithTokenForHost is WithToken for a credential bound to one Shock host
// ("host" or "host:port"): the copy sends no request at all to any other
// host, whichever credential the request would carry
// (*ShockCredentialHostError, before anything is sent), on top of the
// allow-list. host is compared like the allow-list (shockHostKey); an
// invalid host matches no request.
func (s *ShockStager) WithTokenForHost(token, host string) *ShockStager {
	clone := s.WithToken(token)
	clone.tokenBound = true
	clone.tokenHost = host
	clone.tokenHostKey = ""
	if k, ok := shockHostKey(s.scheme(), host); ok {
		clone.tokenHostKey = k
	}
	return clone
}

// checkBoundHost returns a *ShockCredentialHostError when the stager's
// credential is bound to a host (WithTokenForHost) and host ("host" or
// "host:port" under scheme) is another one.
func (s *ShockStager) checkBoundHost(scheme, host string) error {
	if !s.tokenBound {
		return nil
	}
	if k, ok := shockHostKey(scheme, host); !ok || s.tokenHostKey == "" || k != s.tokenHostKey {
		return &ShockCredentialHostError{Host: host, Bound: s.tokenHost}
	}
	return nil
}

// DefaultHost returns the host used for shock://<node id> locations.
func (s *ShockStager) DefaultHost() string {
	return s.config.DefaultHost
}

// HostAllowed reports whether requests may go to host ("host" or
// "host:port").
func (s *ShockStager) HostAllowed(host string) bool {
	k, ok := shockHostKey(s.scheme(), host)
	return ok && s.allowed[k]
}

// SameHost reports whether a and b ("host" or "host:port") are the same
// host as this stager's requests and WithTokenForHost compare them (the
// stager's scheme and its default port). An invalid host matches nothing.
func (s *ShockStager) SameHost(a, b string) bool {
	ka, okA := shockHostKey(s.scheme(), a)
	kb, okB := shockHostKey(s.scheme(), b)
	return okA && okB && ka == kb
}

// checkHost returns a *ShockHostError unless host is allowed, and a
// *ShockCredentialHostError when the stager's credential is bound to
// another host (WithTokenForHost).
func (s *ShockStager) checkHost(host string) error {
	if !s.HostAllowed(host) {
		return &ShockHostError{Host: host}
	}
	return s.checkBoundHost(s.scheme(), host)
}

// scheme returns "http" or "https" based on config.
func (s *ShockStager) scheme() string {
	if s.config.UseHTTP {
		return "http"
	}
	return "https"
}

// nodeURL builds the URL of node nodeID on host ("" = the node collection).
func (s *ShockStager) nodeURL(host, nodeID, query string) string {
	p := "/node"
	if nodeID != "" {
		p += "/" + nodeID
	}
	return (&url.URL{Scheme: s.scheme(), Host: host, Path: p, RawQuery: query}).String()
}

// shockHostCheck is the client's transport: it refuses, before anything is
// sent, every request to a host that is not allowed, so the credential set
// on a request never reaches another host.
type shockHostCheck struct {
	next    http.RoundTripper
	allowed map[string]bool
}

func (t *shockHostCheck) RoundTrip(req *http.Request) (*http.Response, error) {
	if k, ok := shockHostKey(req.URL.Scheme, req.URL.Host); !ok || !t.allowed[k] {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, &ShockHostError{Host: req.URL.Host}
	}
	return t.next.RoundTrip(req)
}

// shockCheckRedirect follows at most 10 redirects, and none to another
// scheme, host or port.
func shockCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	to, okTo := shockHostKey(req.URL.Scheme, req.URL.Host)
	from, _ := shockHostKey(via[0].URL.Scheme, via[0].URL.Host)
	if !okTo || to != from {
		// Scheme and host only: never the target's path or query.
		return fmt.Errorf("%w (to %s://%s)", errShockRedirect, req.URL.Scheme, req.URL.Host)
	}
	return nil
}

// shockHostKey returns "scheme://host:port" for host as it appears in a URL,
// lower-cased, with the scheme's default port when host has none. A host with
// non-ASCII bytes, an escape or no name has no key.
func shockHostKey(scheme, host string) (string, bool) {
	if host == "" {
		return "", false
	}
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 || host[i] == '%' {
			return "", false
		}
	}
	u := &url.URL{Scheme: scheme, Host: host}
	name := u.Hostname()
	if name == "" {
		return "", false
	}
	port := u.Port()
	if port == "" {
		switch strings.ToLower(scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			return "", false
		}
	}
	return strings.ToLower(scheme) + "://" + strings.ToLower(net.JoinHostPort(name, port)), true
}

// StageIn downloads a file from Shock to destPath.
// Supports URIs like:
//   - shock://host/node/{nodeID}
//   - shock://host/node/{nodeID}?download
//   - shock://{nodeID} and shock://node/{nodeID} (default host)
func (s *ShockStager) StageIn(ctx context.Context, location string, destPath string, opts StageOptions) error {
	host, nodeID, err := parseShockURI(location, s.config.DefaultHost)
	if err != nil {
		return fmt.Errorf("shock stager: %w", err)
	}
	if err := s.checkHost(host); err != nil {
		return fmt.Errorf("shock stager: %w", err)
	}

	// Ensure destination directory exists.
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return fmt.Errorf("shock stager: mkdir: %w", err)
	}

	// The node's reported size bounds the download: a reply that sends more
	// is stopped and fails.
	var node *ShockNode
	if err := s.retry(ctx, func() error {
		var e error
		node, e = s.getNode(ctx, host, nodeID, opts, shockMaxNodeReply)
		return e
	}); err != nil {
		return fmt.Errorf("shock stager: read node %s on %s: %w", nodeID, host, err)
	}
	if node.File.Size < 0 {
		return fmt.Errorf("shock stager: node %s on %s reports a negative size", nodeID, host)
	}

	downloadURL := s.nodeURL(host, nodeID, "download")
	if err := s.retry(ctx, func() error { return s.download(ctx, downloadURL, destPath, node.File.Size, opts) }); err != nil {
		return fmt.Errorf("shock stager: download node %s from %s: %w", nodeID, host, err)
	}
	return nil
}

// StageOut uploads a file to Shock and returns its location
// (shock://host/node/<id>). The host is the one of the shock:// destination
// in opts.Metadata["destination"], else the default host; it must be
// allowed. The node is created first (attributes, expiration), then the file
// is streamed into it with a known Content-Length; a retried upload reuses
// the node, and a failed one deletes it (best effort). The node's reported
// size and sha256 (md5 when Shock reports no sha256) must match the file.
// A retry refused with a 4xx first checks whether an earlier attempt stored
// the file (its reply lost): a node with the file's size and checksum is
// the upload. An upload without a credential is refused.
func (s *ShockStager) StageOut(ctx context.Context, srcPath string, taskID string, opts StageOptions) (string, error) {
	host := s.config.DefaultHost
	if dest := opts.Metadata["destination"]; dest != "" {
		h, err := ShockDestinationHost(dest)
		if err != nil {
			return "", fmt.Errorf("shock stager: %w", err)
		}
		host = h
	}
	if host == "" {
		return "", fmt.Errorf("shock stager: no shock:// destination and no default host configured")
	}
	if err := s.checkHost(host); err != nil {
		return "", fmt.Errorf("shock stager: %w", err)
	}
	if s.authToken(opts) == "" {
		return "", fmt.Errorf("shock stager: %w", errShockNoToken)
	}
	expiration := opts.Metadata[ShockExpirationKey]
	if expiration != "" && !ValidShockExpiration(expiration) {
		return "", fmt.Errorf("shock stager: invalid expiration %q (want a number of at least 1 followed by M, H or D, e.g. 30D)", expiration)
	}
	attrs, err := shockAttributes(srcPath, taskID, opts)
	if err != nil {
		return "", fmt.Errorf("shock stager: %w", err)
	}
	info, err := os.Stat(srcPath)
	if err != nil {
		return "", fmt.Errorf("shock stager: stat file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("shock stager: %s is not a regular file", filepath.Base(srcPath))
	}
	size := info.Size()

	var node *ShockNode
	err = s.retry(ctx, func() error {
		var e error
		node, e = s.createNode(ctx, host, attrs, expiration, opts)
		return e
	})
	if err != nil {
		return "", fmt.Errorf("shock stager: create node on %s: %w", host, err)
	}

	var stored *ShockNode
	var sums shockSums
	attempt := 0
	err = s.retry(ctx, func() error {
		attempt++
		var e error
		stored, sums, e = s.putFile(ctx, host, node.ID, srcPath, size, opts)
		var he *shockHTTPError
		if e != nil && attempt > 1 && errors.As(e, &he) && he.StatusCode >= 400 && he.StatusCode < 500 && !shockRetryable(e) {
			// A retry refused with a 4xx: an earlier attempt may have
			// stored the file, only its reply was lost.
			if n, sm, ok := s.storedEarlier(ctx, host, node.ID, srcPath, size, opts); ok {
				stored, sums, e = n, sm, nil
			}
		}
		return e
	})
	if err == nil {
		err = verifyShockNode(stored, size, sums)
	}
	if err != nil {
		s.deleteNodeBestEffort(ctx, host, node.ID, opts)
		return "", fmt.Errorf("shock stager: upload %s to node %s on %s: %w", filepath.Base(srcPath), node.ID, host, err)
	}
	return "shock://" + host + "/node/" + node.ID, nil
}

// Supports returns true for shock scheme.
func (s *ShockStager) Supports(scheme string) bool {
	return scheme == "shock"
}

// retry runs op up to MaxRetries times while it fails with a retryable error
// (network error, stall, 5xx, 408, 429), waiting between attempts.
func (s *ShockStager) retry(ctx context.Context, op func() error) error {
	var err error
	for attempt := 0; attempt < s.config.MaxRetries; attempt++ {
		if attempt > 0 {
			wait := time.Duration(attempt) * shockRetryDelay
			var he *shockHTTPError
			if errors.As(err, &he) && he.RetryAfter > 0 {
				wait = he.RetryAfter
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		err = op()
		if err == nil || !shockRetryable(err) || ctx.Err() != nil {
			return err
		}
	}
	return fmt.Errorf("gave up after %d attempts: %w", s.config.MaxRetries, err)
}

// shockRetryable reports whether a failed attempt may be repeated.
func shockRetryable(err error) bool {
	var he *shockHTTPError
	if errors.As(err, &he) {
		return he.StatusCode >= 500 || he.StatusCode == http.StatusRequestTimeout || he.StatusCode == http.StatusTooManyRequests
	}
	var ne *shockNetError
	return errors.As(err, &ne) || errors.Is(err, errShockStalled)
}

// stallWatch cancels its context when no progress was reported for d.
type stallWatch struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	timer  *time.Timer
	d      time.Duration

	mu      sync.Mutex
	stopped bool
}

func newStallWatch(parent context.Context, d time.Duration) *stallWatch {
	ctx, cancel := context.WithCancelCause(parent)
	w := &stallWatch{ctx: ctx, cancel: cancel, d: d}
	w.timer = time.AfterFunc(d, func() { cancel(errShockStalled) })
	return w
}

// progress pushes the deadline out by another d.
func (w *stallWatch) progress() {
	w.mu.Lock()
	if !w.stopped {
		w.timer.Reset(w.d)
	}
	w.mu.Unlock()
}

// stop ends the watch and releases its context.
func (w *stallWatch) stop() {
	w.mu.Lock()
	w.stopped = true
	w.timer.Stop()
	w.mu.Unlock()
	w.cancel(nil)
}

func (w *stallWatch) stalled() bool {
	return errors.Is(context.Cause(w.ctx), errShockStalled)
}

// progressReader reports every read to its watch.
type progressReader struct {
	r     io.Reader
	watch *stallWatch
}

func (p *progressReader) Read(b []byte) (int, error) {
	if err := p.watch.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := p.r.Read(b)
	p.watch.progress()
	return n, err
}

// requestError is the error for a failed client.Do: the refused host or
// redirect as is, a stall, the caller's cancellation, else a network error.
// The *url.Error around it is dropped: its URL may carry a query.
func (s *ShockStager) requestError(ctx context.Context, watch *stallWatch, err error) error {
	var he *ShockHostError
	if errors.As(err, &he) {
		return he
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	switch {
	case errors.Is(err, errShockRedirect):
		return err
	case watch.stalled():
		return fmt.Errorf("%w: no progress for %s", errShockStalled, s.config.Timeout)
	case ctx.Err() != nil:
		return ctx.Err()
	}
	return &shockNetError{err: err}
}

// retryAfter returns the delay a Retry-After header (seconds) asks for,
// capped at shockMaxRetryAfter; 0 when absent or not a number.
func retryAfter(h http.Header) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After")))
	if err != nil || secs <= 0 {
		return 0
	}
	d := time.Duration(secs) * time.Second
	if d > shockMaxRetryAfter {
		d = shockMaxRetryAfter
	}
	return d
}

// closeBody closes body when it is an io.Closer.
func closeBody(body io.Reader) {
	if c, ok := body.(io.Closer); ok {
		c.Close()
	}
}

// roundTrip sends one request under the stall watchdog and returns the
// status, the reply (at most shockMaxReply) and its headers. body, when set,
// is sent with Content-Length size; when it is an io.Closer the transport
// closes it once done reading it (on every path, see uploadBody).
func (s *ShockStager) roundTrip(ctx context.Context, method, rawURL string, body io.Reader, size int64, contentType string, opts StageOptions) (int, []byte, http.Header, error) {
	return s.roundTripMax(ctx, method, rawURL, body, size, contentType, opts, shockMaxReply)
}

// roundTripMax is roundTrip reading at most maxReply bytes of a 2xx reply
// (an error reply: at most shockMaxReply).
func (s *ShockStager) roundTripMax(ctx context.Context, method, rawURL string, body io.Reader, size int64, contentType string, opts StageOptions, maxReply int64) (int, []byte, http.Header, error) {
	watch := newStallWatch(ctx, s.config.Timeout)
	defer watch.stop()

	var reqBody io.Reader
	if body != nil {
		pr := &progressReader{r: body, watch: watch}
		reqBody = pr
		if c, ok := body.(io.Closer); ok {
			reqBody = struct {
				io.Reader
				io.Closer
			}{pr, c}
		}
	}
	req, err := http.NewRequestWithContext(watch.ctx, method, rawURL, reqBody)
	if err != nil {
		closeBody(body)
		return 0, nil, nil, fmt.Errorf("create request: %w", err)
	}
	if body != nil {
		req.ContentLength = size
		req.Header.Set("Content-Type", contentType)
	}
	if err := s.applyAuth(req, opts); err != nil {
		closeBody(body)
		return 0, nil, nil, err
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, nil, s.requestError(ctx, watch, err)
	}
	defer resp.Body.Close()
	watch.progress()
	if (resp.StatusCode < 200 || resp.StatusCode > 299) && maxReply > shockMaxReply {
		maxReply = shockMaxReply
	}
	data, err := io.ReadAll(io.LimitReader(&progressReader{r: resp.Body, watch: watch}, maxReply))
	if err != nil {
		if watch.stalled() {
			return 0, nil, nil, fmt.Errorf("%w: no progress for %s while reading the reply", errShockStalled, s.config.Timeout)
		}
		if ctx.Err() != nil {
			return 0, nil, nil, ctx.Err()
		}
		return 0, nil, nil, &shockNetError{err: fmt.Errorf("read reply: %w", err)}
	}
	return resp.StatusCode, data, resp.Header, nil
}

// shockReply checks a Shock answer and returns its node.
func shockReply(status int, data []byte, h http.Header) (*ShockNode, error) {
	if status < 200 || status > 299 {
		return nil, &shockHTTPError{StatusCode: status, Body: truncateBody(data), RetryAfter: retryAfter(h)}
	}
	var r shockResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("decode Shock reply: %w", err)
	}
	if len(r.Error) > 0 {
		return nil, fmt.Errorf("shock error: %s", strings.Join(r.Error, "; "))
	}
	if r.Status >= 400 {
		return nil, fmt.Errorf("shock reported status %d", r.Status)
	}
	if r.Data == nil {
		return nil, fmt.Errorf("no node data in Shock reply")
	}
	return r.Data, nil
}

// truncateBody returns at most 1 KiB of an error reply.
func truncateBody(data []byte) string {
	if len(data) > 1024 {
		data = data[:1024]
	}
	return string(data)
}

// createShockTemp creates the download's temporary file in destPath's
// directory under a fresh random name, with O_CREATE|O_EXCL (and O_NOFOLLOW
// where the platform has it): it never opens an existing file or a link.
func createShockTemp(destPath string) (*os.File, string, error) {
	dir, base := filepath.Split(destPath)
	for i := 0; i < 10; i++ {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, "", err
		}
		p := filepath.Join(dir, "."+base+"."+hex.EncodeToString(b[:])+".tmp")
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|shockOpenNoFollow, 0o644)
		if err == nil {
			return f, p, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", errors.New("no free temporary file name")
}

// download fetches a file from Shock: at most size bytes (the node's
// reported size), exactly that many or it fails.
func (s *ShockStager) download(ctx context.Context, downloadURL string, destPath string, size int64, opts StageOptions) error {
	watch := newStallWatch(ctx, s.config.Timeout)
	defer watch.stop()

	req, err := http.NewRequestWithContext(watch.ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	if err := s.applyAuth(req, opts); err != nil {
		return err
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return s.requestError(ctx, watch, err)
	}
	defer resp.Body.Close()
	watch.progress()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return &shockHTTPError{StatusCode: resp.StatusCode, Body: string(body), RetryAfter: retryAfter(resp.Header)}
	}

	// Write to temp file first (atomic).
	f, tmpPath, err := createShockTemp(destPath)
	if err != nil {
		return fmt.Errorf("create file: %w", err)
	}

	// A completed copy and a correct copy are different claims: a nil error
	// from io.Copy only means the write syscalls were accepted, not that the
	// bytes reached stable storage (delayed-write errors surface at
	// Sync/Close) and not that the byte count matches what the server
	// advertised. Sync and Close are both checked, and the written count is
	// verified against the node's size (and Content-Length when sent). At
	// most one byte more than the node's size is read: enough to fail.
	written, err := io.Copy(f, io.LimitReader(&progressReader{r: resp.Body, watch: watch}, size+1))
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(tmpPath)
		switch {
		case watch.stalled():
			return fmt.Errorf("%w: no progress for %s (got %d bytes)", errShockStalled, s.config.Timeout, written)
		case ctx.Err() != nil:
			return ctx.Err()
		}
		return &shockNetError{err: fmt.Errorf("write file: %w", err)}
	}
	if written > size {
		os.Remove(tmpPath)
		return fmt.Errorf("shock download of %s stopped: more bytes than the node's size (%d)", filepath.Base(destPath), size)
	}
	if resp.ContentLength >= 0 && written != resp.ContentLength {
		os.Remove(tmpPath)
		return &shockNetError{err: fmt.Errorf("shock download truncated for %s: expected %d bytes (Content-Length), got %d bytes", filepath.Base(destPath), resp.ContentLength, written)}
	}
	if written != size {
		os.Remove(tmpPath)
		return &shockNetError{err: fmt.Errorf("shock download truncated for %s: expected %d bytes (node size), got %d bytes", filepath.Base(destPath), size, written)}
	}

	// Atomic rename.
	if err := os.Rename(tmpPath, destPath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename: %w", err)
	}

	return nil
}

// shockAttributes returns the attributes of a node created for srcPath:
// task_id, the metadata (except the destination and the expiration) and,
// with opts.RelPath, relpath.
func shockAttributes(srcPath, taskID string, opts StageOptions) (map[string]any, error) {
	attrs := map[string]any{
		"task_id": taskID,
	}
	for k, v := range opts.Metadata {
		if k == "destination" || k == ShockExpirationKey {
			continue
		}
		attrs[k] = v
	}
	if opts.RelPath != "" {
		rel, err := StageOutRelSlash(srcPath, opts.RelPath)
		if err != nil {
			return nil, err
		}
		attrs["relpath"] = rel
	}
	return attrs, nil
}

// createNode creates an empty node with attributes and, when set, an
// expiration.
func (s *ShockStager) createNode(ctx context.Context, host string, attrs map[string]any, expiration string, opts StageOptions) (*ShockNode, error) {
	attrsJSON, err := json.Marshal(attrs)
	if err != nil {
		return nil, fmt.Errorf("encode attributes: %w", err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("attributes_str", string(attrsJSON)); err != nil {
		return nil, fmt.Errorf("write attributes: %w", err)
	}
	if expiration != "" {
		if err := mw.WriteField("expiration", expiration); err != nil {
			return nil, fmt.Errorf("write expiration: %w", err)
		}
	}
	if err := mw.Close(); err != nil {
		return nil, fmt.Errorf("close multipart: %w", err)
	}

	status, data, h, err := s.roundTrip(ctx, http.MethodPost, s.nodeURL(host, "", ""), &body, int64(body.Len()), mw.FormDataContentType(), opts)
	if err != nil {
		return nil, err
	}
	node, err := shockReply(status, data, h)
	if err != nil {
		return nil, err
	}
	if !validShockNodeID(node.ID) {
		return nil, fmt.Errorf("shock returned an invalid node id %q", node.ID)
	}
	return node, nil
}

// shockSums are the size and checksums of the bytes sent.
type shockSums struct {
	size   int64
	sha256 string
	md5    string
}

// countingWriter counts the bytes written to it.
type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

// uploadBody is a PUT body that reports when the transport is done with it:
// the transport closes the request body once it stops reading it, which may
// be after the reply came back (an answer before the whole body was sent).
type uploadBody struct {
	r    io.Reader
	once sync.Once
	done chan struct{}
}

func newUploadBody(r io.Reader) *uploadBody {
	return &uploadBody{r: r, done: make(chan struct{})}
}

func (b *uploadBody) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *uploadBody) Close() error {
	b.once.Do(func() { close(b.done) })
	return nil
}

// released waits, at most d, until the transport closed the body.
func (b *uploadBody) released(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-b.done:
		return true
	case <-t.C:
		return false
	}
}

// putFile streams srcPath (size bytes) into node nodeID as the multipart
// field "upload", with an exact Content-Length (multipart head and tail built
// ahead), and returns the node Shock answered with and the sums of what was
// sent. The file is opened anew for every attempt. The HTTP status is
// evaluated first; the byte count and the sums only after a 2xx, and only
// once the transport released the body.
func (s *ShockStager) putFile(ctx context.Context, host, nodeID, srcPath string, size int64, opts StageOptions) (*ShockNode, shockSums, error) {
	f, err := shockOpenFile(srcPath)
	if err != nil {
		return nil, shockSums{}, fmt.Errorf("open file: %w", err)
	}
	closeFile := true
	defer func() {
		if closeFile {
			f.Close()
		}
	}()

	var head bytes.Buffer
	mw := multipart.NewWriter(&head)
	if _, err := mw.CreateFormFile("upload", filepath.Base(srcPath)); err != nil {
		return nil, shockSums{}, fmt.Errorf("build multipart header: %w", err)
	}
	tail := "\r\n--" + mw.Boundary() + "--\r\n"

	shaSum, md5Sum, counter := sha256.New(), md5.New(), &countingWriter{}
	body := newUploadBody(io.MultiReader(&head, io.TeeReader(f, io.MultiWriter(shaSum, md5Sum, counter)), strings.NewReader(tail)))
	length := int64(head.Len()) + size + int64(len(tail))

	status, data, h, err := s.roundTrip(ctx, http.MethodPut, s.nodeURL(host, nodeID, ""), body, length, mw.FormDataContentType(), opts)
	// The file, the counter and the sums are touched only once the
	// transport stopped reading the body.
	if !body.released(s.config.Timeout) {
		closeFile = false
		go func() { // the file is closed once the transport lets go of it
			<-body.done
			f.Close()
		}()
		return nil, shockSums{}, fmt.Errorf("%w: the transport did not release the upload body within %s", errShockStalled, s.config.Timeout)
	}
	if err != nil {
		return nil, shockSums{}, err
	}
	node, err := shockReply(status, data, h)
	if err != nil {
		return nil, shockSums{}, err
	}
	if counter.n != size {
		return nil, shockSums{}, fmt.Errorf("read %d bytes from %s, expected %d (file changed during upload?)", counter.n, filepath.Base(srcPath), size)
	}
	return node, shockSums{size: counter.n, sha256: hex.EncodeToString(shaSum.Sum(nil)), md5: hex.EncodeToString(md5Sum.Sum(nil))}, nil
}

// storedEarlier reports whether node nodeID already holds srcPath (an
// earlier attempt stored it and its reply was lost): its size and its
// checksum (sha256, else md5; one of them is required) match the file.
func (s *ShockStager) storedEarlier(ctx context.Context, host, nodeID, srcPath string, size int64, opts StageOptions) (*ShockNode, shockSums, bool) {
	node, err := s.GetNode(ctx, host, nodeID, opts)
	if err != nil || node.File.Size != size {
		return nil, shockSums{}, false
	}
	if node.File.Checksum["sha256"] == "" && node.File.Checksum["md5"] == "" {
		return nil, shockSums{}, false
	}
	sums, err := shockFileSums(srcPath)
	if err != nil || sums.size != size || verifyShockNode(node, size, sums) != nil {
		return nil, shockSums{}, false
	}
	return node, sums, true
}

// shockFileSums returns the size and checksums of the file at path.
func shockFileSums(path string) (shockSums, error) {
	f, err := shockOpenFile(path)
	if err != nil {
		return shockSums{}, err
	}
	defer f.Close()
	shaSum, md5Sum := sha256.New(), md5.New()
	n, err := io.Copy(io.MultiWriter(shaSum, md5Sum), f)
	if err != nil {
		return shockSums{}, err
	}
	return shockSums{size: n, sha256: hex.EncodeToString(shaSum.Sum(nil)), md5: hex.EncodeToString(md5Sum.Sum(nil))}, nil
}

// verifyShockNode checks the node's reported size and sha256 (md5 when Shock
// reports no sha256) against what was sent.
func verifyShockNode(node *ShockNode, size int64, sums shockSums) error {
	if node.File.Size != size {
		return fmt.Errorf("%w: Shock stored %d bytes, expected %d", errShockMismatch, node.File.Size, size)
	}
	if got := node.File.Checksum["sha256"]; got != "" {
		if !strings.EqualFold(got, sums.sha256) {
			return fmt.Errorf("%w: Shock sha256 %s, sent %s", errShockMismatch, got, sums.sha256)
		}
		return nil
	}
	if got := node.File.Checksum["md5"]; got != "" && !strings.EqualFold(got, sums.md5) {
		return fmt.Errorf("%w: Shock md5 %s, sent %s", errShockMismatch, got, sums.md5)
	}
	return nil
}

// deleteNodeBestEffort deletes a node left by a failed upload, also after
// the caller's context ended (bounded).
func (s *ShockStager) deleteNodeBestEffort(ctx context.Context, host, nodeID string, opts StageOptions) {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_ = s.DeleteNode(dctx, host, nodeID, opts)
}

// GetNode retrieves node metadata from Shock.
func (s *ShockStager) GetNode(ctx context.Context, host, nodeID string, opts StageOptions) (*ShockNode, error) {
	return s.getNode(ctx, host, nodeID, opts, shockMaxReply)
}

// getNode is GetNode reading at most maxReply bytes of the node reply.
func (s *ShockStager) getNode(ctx context.Context, host, nodeID string, opts StageOptions, maxReply int64) (*ShockNode, error) {
	if !validShockNodeID(nodeID) {
		return nil, fmt.Errorf("invalid Shock node id %q", nodeID)
	}
	status, data, h, err := s.roundTripMax(ctx, http.MethodGet, s.nodeURL(host, nodeID, ""), nil, 0, "", opts, maxReply)
	if err != nil {
		return nil, err
	}
	return shockReply(status, data, h)
}

// SetACL updates the ACL for a Shock node.
func (s *ShockStager) SetACL(ctx context.Context, host, nodeID string, acl ShockACL, opts StageOptions) error {
	// Shock ACL API: PUT /node/{id}/acl/{type}?users={user1,user2}
	// or for public: PUT /node/{id}/acl/public_{type}
	if !validShockNodeID(nodeID) {
		return fmt.Errorf("invalid Shock node id %q", nodeID)
	}

	// Set public read if specified.
	if acl.Public.Read {
		if err := s.putACL(ctx, host, nodeID, "public_read", "", opts); err != nil {
			return fmt.Errorf("set public ACL failed: %w", err)
		}
	}

	// Add read users.
	for _, user := range acl.Read {
		if err := s.putACL(ctx, host, nodeID, "read", user, opts); err != nil {
			return fmt.Errorf("add ACL user failed: %w", err)
		}
	}

	// Add write users.
	for _, user := range acl.Write {
		if err := s.putACL(ctx, host, nodeID, "write", user, opts); err != nil {
			return fmt.Errorf("add ACL user failed: %w", err)
		}
	}

	return nil
}

// putACL sets one ACL entry of a node (user "" for a public_* type).
func (s *ShockStager) putACL(ctx context.Context, host, nodeID, aclType, user string, opts StageOptions) error {
	u := &url.URL{Scheme: s.scheme(), Host: host, Path: "/node/" + nodeID + "/acl/" + aclType}
	if user != "" {
		u.RawQuery = url.Values{"users": {user}}.Encode()
	}
	status, data, h, err := s.roundTrip(ctx, http.MethodPut, u.String(), nil, 0, "", opts)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return &shockHTTPError{StatusCode: status, Body: truncateBody(data), RetryAfter: retryAfter(h)}
	}
	return nil
}

// DeleteNode deletes a node from Shock.
func (s *ShockStager) DeleteNode(ctx context.Context, host, nodeID string, opts StageOptions) error {
	if !validShockNodeID(nodeID) {
		return fmt.Errorf("invalid Shock node id %q", nodeID)
	}
	status, data, h, err := s.roundTrip(ctx, http.MethodDelete, s.nodeURL(host, nodeID, ""), nil, 0, "", opts)
	if err != nil {
		return fmt.Errorf("delete node failed: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("delete node failed: %w", &shockHTTPError{StatusCode: status, Body: truncateBody(data), RetryAfter: retryAfter(h)})
	}
	return nil
}

// authToken returns the token a request carries ("" = anonymous).
// Priority: opts.Token > opts.Credentials > task token (WithToken) > config.Token
func (s *ShockStager) authToken(opts StageOptions) string {
	switch {
	case opts.Token != "":
		return opts.Token
	case opts.Credentials != nil && opts.Credentials.Token != "":
		return opts.Credentials.Token
	case s.token != "":
		return s.token
	}
	return s.config.Token
}

// applyAuth adds authentication to the request. A credential is never sent
// over https with TLS verification off: the request is refused instead. A
// stager whose credential is bound to one host (WithTokenForHost) refuses
// every request to another host here, which every request passes through.
func (s *ShockStager) applyAuth(req *http.Request, opts StageOptions) error {
	if err := s.checkBoundHost(req.URL.Scheme, req.URL.Host); err != nil {
		return err
	}
	token := s.authToken(opts)
	if token == "" {
		return nil // anonymous access
	}
	if strings.EqualFold(req.URL.Scheme, "https") && s.config.TLSConfig != nil && s.config.TLSConfig.InsecureSkipVerify {
		return errShockInsecure
	}
	req.Header.Set("Authorization", "OAuth "+token)
	return nil
}

// shockNodeIDPattern is the form of a Shock node id (a UUID).
var shockNodeIDPattern = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

func validShockNodeID(id string) bool {
	return shockNodeIDPattern.MatchString(id)
}

// shockExpirationPattern is Shock's expiration form.
var shockExpirationPattern = regexp.MustCompile(`^[0-9]+[MHD]$`)

// ValidShockExpiration reports whether s is a Shock node expiration (a
// number of at least 1 followed by M, H or D, e.g. "30D").
func ValidShockExpiration(s string) bool {
	if !shockExpirationPattern.MatchString(s) {
		return false
	}
	n, err := strconv.Atoi(s[:len(s)-1])
	return err == nil && n >= 1
}

// IsShockLocation reports whether location has the shock scheme, in any
// letter case.
func IsShockLocation(location string) bool {
	scheme, _ := ParseLocationScheme(location)
	return strings.EqualFold(scheme, "shock")
}

// checkShockHost checks the host part of a shock:// URI: a name or IPv4
// address of ASCII letters, digits, '.' and '-', or an IPv6 address in
// brackets, optionally with ":port" (1-65535).
func checkShockHost(host string) error {
	if host == "" {
		return errors.New("missing host")
	}
	name, port := host, ""
	if strings.HasPrefix(host, "[") {
		end := strings.IndexByte(host, ']')
		if end < 0 {
			return fmt.Errorf("host %q: missing ']'", host)
		}
		if ip := net.ParseIP(host[1:end]); ip == nil || !strings.Contains(host[1:end], ":") {
			return fmt.Errorf("host %q: not an IPv6 address in brackets", host)
		}
		name = ""
		if rest := host[end+1:]; rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return fmt.Errorf("host %q: not [IPv6] or [IPv6]:port", host)
			}
			port = rest[1:]
		}
	} else if i := strings.LastIndexByte(host, ':'); i >= 0 {
		name, port = host[:i], host[i+1:]
		if port == "" {
			return fmt.Errorf("host %q: empty port", host)
		}
	}
	if !strings.HasPrefix(host, "[") {
		if name == "" {
			return fmt.Errorf("host %q: missing host name", host)
		}
		for i := 0; i < len(name); i++ {
			c := name[i]
			if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '.' || c == '-') {
				return fmt.Errorf("host %q: only ASCII letters, digits, '.' and '-' (or an IPv6 address in brackets)", host)
			}
		}
	}
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strings.Trim(port, "0123456789") != "" {
			return fmt.Errorf("host %q: port must be a number in 1-65535", host)
		}
	}
	return nil
}

// NormalizeShockHost checks a Shock host ("host" or "host:port", see
// checkShockHost) and returns it in the form the allow-list compares
// (shockHostKey): ASCII, lower case, without the port when it is the
// default port of https (443), Shock's scheme. Two hosts are the same Shock
// host when their normalised forms are equal (SameShockHost).
func NormalizeShockHost(host string) (string, error) {
	if err := checkShockHost(host); err != nil {
		return "", err
	}
	k, ok := shockHostKey("https", host)
	if !ok {
		return "", fmt.Errorf("host %q: not a Shock host name", host)
	}
	hostPort := strings.TrimPrefix(k, "https://")
	name, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return "", fmt.Errorf("host %q: %w", host, err)
	}
	if port == "443" {
		if strings.Contains(name, ":") {
			return "[" + name + "]", nil
		}
		return name, nil
	}
	return hostPort, nil
}

// SameShockHost reports whether a and b ("host" or "host:port") name the
// same Shock host (NormalizeShockHost). An invalid host matches nothing.
func SameShockHost(a, b string) bool {
	na, errA := NormalizeShockHost(a)
	nb, errB := NormalizeShockHost(b)
	return errA == nil && errB == nil && na == nb
}

// ShockDestinationHost returns the host of a shock://host[/path] output
// destination (scheme in any letter case).
func ShockDestinationHost(dest string) (string, error) {
	scheme, rest := ParseLocationScheme(dest)
	if !strings.EqualFold(scheme, "shock") {
		return "", fmt.Errorf("output destination is not shock://")
	}
	host := rest
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		host = rest[:i]
	}
	if err := checkShockHost(host); err != nil {
		return "", fmt.Errorf("shock:// output destination: %w", err)
	}
	return host, nil
}

// ParseShockLocation returns the host and node id of a shock:// location
// (see StageIn), defaultHost standing in for a location without a host.
func ParseShockLocation(location, defaultHost string) (host, nodeID string, err error) {
	return parseShockURI(location, defaultHost)
}

// parseShockURI parses a Shock URI and returns host and node ID.
// Supports formats:
//   - shock://host/node/{nodeID}
//   - shock://{nodeID} (uses default host)
//   - shock://node/{nodeID} (uses default host)
//   - shock://host/node/{nodeID}?download
//
// The scheme is matched in any letter case, the node id must be a UUID and
// the host a host name, IPv4 address or bracketed IPv6 address with an
// optional port.
func parseShockURI(uri string, defaultHost string) (host, nodeID string, err error) {
	scheme, path := ParseLocationScheme(uri)
	if !strings.EqualFold(scheme, "shock") {
		return "", "", fmt.Errorf("unsupported scheme %q, expected shock", scheme)
	}

	// Remove query string if present (also from the messages below).
	if idx := strings.Index(path, "?"); idx >= 0 {
		path = path[:idx]
	}
	uri = scheme + "://" + path

	// Parse path: could be "host/node/id" or just "id" (with default host).
	parts := strings.Split(path, "/")

	switch {
	case len(parts) == 1 && parts[0] != "":
		// Just nodeID.
		host, nodeID = defaultHost, parts[0]
	case len(parts) == 3 && parts[1] == "node":
		// Format: host/node/nodeID
		host, nodeID = parts[0], parts[2]
	case len(parts) == 2 && parts[0] == "node":
		// Format: node/nodeID (use default host)
		host, nodeID = defaultHost, parts[1]
	default:
		return "", "", fmt.Errorf("invalid Shock URI format: %s", uri)
	}
	if host == "" {
		return "", "", fmt.Errorf("no host in URI and no default host configured")
	}
	if err := checkShockHost(host); err != nil {
		return "", "", fmt.Errorf("invalid Shock URI %s: %w", uri, err)
	}
	if !validShockNodeID(nodeID) {
		return "", "", fmt.Errorf("invalid Shock URI %s: node id %q is not a UUID", uri, nodeID)
	}
	return host, nodeID, nil
}

// Verify interface compliance.
var _ Stager = (*ShockStager)(nil)
