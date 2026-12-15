package execution

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/staging"
)

// HTTPStagerConfig contains HTTP/HTTPS stager settings.
type HTTPStagerConfig struct {
	// Timeout is the HTTP request timeout.
	Timeout time.Duration

	// MaxRetries is the number of retry attempts.
	MaxRetries int

	// RetryDelay is the initial delay between retries.
	RetryDelay time.Duration

	// Credentials maps hostnames to authentication credentials.
	Credentials map[string]CredentialSet

	// DefaultHeaders are headers added to all requests.
	DefaultHeaders map[string]string

	// UploadMethod is "PUT" or "POST" (default: PUT).
	UploadMethod string

	// UploadPath is the URL template for uploads.
	UploadPath string

	// StagingTokenHosts lists the hosts ("host" or "host:port", ASCII,
	// compared case-insensitively and exactly with the request URL's host,
	// the scheme's default port filled in on both sides) that may receive the
	// per-task credential (StagerOverrides.HTTPCredential), over https (not
	// when the TLS config skips verification) or over http to a loopback IP
	// address. Empty: never sent.
	StagingTokenHosts []string

	// DenyPrivate (--stage-in-deny-private) also refuses connections to
	// loopback, private (RFC 1918, fc00::/7) and unspecified addresses.
	// Link-local and cloud metadata addresses are always refused. Hosts the
	// operator named (StagingTokenHosts, ApprovedHosts, Credentials, the host
	// of UploadPath) are exempt.
	DenyPrivate bool

	// ApprovedHosts lists further hosts ("host" or "host:port"; without a
	// port, ports 80 and 443) exempt from the network rule (the worker passes
	// --shock-host).
	ApprovedHosts []string

	// Logger receives the warnings about a withheld per-task credential
	// (default: slog.Default()).
	Logger *slog.Logger
}

// CredentialSet holds authentication for a host.
type CredentialSet struct {
	Type        string `json:"type"`         // "bearer", "basic", "header"
	Token       string `json:"token"`        // for bearer
	Username    string `json:"username"`     // for basic
	Password    string `json:"password"`     // for basic
	HeaderName  string `json:"header_name"`  // for header
	HeaderValue string `json:"header_value"` // for header
}

// StagerOverrides allows per-task stager customization.
type StagerOverrides struct {
	// HTTPHeaders are additional headers for this task's HTTP requests.
	HTTPHeaders map[string]string `json:"http_headers,omitempty"`

	// HTTPTimeout overrides the default HTTP timeout.
	HTTPTimeout *time.Duration `json:"http_timeout,omitempty"`

	// HTTPCredential overrides credentials for this task.
	HTTPCredential *CredentialSet `json:"http_credential,omitempty"`
}

// HTTPStager handles HTTP/HTTPS file staging.
type HTTPStager struct {
	config    HTTPStagerConfig
	tlsConfig *tls.Config
	client    *http.Client
	overrides *StagerOverrides

	// tokenHosts holds config.StagingTokenHosts as tokenHostKey keys, each
	// entry once per scheme (https, http).
	tokenHosts map[string]bool
	logger     *slog.Logger
	// withheld records the hosts a per-task credential was withheld from
	// (one WARN each); set by WithOverrides for a task with a credential.
	withheld *withheldHosts
}

// withheldHosts is the set of hosts a task's credential was withheld from.
type withheldHosts struct {
	mu    sync.Mutex
	hosts map[string]bool
}

// credentialKey marks (in its context) a request that carries a credential
// (the per-task one or a worker one); checkRedirect refuses to take it to
// another origin.
type credentialKey struct{}

// errCredentialRedirect is returned (wrapped, with the target's scheme and
// host) for a refused redirect; StageIn and StageOut do not retry it.
var errCredentialRedirect = errors.New("redirect to another scheme, host or port refused: the request carries a credential")

// errStageInAddressRefused is returned (wrapped, with the reason and the
// address) when the network rule refuses to connect; not retried.
var errStageInAddressRefused = errors.New("address refused by the worker's stage-in network rule")

// Why the per-task credential was withheld (taskCredentialWithheld).
const (
	withheldNotListed = "not in --staging-token-http-hosts"
	withheldPlainHTTP = "plain http to a host that is not a loopback IP address"
	withheldInsecure  = "https with TLS verification off: --insecure"
)

// NewHTTPStager creates an HTTPStager with the given configuration.
func NewHTTPStager(cfg HTTPStagerConfig, tlsCfg *tls.Config) *HTTPStager {
	rule := newNetRule(cfg)
	transport := &http.Transport{
		DialContext: rule.dialContext,
		// A custom dialer turns off Go's automatic HTTP/2; keep it as it was
		// before the dialer (on unless a TLS config is set).
		ForceAttemptHTTP2:   tlsCfg == nil,
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
		TLSClientConfig:     tlsCfg,
	}

	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}

	// An entry without a port stands for the scheme's default port, and an
	// entry with the default port also matches a URL without one.
	tokenHosts := make(map[string]bool, 2*len(cfg.StagingTokenHosts))
	for _, h := range cfg.StagingTokenHosts {
		for _, scheme := range []string{"https", "http"} {
			tokenHosts[tokenHostKey(&url.URL{Scheme: scheme, Host: h})] = true
		}
	}

	return &HTTPStager{
		config:    cfg,
		tlsConfig: tlsCfg,
		client: &http.Client{
			Timeout:       timeout,
			Transport:     transport,
			CheckRedirect: checkRedirect,
		},
		tokenHosts: tokenHosts,
		logger:     cfg.Logger,
	}
}

// netRule is the network rule of the stager's dialer: a connection to a
// refused address (addrRefusal) is not made, unless the host being dialled
// is one the operator named. It is checked on the resolved address of every
// connection, redirects included.
type netRule struct {
	denyPrivate bool
	// approved holds "host:port" keys, ASCII lower-cased.
	approved map[string]bool
	// credentials is HTTPStagerConfig.Credentials (read only).
	credentials map[string]CredentialSet
}

func newNetRule(cfg HTTPStagerConfig) *netRule {
	r := &netRule{
		denyPrivate: cfg.DenyPrivate,
		approved:    make(map[string]bool),
		credentials: cfg.Credentials,
	}
	for _, h := range append(slices.Clone(cfg.StagingTokenHosts), cfg.ApprovedHosts...) {
		u := &url.URL{Host: h}
		host := asciiLower(u.Hostname())
		if port := u.Port(); port != "" {
			r.approved[net.JoinHostPort(host, port)] = true
			continue
		}
		r.approved[net.JoinHostPort(host, "80")] = true
		r.approved[net.JoinHostPort(host, "443")] = true
	}
	if u, err := url.Parse(cfg.UploadPath); err == nil && u.Host != "" {
		r.approved[asciiLower(canonicalHost(u))] = true
	}
	return r
}

// dialContext is the transport's dialer; addr is the "host:port" being
// dialled, before name resolution.
func (r *netRule) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	if !r.isApproved(addr) {
		d.Control = r.control
	}
	return d.DialContext(ctx, network, addr)
}

// isApproved reports whether addr names a host the operator named: in
// approved, or with an --http-credentials entry ("host:port", "host", or
// "*.domain", as lookupCredential finds it).
func (r *netRule) isApproved(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return r.approved[asciiLower(addr)] ||
		lookupCredential(r.credentials, addr) != nil ||
		lookupCredential(r.credentials, host) != nil
}

// control checks the resolved address right before the connection is made.
func (r *netRule) control(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w (unparsable address)", errStageInAddressRefused)
	}
	if reason := addrRefusal(ap.Addr(), r.denyPrivate); reason != "" {
		return fmt.Errorf("%w (%s %s)", errStageInAddressRefused, reason, ap.Addr().Unmap().WithZone(""))
	}
	return nil
}

// metadataAddrs are cloud metadata service addresses outside the link-local
// ranges.
var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("100.100.100.200"),
	netip.MustParseAddr("fd00:ec2::254"),
}

// addrRefusal returns why the network rule refuses ip, or "" when it does
// not: link-local and cloud metadata addresses always; with denyPrivate also
// loopback, private (RFC 1918, fc00::/7) and unspecified addresses.
func addrRefusal(ip netip.Addr, denyPrivate bool) string {
	ip = ip.Unmap().WithZone("")
	switch {
	case ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast():
		return "link-local address"
	case slices.Contains(metadataAddrs, ip):
		return "cloud metadata address"
	case !denyPrivate:
		return ""
	case ip.IsLoopback():
		return "loopback address"
	case ip.IsPrivate():
		return "private address"
	case ip.IsUnspecified():
		return "unspecified address"
	}
	return ""
}

// checkRedirect is the client's redirect policy: Go's default limit of 10
// redirects, and no redirect to another scheme, host or port for a request
// that carries a credential, the per-task one or a worker one (Go's own
// policy keeps Authorization across a port or scheme change and towards
// subdomains, and keeps other headers, such as a "header" credential,
// everywhere).
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	orig := via[0]
	// tokenHostKey compares scheme, host and port, ASCII case-insensitively;
	// a target host with non-ASCII bytes or an escape is another origin.
	if orig.Context().Value(credentialKey{}) != nil &&
		(!plainASCIIHost(req.URL.Host) || tokenHostKey(req.URL) != tokenHostKey(orig.URL)) {
		// Scheme and host only: the target's path and query may carry
		// secrets (signed URLs).
		return fmt.Errorf("%w (to %s://%s)", errCredentialRedirect, req.URL.Scheme, req.URL.Host)
	}
	return nil
}

// requestError is the error for a failed client.Do. For a refused redirect
// or address it drops the *url.Error around the error: its URL may be a
// redirect target, path and query included.
func requestError(err error) error {
	var ue *url.Error
	if (errors.Is(err, errCredentialRedirect) || errors.Is(err, errStageInAddressRefused)) && errors.As(err, &ue) {
		err = ue.Err
	}
	return fmt.Errorf("request failed: %w", err)
}

// tokenHostKey returns the key of u in HTTPStager.tokenHosts:
// "scheme://host:port", ASCII lower-cased, with the scheme's default port
// when u has none.
func tokenHostKey(u *url.URL) string {
	return asciiLower(u.Scheme) + "://" + asciiLower(canonicalHost(u))
}

// asciiLower lower-cases the ASCII letters of s and leaves every other byte
// as it is (strings.ToLower maps some non-ASCII letters to ASCII ones, such
// as U+0130 to "i").
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// plainASCIIHost reports whether host has only ASCII bytes and no '%' (the
// transport dials the IDNA form of a non-ASCII host, which a comparison of
// the URL's host with the list does not see).
func plainASCIIHost(host string) bool {
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 || host[i] == '%' {
			return false
		}
	}
	return true
}

// canonicalHost returns u's host:port, with the scheme's default port when
// the URL has none.
func canonicalHost(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// WithOverrides creates a copy of the HTTPStager with per-task overrides applied.
func (s *HTTPStager) WithOverrides(o *StagerOverrides) *HTTPStager {
	if o == nil {
		return s
	}

	// Create a shallow copy.
	clone := *s
	clone.overrides = o
	if o.HTTPCredential != nil {
		clone.withheld = &withheldHosts{hosts: make(map[string]bool)}
	}

	// Apply timeout override.
	if o.HTTPTimeout != nil {
		clone.client = &http.Client{
			Timeout:       *o.HTTPTimeout,
			Transport:     s.client.Transport,
			CheckRedirect: s.client.CheckRedirect,
		}
	}

	return &clone
}

// StageIn downloads a file from an HTTP/HTTPS URL to destPath.
func (s *HTTPStager) StageIn(ctx context.Context, location string, destPath string, opts staging.StageOptions) error {
	scheme, _ := cwl.ParseLocationScheme(location)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("http stager: unsupported scheme %q", scheme)
	}

	// Ensure destination directory exists.
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return fmt.Errorf("http stager: mkdir: %w", err)
	}

	// Download with retries.
	var lastErr error
	maxRetries := s.config.MaxRetries
	if maxRetries == 0 {
		maxRetries = 1
	}

	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			delay := s.retryDelay(attempt)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}

		err := s.download(ctx, location, destPath, opts)
		if err == nil {
			return nil
		}
		lastErr = err

		// Don't retry on client errors (4xx) or a refused redirect or address.
		if isFinal(err) {
			return err
		}
	}

	return fmt.Errorf("http stager: download failed after %d attempts: %w", maxRetries, lastErr)
}

// StageOut uploads a file to the configured HTTP endpoint.
func (s *HTTPStager) StageOut(ctx context.Context, srcPath string, taskID string, opts staging.StageOptions) (string, error) {
	uploadPath := s.config.UploadPath
	if uploadPath == "" {
		return "", fmt.Errorf("http stager: no upload path configured")
	}

	// Expand URL template.
	relpath, err := staging.StageOutRelSlash(srcPath, opts.RelPath)
	if err != nil {
		return "", fmt.Errorf("http stager: %w", err)
	}
	filename := filepath.Base(srcPath)
	basename := strings.TrimSuffix(filename, filepath.Ext(filename))

	uploadURL := strings.ReplaceAll(uploadPath, "{taskID}", taskID)
	uploadURL = strings.ReplaceAll(uploadURL, "{filename}", filename)
	uploadURL = strings.ReplaceAll(uploadURL, "{basename}", basename)
	uploadURL = strings.ReplaceAll(uploadURL, "{relpath}", relpath)

	// Upload with retries.
	var lastErr error
	maxRetries := s.config.MaxRetries
	if maxRetries == 0 {
		maxRetries = 1
	}

	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			delay := s.retryDelay(attempt)
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(delay):
			}
		}

		err := s.upload(ctx, srcPath, uploadURL, opts)
		if err == nil {
			return uploadURL, nil
		}
		lastErr = err

		// Don't retry on client errors (4xx) or a refused redirect or address.
		if isFinal(err) {
			return "", err
		}
	}

	return "", fmt.Errorf("http stager: upload failed after %d attempts: %w", maxRetries, lastErr)
}

// Supports returns true for http and https schemes.
func (s *HTTPStager) Supports(scheme string) bool {
	return scheme == "http" || scheme == "https"
}

// download performs the actual HTTP GET.
func (s *HTTPStager) download(ctx context.Context, url string, destPath string, opts staging.StageOptions) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	req, withheld := s.applyAuth(req, opts)
	s.applyHeaders(req, opts)

	resp, err := s.client.Do(req)
	if err != nil {
		return requestError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return &httpError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
			Withheld:   withheldNote(resp.StatusCode, withheld),
		}
	}

	// Write to temp file first (atomic).
	tmpPath := destPath + ".tmp"
	out, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}

	_, err = io.Copy(out, resp.Body)
	if closeErr := out.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("write file: %w", err)
	}

	// Atomic rename.
	if err := os.Rename(tmpPath, destPath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename temp file: %w", err)
	}

	return nil
}

// upload performs the actual HTTP PUT/POST.
func (s *HTTPStager) upload(ctx context.Context, srcPath, uploadURL string, opts staging.StageOptions) error {
	file, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open file: %w", err)
	}
	defer file.Close()

	// Get file size for Content-Length.
	stat, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat file: %w", err)
	}

	method := s.config.UploadMethod
	if method == "" {
		method = http.MethodPut
	}

	req, err := http.NewRequestWithContext(ctx, method, uploadURL, file)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	req.ContentLength = stat.Size()
	req.Header.Set("Content-Type", "application/octet-stream")

	req, withheld := s.applyAuth(req, opts)
	s.applyHeaders(req, opts)

	resp, err := s.client.Do(req)
	if err != nil {
		return requestError(err)
	}
	defer resp.Body.Close()

	// Accept 2xx status codes.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return &httpError{
			StatusCode: resp.StatusCode,
			Body:       string(body),
			Withheld:   withheldNote(resp.StatusCode, withheld),
		}
	}

	return nil
}

// applyAuth adds authentication to the request based on credentials. It
// returns the request to send: when a credential is applied, a copy whose
// context marks it for checkRedirect. When the per-task credential is
// withheld, it also returns the note for a 401/403 answer (withheldNote).
func (s *HTTPStager) applyAuth(req *http.Request, opts staging.StageOptions) (*http.Request, string) {
	// Check for per-request token in StageOptions.
	if opts.Token != "" {
		req.Header.Set("Authorization", "Bearer "+opts.Token)
		return withCredentialMark(req), ""
	}

	// Check for per-request credential in StageOptions.
	if opts.Credentials != nil {
		s.applyCredFromStageOpts(req, opts.Credentials)
		return withCredentialMark(req), ""
	}

	// Check for per-task credential override: only to the hosts listed in
	// --staging-token-http-hosts, over https (verified) or http to a
	// loopback IP address. Otherwise the request goes on as if the task
	// carried no credential.
	withheld := ""
	if s.overrides != nil && s.overrides.HTTPCredential != nil {
		reason := s.taskCredentialWithheld(req.URL)
		if reason == "" {
			s.applyCred(req, *s.overrides.HTTPCredential)
			return withCredentialMark(req), ""
		}
		s.warnWithheld(req.URL.Host, reason)
		withheld = fmt.Sprintf("staging token not sent to %s (%s)", req.URL.Host, reason)
	}

	// Look up credentials by host.
	cred := s.lookupCredential(req.URL.Host)
	if cred != nil {
		s.applyCred(req, *cred)
		return withCredentialMark(req), withheld
	}
	return req, withheld
}

// withCredentialMark returns a copy of req whose context marks it as
// carrying a credential (checkRedirect).
func withCredentialMark(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), credentialKey{}, true))
}

// withheldNote returns withheld (applyAuth) for a 401 or 403 answer, so that
// the error says why the server may have refused the request; "" otherwise.
func withheldNote(status int, withheld string) string {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return withheld
	}
	return ""
}

// taskCredentialWithheld returns why the per-task credential must not be
// sent to u, or "" when it may be.
func (s *HTTPStager) taskCredentialWithheld(u *url.URL) string {
	// A host with non-ASCII bytes or an escape is never on the list: the
	// transport would dial its IDNA form.
	if !plainASCIIHost(u.Host) || !s.tokenHosts[tokenHostKey(u)] {
		return withheldNotListed
	}
	switch asciiLower(u.Scheme) {
	case "https":
		if s.tlsConfig != nil && s.tlsConfig.InsecureSkipVerify {
			return withheldInsecure
		}
		return ""
	case "http":
		if isLoopbackHost(u.Hostname()) {
			return ""
		}
	}
	return withheldPlainHTTP
}

// warnWithheld logs, once per task and host, that the per-task credential
// was withheld from host (the host only: never the token or the URL).
func (s *HTTPStager) warnWithheld(host, reason string) {
	if s.withheld != nil {
		key := asciiLower(host)
		s.withheld.mu.Lock()
		seen := s.withheld.hosts[key]
		s.withheld.hosts[key] = true
		s.withheld.mu.Unlock()
		if seen {
			return
		}
	}
	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("staging token not sent ("+reason+")", "host", host)
}

// isLoopbackHost reports whether host (without port) is a loopback IP
// address literal (127.0.0.0/8, ::1, IPv4-mapped 127.0.0.0/8). A name, even
// "localhost", is not: what it resolves to depends on the resolver.
func isLoopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// applyCredFromStageOpts applies credentials from StageOptions.
func (s *HTTPStager) applyCredFromStageOpts(req *http.Request, cred *staging.CredentialSet) {
	switch cred.Type {
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+cred.Token)
	case "basic":
		req.SetBasicAuth(cred.Username, cred.Password)
	case "header":
		if cred.HeaderName != "" {
			req.Header.Set(cred.HeaderName, cred.HeaderValue)
		}
	}
}

// applyCred applies a specific credential to the request.
func (s *HTTPStager) applyCred(req *http.Request, cred CredentialSet) {
	switch cred.Type {
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+cred.Token)
	case "basic":
		req.SetBasicAuth(cred.Username, cred.Password)
	case "header":
		if cred.HeaderName != "" {
			req.Header.Set(cred.HeaderName, cred.HeaderValue)
		}
	}
}

// lookupCredential finds credentials for a host, supporting wildcards.
func (s *HTTPStager) lookupCredential(host string) *CredentialSet {
	return lookupCredential(s.config.Credentials, host)
}

// lookupCredential finds the entry of credentials for host ("host" or
// "host:port"): an exact match, else a "*.domain" entry for its parent
// domain.
func lookupCredential(credentials map[string]CredentialSet, host string) *CredentialSet {
	if credentials == nil {
		return nil
	}

	// Exact match first.
	if cred, ok := credentials[host]; ok {
		return &cred
	}

	// Try wildcard patterns.
	// Remove port from host for matching.
	hostOnly := host
	if idx := strings.LastIndex(host, ":"); idx > 0 {
		hostOnly = host[:idx]
	}

	// Check *.domain.com patterns.
	parts := strings.Split(hostOnly, ".")
	if len(parts) >= 2 {
		// Try *.example.com
		wildcard := "*." + strings.Join(parts[1:], ".")
		if cred, ok := credentials[wildcard]; ok {
			return &cred
		}
	}

	return nil
}

// applyHeaders adds default and override headers to the request.
func (s *HTTPStager) applyHeaders(req *http.Request, opts staging.StageOptions) {
	// Apply default headers.
	for k, v := range s.config.DefaultHeaders {
		req.Header.Set(k, v)
	}

	// Apply per-task override headers.
	if s.overrides != nil {
		for k, v := range s.overrides.HTTPHeaders {
			req.Header.Set(k, v)
		}
	}

	// Apply per-request headers from StageOptions.
	for k, v := range opts.Headers {
		req.Header.Set(k, v)
	}
}

// retryDelay calculates the delay for a retry attempt using exponential backoff.
func (s *HTTPStager) retryDelay(attempt int) time.Duration {
	delay := s.config.RetryDelay
	if delay == 0 {
		delay = time.Second
	}

	// Exponential backoff: delay * 2^attempt
	for i := 0; i < attempt; i++ {
		delay *= 2
	}

	// Cap at 30 seconds.
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}

	return delay
}

// httpError represents an HTTP error response.
type httpError struct {
	StatusCode int
	Body       string
	// Withheld says that the per-task credential was not sent, and to
	// which host (for a 401 or 403 answer only).
	Withheld string
}

func (e *httpError) Error() string {
	msg := fmt.Sprintf("HTTP %d", e.StatusCode)
	if e.Body != "" {
		msg += ": " + e.Body
	}
	if e.Withheld != "" {
		msg += "; " + e.Withheld
	}
	return msg
}

// isFinal reports whether a failed request must not be retried: a 4xx
// answer, a refused redirect or a refused address.
func isFinal(err error) bool {
	return isClientError(err) || errors.Is(err, errCredentialRedirect) || errors.Is(err, errStageInAddressRefused)
}

// isClientError returns true if the error is a 4xx client error.
func isClientError(err error) bool {
	if he, ok := err.(*httpError); ok {
		return he.StatusCode >= 400 && he.StatusCode < 500
	}
	return false
}

// Verify interface compliance.
var _ staging.Stager = (*HTTPStager)(nil)
