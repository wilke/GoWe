package execution

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/pkg/staging"
)

func TestHTTPStager_StageIn(t *testing.T) {
	// Create test server.
	content := []byte("hello world")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s", r.Method)
		}
		w.Write(content)
	}))
	defer server.Close()

	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:    10 * time.Second,
		MaxRetries: 1,
	}, nil)

	// Create temp directory.
	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "downloaded.txt")

	// Stage in.
	err := stager.StageIn(context.Background(), server.URL+"/file.txt", destPath, staging.StageOptions{})
	if err != nil {
		t.Fatalf("StageIn failed: %v", err)
	}

	// Verify file content.
	got, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(got) != string(content) {
		t.Errorf("content = %q, want %q", got, content)
	}
}

func TestHTTPStager_StageIn_Retry(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("success"))
	}))
	defer server.Close()

	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:    10 * time.Second,
		MaxRetries: 3,
		RetryDelay: 10 * time.Millisecond,
	}, nil)

	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "retry.txt")

	err := stager.StageIn(context.Background(), server.URL+"/file.txt", destPath, staging.StageOptions{})
	if err != nil {
		t.Fatalf("StageIn failed: %v", err)
	}

	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
}

func TestHTTPStager_StageIn_ClientError_NoRetry(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:    10 * time.Second,
		MaxRetries: 3,
		RetryDelay: 10 * time.Millisecond,
	}, nil)

	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "notfound.txt")

	err := stager.StageIn(context.Background(), server.URL+"/notfound", destPath, staging.StageOptions{})
	if err == nil {
		t.Fatal("expected error for 404")
	}

	// Should not retry on 4xx errors.
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1 (no retry on 4xx)", attempts)
	}
}

func TestHTTPStager_StageOut(t *testing.T) {
	var receivedContent []byte
	var receivedMethod string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		receivedContent, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:      10 * time.Second,
		MaxRetries:   1,
		UploadMethod: "PUT",
		UploadPath:   server.URL + "/outputs/{taskID}/{filename}",
	}, nil)

	// Create temp file.
	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "output.txt")
	content := []byte("output content")
	if err := os.WriteFile(srcPath, content, 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}

	// Stage out.
	location, err := stager.StageOut(context.Background(), srcPath, "task123", staging.StageOptions{})
	if err != nil {
		t.Fatalf("StageOut failed: %v", err)
	}

	// Verify.
	if receivedMethod != "PUT" {
		t.Errorf("method = %s, want PUT", receivedMethod)
	}
	if string(receivedContent) != string(content) {
		t.Errorf("content = %q, want %q", receivedContent, content)
	}
	expectedURL := server.URL + "/outputs/task123/output.txt"
	if location != expectedURL {
		t.Errorf("location = %s, want %s", location, expectedURL)
	}
}

func TestHTTPStager_StageOut_POST(t *testing.T) {
	var receivedMethod string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:      10 * time.Second,
		MaxRetries:   1,
		UploadMethod: "POST",
		UploadPath:   server.URL + "/upload/{taskID}",
	}, nil)

	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "file.txt")
	os.WriteFile(srcPath, []byte("data"), 0o644)

	_, err := stager.StageOut(context.Background(), srcPath, "task456", staging.StageOptions{})
	if err != nil {
		t.Fatalf("StageOut failed: %v", err)
	}

	if receivedMethod != "POST" {
		t.Errorf("method = %s, want POST", receivedMethod)
	}
}

func TestHTTPStager_Credentials_Bearer(t *testing.T) {
	var authHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		w.Write([]byte("ok"))
	}))
	defer server.Close()

	// Extract host from server URL.
	host := server.URL[7:] // Remove "http://"

	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:    10 * time.Second,
		MaxRetries: 1,
		Credentials: map[string]CredentialSet{
			host: {
				Type:  "bearer",
				Token: "mytoken123",
			},
		},
	}, nil)

	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "file.txt")

	err := stager.StageIn(context.Background(), server.URL+"/secure", destPath, staging.StageOptions{})
	if err != nil {
		t.Fatalf("StageIn failed: %v", err)
	}

	if authHeader != "Bearer mytoken123" {
		t.Errorf("Authorization = %q, want 'Bearer mytoken123'", authHeader)
	}
}

func TestHTTPStager_Credentials_Basic(t *testing.T) {
	var authHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		w.Write([]byte("ok"))
	}))
	defer server.Close()

	host := server.URL[7:]

	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:    10 * time.Second,
		MaxRetries: 1,
		Credentials: map[string]CredentialSet{
			host: {
				Type:     "basic",
				Username: "user",
				Password: "pass",
			},
		},
	}, nil)

	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "file.txt")

	err := stager.StageIn(context.Background(), server.URL+"/secure", destPath, staging.StageOptions{})
	if err != nil {
		t.Fatalf("StageIn failed: %v", err)
	}

	// Basic auth header should be: "Basic dXNlcjpwYXNz" (base64 of "user:pass")
	if authHeader == "" {
		t.Error("no Authorization header set")
	}
	if authHeader[:5] != "Basic" {
		t.Errorf("Authorization = %q, want Basic auth", authHeader)
	}
}

func TestHTTPStager_Credentials_Header(t *testing.T) {
	var customHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		customHeader = r.Header.Get("X-API-Key")
		w.Write([]byte("ok"))
	}))
	defer server.Close()

	host := server.URL[7:]

	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:    10 * time.Second,
		MaxRetries: 1,
		Credentials: map[string]CredentialSet{
			host: {
				Type:        "header",
				HeaderName:  "X-API-Key",
				HeaderValue: "secret123",
			},
		},
	}, nil)

	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "file.txt")

	err := stager.StageIn(context.Background(), server.URL+"/secure", destPath, staging.StageOptions{})
	if err != nil {
		t.Fatalf("StageIn failed: %v", err)
	}

	if customHeader != "secret123" {
		t.Errorf("X-API-Key = %q, want 'secret123'", customHeader)
	}
}

func TestHTTPStager_Credentials_Wildcard(t *testing.T) {
	var authHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		w.Write([]byte("ok"))
	}))
	defer server.Close()

	// Simulate wildcard match (we can't easily test real DNS, but we can test the logic)
	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:    10 * time.Second,
		MaxRetries: 1,
		Credentials: map[string]CredentialSet{
			// Exact match will be used
			server.URL[7:]: {
				Type:  "bearer",
				Token: "matched",
			},
		},
	}, nil)

	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "file.txt")

	err := stager.StageIn(context.Background(), server.URL+"/file", destPath, staging.StageOptions{})
	if err != nil {
		t.Fatalf("StageIn failed: %v", err)
	}

	if authHeader != "Bearer matched" {
		t.Errorf("Authorization = %q, want 'Bearer matched'", authHeader)
	}
}

func TestHTTPStager_DefaultHeaders(t *testing.T) {
	var userAgent string
	var customHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userAgent = r.Header.Get("User-Agent")
		customHeader = r.Header.Get("X-Custom")
		w.Write([]byte("ok"))
	}))
	defer server.Close()

	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:    10 * time.Second,
		MaxRetries: 1,
		DefaultHeaders: map[string]string{
			"User-Agent": "GoWe-Worker/1.0",
			"X-Custom":   "value",
		},
	}, nil)

	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "file.txt")

	err := stager.StageIn(context.Background(), server.URL+"/file", destPath, staging.StageOptions{})
	if err != nil {
		t.Fatalf("StageIn failed: %v", err)
	}

	if userAgent != "GoWe-Worker/1.0" {
		t.Errorf("User-Agent = %q, want 'GoWe-Worker/1.0'", userAgent)
	}
	if customHeader != "value" {
		t.Errorf("X-Custom = %q, want 'value'", customHeader)
	}
}

func TestHTTPStager_WithOverrides(t *testing.T) {
	var authHeader string
	var customHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		customHeader = r.Header.Get("X-Task")
		w.Write([]byte("ok"))
	}))
	defer server.Close()

	baseStager := NewHTTPStager(HTTPStagerConfig{
		Timeout:    10 * time.Second,
		MaxRetries: 1,
		// The per-task credential goes only to listed hosts.
		StagingTokenHosts: []string{server.URL[len("http://"):]},
	}, nil)

	// Apply per-task overrides.
	overrides := &StagerOverrides{
		HTTPHeaders: map[string]string{
			"X-Task": "task-specific",
		},
		HTTPCredential: &CredentialSet{
			Type:  "bearer",
			Token: "override-token",
		},
	}

	stager := baseStager.WithOverrides(overrides)

	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "file.txt")

	err := stager.StageIn(context.Background(), server.URL+"/file", destPath, staging.StageOptions{})
	if err != nil {
		t.Fatalf("StageIn failed: %v", err)
	}

	if authHeader != "Bearer override-token" {
		t.Errorf("Authorization = %q, want 'Bearer override-token'", authHeader)
	}
	if customHeader != "task-specific" {
		t.Errorf("X-Task = %q, want 'task-specific'", customHeader)
	}
}

// taskCredentialOverrides is a task's StagerOverrides carrying the
// submitter's token.
func taskCredentialOverrides() *StagerOverrides {
	return &StagerOverrides{
		HTTPCredential: &CredentialSet{Type: "bearer", Token: "task-token"},
	}
}

// The per-task credential goes only to hosts on --staging-token-http-hosts;
// otherwise the request falls through to the per-host credentials.
func TestHTTPStager_TaskCredential_Hosts(t *testing.T) {
	var authHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		w.Write([]byte("ok"))
	}))
	defer server.Close()

	host := server.URL[len("http://"):]
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	hostOnly := u.Hostname()
	hostCreds := map[string]CredentialSet{host: {Type: "bearer", Token: "host-token"}}

	tests := []struct {
		name  string
		hosts []string
		creds map[string]CredentialSet
		want  string
	}{
		{"empty list", nil, nil, ""},
		{"host not listed", []string{"data.example.org"}, nil, ""},
		{"host listed", []string{host}, nil, "Bearer task-token"},
		{"host listed among others", []string{"data.example.org", host}, nil, "Bearer task-token"},
		{"host listed without its port", []string{hostOnly}, nil, ""},
		{"per-host credential when withheld (empty list)", nil, hostCreds, "Bearer host-token"},
		{"per-host credential when withheld (not listed)", []string{"data.example.org"}, hostCreds, "Bearer host-token"},
		{"per-task credential first when listed", []string{host}, hostCreds, "Bearer task-token"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			authHeader = ""
			stager := NewHTTPStager(HTTPStagerConfig{
				Timeout:           10 * time.Second,
				MaxRetries:        1,
				Credentials:       tc.creds,
				StagingTokenHosts: tc.hosts,
			}, nil).WithOverrides(taskCredentialOverrides())

			destPath := filepath.Join(t.TempDir(), "file.txt")
			if err := stager.StageIn(context.Background(), server.URL+"/file", destPath, staging.StageOptions{}); err != nil {
				t.Fatalf("StageIn failed: %v", err)
			}
			if authHeader != tc.want {
				t.Errorf("Authorization = %q, want %q", authHeader, tc.want)
			}
		})
	}
}

// roundTripFunc is an http.RoundTripper that answers without a connection.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Scheme and host matching, with a transport that records the request
// instead of connecting.
func TestHTTPStager_TaskCredential_SchemeAndHost(t *testing.T) {
	tests := []struct {
		name     string
		hosts    []string
		location string
		want     bool
	}{
		{"https to a listed host", []string{"data.example.org"}, "https://data.example.org/f", true},
		{"case-insensitive (URL)", []string{"data.example.org"}, "https://Data.Example.ORG/f", true},
		{"case-insensitive (entry)", []string{"DATA.Example.org"}, "https://data.example.org/f", true},
		{"listed with another port", []string{"data.example.org:8443"}, "https://data.example.org:9443/f", false},
		{"listed without port, URL with port", []string{"data.example.org"}, "https://data.example.org:8443/f", false},

		// The scheme's default port is filled in on both sides.
		{"https: listed with :443, URL without port", []string{"data.example.org:443"}, "https://data.example.org/f", true},
		{"https: listed without port, URL with :443", []string{"data.example.org"}, "https://data.example.org:443/f", true},
		{"http: listed with :80, URL without port", []string{"127.0.0.1:80"}, "http://127.0.0.1/f", true},
		{"http: listed without port, URL with :80", []string{"127.0.0.1"}, "http://127.0.0.1:80/f", true},
		{"https: listed with :80, URL without port", []string{"data.example.org:80"}, "https://data.example.org/f", false},
		{"http: listed with :443, URL without port", []string{"127.0.0.1:443"}, "http://127.0.0.1/f", false},
		{"ipv6: listed without port, URL with :443", []string{"[::1]"}, "https://[::1]:443/f", true},

		{"subdomain of a listed host", []string{"example.org"}, "https://data.example.org/f", false},
		{"plain http to a listed non-loopback host", []string{"data.example.org"}, "http://data.example.org/f", false},
		{"plain http to a listed non-loopback host and port", []string{"data.example.org:8080"}, "http://data.example.org:8080/f", false},
		{"plain http to listed localhost (a name, not loopback)", []string{"localhost:8080"}, "http://localhost:8080/f", false},
		{"https to listed localhost", []string{"localhost:8443"}, "https://localhost:8443/f", true},
		{"plain http to a listed 127.0.0.0/8 address", []string{"127.1.2.3:8080"}, "http://127.1.2.3:8080/f", true},
		{"plain http to listed ::1", []string{"[::1]:8080"}, "http://[::1]:8080/f", true},
		{"plain http to listed IPv4-mapped loopback", []string{"[::ffff:127.0.0.1]:8080"}, "http://[::ffff:127.0.0.1]:8080/f", true},
		{"plain http to localhost, not listed", nil, "http://localhost:8080/f", false},
		{"empty list", nil, "https://data.example.org/f", false},

		// Non-ASCII hosts: strings.ToLower maps U+0130 to "i", while the
		// transport dials the IDNA form.
		{"non-ascii host (U+0130)", []string{"files.example.org"}, "https://fİles.example.org/f", false},
		{"non-ascii host, percent-encoded", []string{"files.example.org"}, "https://f%C4%B0les.example.org/f", false},
		{"non-ascii host (Kelvin sign)", []string{"key.example.org"}, "https://Key.example.org/f", false},
		{"percent-encoded percent", []string{"data.example.org"}, "https://data.example.org%25/f", false},
		{"user info naming a listed host", []string{"listed.example.org"}, "https://listed.example.org@other.example/f", false},
		{"trailing dot", []string{"files.example.org"}, "https://files.example.org./f", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var requests int
			var authHeader string
			base := NewHTTPStager(HTTPStagerConfig{
				Timeout:           10 * time.Second,
				MaxRetries:        1,
				StagingTokenHosts: tc.hosts,
			}, nil)
			base.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				authHeader = req.Header.Get("Authorization")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("ok")),
					Request:    req,
				}, nil
			})
			stager := base.WithOverrides(taskCredentialOverrides())

			destPath := filepath.Join(t.TempDir(), "file.txt")
			if err := stager.StageIn(context.Background(), tc.location, destPath, staging.StageOptions{}); err != nil {
				t.Fatalf("StageIn failed: %v", err)
			}
			if requests != 1 {
				t.Fatalf("requests = %d, want 1", requests)
			}
			if sent := authHeader == "Bearer task-token"; sent != tc.want {
				t.Errorf("Authorization = %q, task credential sent = %v, want %v", authHeader, sent, tc.want)
			}
			// No Bearer header at all (Go's client turns URL user info
			// into a Basic one by itself).
			if !tc.want && strings.HasPrefix(authHeader, "Bearer ") {
				t.Errorf("Authorization = %q, want no Bearer credential", authHeader)
			}
		})
	}
}

func TestIsLoopbackHost(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{"127.0.0.1", true},
		{"127.1.2.3", true},
		{"::1", true},
		{"::ffff:127.0.0.1", true},
		{"localhost", false},
		{"LOCALHOST", false},
		{"10.0.0.1", false},
		{"::2", false},
		{"::1%lo", false},
		{"data.example.org", false},
	}
	for _, tc := range tests {
		if got := isLoopbackHost(tc.host); got != tc.want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

// A request carrying the per-task credential does not follow a redirect to
// another host; other redirects behave as before.
func TestHTTPStager_TaskCredential_Redirect(t *testing.T) {
	var targetHits int
	var targetAuth string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		targetAuth = r.Header.Get("Authorization")
		w.Write([]byte("ok"))
	}))
	defer target.Close()

	var originAuth []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originAuth = append(originAuth, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/elsewhere":
			http.Redirect(w, r, target.URL+"/file", http.StatusFound)
		case "/same":
			http.Redirect(w, r, "/file", http.StatusFound)
		default:
			w.Write([]byte("ok"))
		}
	}))
	defer origin.Close()

	originHost := origin.URL[len("http://"):]
	targetHost := target.URL[len("http://"):]
	newStager := func(hosts []string) *HTTPStager {
		return NewHTTPStager(HTTPStagerConfig{
			Timeout:           10 * time.Second,
			MaxRetries:        1,
			StagingTokenHosts: hosts,
		}, nil).WithOverrides(taskCredentialOverrides())
	}
	destPath := filepath.Join(t.TempDir(), "file.txt")

	t.Run("to another host with the credential: refused", func(t *testing.T) {
		targetHits, targetAuth = 0, ""
		// Refused even when the target is listed too.
		err := newStager([]string{originHost, targetHost}).StageIn(context.Background(), origin.URL+"/elsewhere", destPath, staging.StageOptions{})
		if err == nil {
			t.Fatal("redirect to another host followed for a request carrying the task credential")
		}
		if !errors.Is(err, errTaskCredentialRedirect) {
			t.Errorf("err = %v, want errTaskCredentialRedirect", err)
		}
		if targetHits != 0 || targetAuth != "" {
			t.Errorf("target hits = %d, Authorization = %q; want no request", targetHits, targetAuth)
		}
	})

	t.Run("to another host, credential withheld: followed", func(t *testing.T) {
		targetHits, targetAuth = 0, ""
		err := newStager(nil).StageIn(context.Background(), origin.URL+"/elsewhere", destPath, staging.StageOptions{})
		if err != nil {
			t.Fatalf("StageIn failed: %v", err)
		}
		if targetHits != 1 || targetAuth != "" {
			t.Errorf("target hits = %d, Authorization = %q; want 1 request without Authorization", targetHits, targetAuth)
		}
	})

	t.Run("same host with the credential: followed", func(t *testing.T) {
		originAuth = nil
		err := newStager([]string{originHost}).StageIn(context.Background(), origin.URL+"/same", destPath, staging.StageOptions{})
		if err != nil {
			t.Fatalf("StageIn failed: %v", err)
		}
		if len(originAuth) != 2 || originAuth[0] != "Bearer task-token" || originAuth[1] != "Bearer task-token" {
			t.Errorf("Authorization on origin requests = %q, want the task credential on both", originAuth)
		}
	})
}

// A task with both a timeout override and a credential gets a client of its
// own (WithOverrides); that client keeps the redirect policy.
func TestHTTPStager_TaskCredential_TimeoutOverrideRedirect(t *testing.T) {
	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		w.Write([]byte("ok"))
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/file", http.StatusFound)
	}))
	defer origin.Close()

	timeout := 7 * time.Second
	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:           10 * time.Second,
		MaxRetries:        1,
		StagingTokenHosts: []string{origin.URL[len("http://"):], target.URL[len("http://"):]},
	}, nil).WithOverrides(&StagerOverrides{
		HTTPTimeout:    &timeout,
		HTTPCredential: &CredentialSet{Type: "bearer", Token: "task-token"},
	})
	if stager.client.Timeout != timeout {
		t.Fatalf("client timeout = %v, want the override %v", stager.client.Timeout, timeout)
	}

	destPath := filepath.Join(t.TempDir(), "file.txt")
	err := stager.StageIn(context.Background(), origin.URL+"/elsewhere", destPath, staging.StageOptions{})
	if !errors.Is(err, errTaskCredentialRedirect) {
		t.Fatalf("err = %v, want errTaskCredentialRedirect", err)
	}
	if targetHits != 0 {
		t.Errorf("target hits = %d, want 0", targetHits)
	}
}

// StageOut applies the same rules as StageIn to the per-task credential.
func TestHTTPStager_TaskCredential_StageOut(t *testing.T) {
	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	var originAuth []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originAuth = append(originAuth, r.Header.Get("Authorization"))
		io.Copy(io.Discard, r.Body)
		switch {
		case strings.HasPrefix(r.URL.Path, "/r307/"):
			http.Redirect(w, r, target.URL+"/in", http.StatusTemporaryRedirect)
		case strings.HasPrefix(r.URL.Path, "/r303/"):
			http.Redirect(w, r, target.URL+"/in", http.StatusSeeOther)
		default:
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer origin.Close()

	originHost := origin.URL[len("http://"):]
	targetHost := target.URL[len("http://"):]
	srcPath := filepath.Join(t.TempDir(), "out.txt")
	if err := os.WriteFile(srcPath, []byte("output"), 0o644); err != nil {
		t.Fatal(err)
	}
	newStager := func(hosts []string, uploadPath string) *HTTPStager {
		return NewHTTPStager(HTTPStagerConfig{
			Timeout:           10 * time.Second,
			MaxRetries:        1,
			UploadPath:        uploadPath,
			StagingTokenHosts: hosts,
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		}, nil).WithOverrides(taskCredentialOverrides())
	}

	t.Run("listed: sent", func(t *testing.T) {
		originAuth = nil
		if _, err := newStager([]string{originHost}, origin.URL+"/o/{taskID}/{filename}").StageOut(context.Background(), srcPath, "t1", staging.StageOptions{}); err != nil {
			t.Fatalf("StageOut failed: %v", err)
		}
		if len(originAuth) != 1 || originAuth[0] != "Bearer task-token" {
			t.Errorf("Authorization = %q, want the task credential", originAuth)
		}
	})

	t.Run("not listed: not sent", func(t *testing.T) {
		originAuth = nil
		if _, err := newStager([]string{"data.example.org"}, origin.URL+"/o/{taskID}/{filename}").StageOut(context.Background(), srcPath, "t1", staging.StageOptions{}); err != nil {
			t.Fatalf("StageOut failed: %v", err)
		}
		if len(originAuth) != 1 || originAuth[0] != "" {
			t.Errorf("Authorization = %q, want none", originAuth)
		}
	})

	// Go's client does not follow a 307 for a body it cannot replay (the
	// file): the upload fails with the 307, and nothing reaches the target.
	t.Run("307 to another origin: not followed", func(t *testing.T) {
		targetHits, originAuth = 0, nil
		_, err := newStager([]string{originHost, targetHost}, origin.URL+"/r307/{taskID}/{filename}").StageOut(context.Background(), srcPath, "t1", staging.StageOptions{})
		if err == nil {
			t.Fatal("StageOut succeeded through a 307 to another origin")
		}
		if targetHits != 0 {
			t.Errorf("target hits = %d, want 0", targetHits)
		}
		if len(originAuth) != 1 || originAuth[0] != "Bearer task-token" {
			t.Errorf("Authorization on the origin = %q, want the task credential once", originAuth)
		}
	})

	// A 303 is followed as a GET, through checkRedirect: refused.
	t.Run("303 to another origin: refused", func(t *testing.T) {
		targetHits = 0
		_, err := newStager([]string{originHost, targetHost}, origin.URL+"/r303/{taskID}/{filename}").StageOut(context.Background(), srcPath, "t1", staging.StageOptions{})
		if !errors.Is(err, errTaskCredentialRedirect) {
			t.Fatalf("err = %v, want errTaskCredentialRedirect", err)
		}
		if targetHits != 0 {
			t.Errorf("target hits = %d, want 0", targetHits)
		}
	})
}

// redirectingTransport answers without a connection: a 302 to
// routes[scheme://host/path] when there is one, 200 otherwise. It records
// each request's URL and headers.
func redirectingTransport(routes map[string]string, urls *[]string, headers *[]http.Header) http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		*urls = append(*urls, req.URL.String())
		*headers = append(*headers, req.Header.Clone())
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("ok")),
			Request:    req,
		}
		if loc, ok := routes[req.URL.Scheme+"://"+req.URL.Host+req.URL.Path]; ok {
			resp.StatusCode = http.StatusFound
			resp.Header.Set("Location", loc)
		}
		return resp, nil
	})
}

// Redirects that Go's own policy would follow with the credential (scheme or
// port change, subdomain, any custom header) are refused, for every
// credential type, also after a same-origin hop.
func TestHTTPStager_TaskCredential_RedirectCases(t *testing.T) {
	bearer := CredentialSet{Type: "bearer", Token: "task-token"}
	header := CredentialSet{Type: "header", HeaderName: "X-Api-Key", HeaderValue: "task-token"}
	basic := CredentialSet{Type: "basic", Username: "user", Password: "task-token"}
	hasCred := func(cred CredentialSet, h http.Header) bool {
		switch cred.Type {
		case "header":
			return h.Get(cred.HeaderName) == cred.HeaderValue
		case "basic":
			return strings.HasPrefix(h.Get("Authorization"), "Basic ")
		}
		return h.Get("Authorization") == "Bearer "+cred.Token
	}

	tests := []struct {
		name     string
		cred     CredentialSet
		routes   map[string]string
		start    string
		wantURLs []string
	}{
		{"https to http on the same host", bearer,
			map[string]string{"https://data.example.org/a": "http://data.example.org/a"},
			"https://data.example.org/a", []string{"https://data.example.org/a"}},
		{"to another port on the same host", bearer,
			map[string]string{"https://data.example.org/a": "https://data.example.org:8443/a"},
			"https://data.example.org/a", []string{"https://data.example.org/a"}},
		{"to a subdomain (listed too)", bearer,
			map[string]string{"https://example.org/a": "https://data.example.org/a"},
			"https://example.org/a", []string{"https://example.org/a"}},
		{"header credential to another host", header,
			map[string]string{"https://data.example.org/a": "https://other.example/a"},
			"https://data.example.org/a", []string{"https://data.example.org/a"}},
		{"basic credential to another host", basic,
			map[string]string{"https://data.example.org/a": "https://other.example/a"},
			"https://data.example.org/a", []string{"https://data.example.org/a"}},
		{"same-origin hop, then a cross-origin hop", bearer,
			map[string]string{
				"https://data.example.org/a": "/b",
				"https://data.example.org/b": "https://other.example/c",
			},
			"https://data.example.org/a", []string{"https://data.example.org/a", "https://data.example.org/b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var urls []string
			var headers []http.Header
			base := NewHTTPStager(HTTPStagerConfig{
				Timeout:           10 * time.Second,
				MaxRetries:        1,
				StagingTokenHosts: []string{"data.example.org", "data.example.org:8443", "example.org"},
			}, nil)
			base.client.Transport = redirectingTransport(tc.routes, &urls, &headers)
			cred := tc.cred
			stager := base.WithOverrides(&StagerOverrides{HTTPCredential: &cred})

			destPath := filepath.Join(t.TempDir(), "file.txt")
			err := stager.StageIn(context.Background(), tc.start, destPath, staging.StageOptions{})
			if !errors.Is(err, errTaskCredentialRedirect) {
				t.Fatalf("err = %v, want errTaskCredentialRedirect", err)
			}
			if !reflect.DeepEqual(urls, tc.wantURLs) {
				t.Errorf("requests = %q, want %q", urls, tc.wantURLs)
			}
			for i, h := range headers {
				if !hasCred(tc.cred, h) {
					t.Errorf("request %d (%s) without the task credential", i, urls[i])
				}
			}
		})
	}
}

// A refused redirect is final (no retry), and its error names the target's
// scheme and host only.
func TestHTTPStager_TaskCredential_RefusedRedirectNotRetried(t *testing.T) {
	const elsewhere = "https://other.example/secret/path?sig=query-secret"
	routes := map[string]string{
		"https://data.example.org/a":           elsewhere,
		"https://data.example.org/up/t1/f.txt": elsewhere,
	}
	srcPath := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(srcPath, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, op := range []string{"StageIn", "StageOut"} {
		t.Run(op, func(t *testing.T) {
			var urls []string
			var headers []http.Header
			base := NewHTTPStager(HTTPStagerConfig{
				Timeout:           10 * time.Second,
				MaxRetries:        3,
				RetryDelay:        time.Millisecond,
				UploadPath:        "https://data.example.org/up/{taskID}/{filename}",
				StagingTokenHosts: []string{"data.example.org"},
			}, nil)
			base.client.Transport = redirectingTransport(routes, &urls, &headers)
			stager := base.WithOverrides(taskCredentialOverrides())

			var err error
			if op == "StageIn" {
				err = stager.StageIn(context.Background(), "https://data.example.org/a", filepath.Join(t.TempDir(), "f"), staging.StageOptions{})
			} else {
				_, err = stager.StageOut(context.Background(), srcPath, "t1", staging.StageOptions{})
			}
			if !errors.Is(err, errTaskCredentialRedirect) {
				t.Fatalf("err = %v, want errTaskCredentialRedirect", err)
			}
			if len(urls) != 1 {
				t.Errorf("requests = %q, want exactly 1 (no retry)", urls)
			}
			msg := err.Error()
			if !strings.Contains(msg, "https://other.example") {
				t.Errorf("error %q does not name the target's scheme and host", msg)
			}
			for _, leak := range []string{"/secret/path", "query-secret", "sig=", "task-token"} {
				if strings.Contains(msg, leak) {
					t.Errorf("error %q contains %q", msg, leak)
				}
			}
		})
	}
}

// A 401/403 answer to a request the per-task credential was withheld from
// says so, naming the host and the flag (the host only).
func TestHTTPStager_TaskCredential_WithheldUnauthorized(t *testing.T) {
	var requests int
	status := http.StatusUnauthorized
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(status)
	}))
	defer server.Close()

	host := server.URL[len("http://"):]
	want := "staging token not sent to " + host + " (not in --staging-token-http-hosts)"
	location := server.URL + "/data/file.txt?sig=query-secret"
	srcPath := filepath.Join(t.TempDir(), "out.txt")
	if err := os.WriteFile(srcPath, []byte("output"), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		status   int
		hosts    []string
		wantNote bool
	}{
		{"401, withheld", http.StatusUnauthorized, nil, true},
		{"403, withheld", http.StatusForbidden, nil, true},
		{"404, withheld: no note", http.StatusNotFound, nil, false},
		{"401, sent: no note", http.StatusUnauthorized, []string{host}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status = tc.status
			stager := NewHTTPStager(HTTPStagerConfig{
				Timeout:           10 * time.Second,
				MaxRetries:        3,
				RetryDelay:        time.Millisecond,
				UploadPath:        server.URL + "/up/{taskID}/{filename}",
				StagingTokenHosts: tc.hosts,
				Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
			}, nil).WithOverrides(taskCredentialOverrides())

			for _, op := range []string{"StageIn", "StageOut"} {
				requests = 0
				var err error
				if op == "StageIn" {
					err = stager.StageIn(context.Background(), location, filepath.Join(t.TempDir(), "f"), staging.StageOptions{})
				} else {
					_, err = stager.StageOut(context.Background(), srcPath, "t1", staging.StageOptions{})
				}
				if err == nil {
					t.Fatalf("%s: no error for HTTP %d", op, tc.status)
				}
				msg := err.Error()
				if tc.wantNote && !strings.Contains(msg, want) {
					t.Errorf("%s: error %q does not contain %q", op, msg, want)
				}
				if !tc.wantNote && strings.Contains(msg, "staging token not sent") {
					t.Errorf("%s: error %q has the withheld note", op, msg)
				}
				for _, leak := range []string{"/data/file.txt", "query-secret", "task-token"} {
					if strings.Contains(msg, leak) {
						t.Errorf("%s: error %q contains %q", op, msg, leak)
					}
				}
				if requests != 1 {
					t.Errorf("%s: requests = %d, want 1", op, requests)
				}
			}
		})
	}
}

// With TLS verification off the per-task credential is never sent over
// https; plain http to a listed loopback address is unaffected.
func TestHTTPStager_TaskCredential_InsecureSkipVerify(t *testing.T) {
	tests := []struct {
		location string
		want     bool
	}{
		{"https://data.example.org/f", false},
		{"https://127.0.0.1:9443/f", false},
		{"http://127.0.0.1:9000/f", true},
	}
	for _, tc := range tests {
		t.Run(tc.location, func(t *testing.T) {
			var logs bytes.Buffer
			var authHeader string
			base := NewHTTPStager(HTTPStagerConfig{
				Timeout:           10 * time.Second,
				MaxRetries:        1,
				StagingTokenHosts: []string{"data.example.org", "127.0.0.1:9443", "127.0.0.1:9000"},
				Logger:            slog.New(slog.NewTextHandler(&logs, nil)),
			}, &tls.Config{InsecureSkipVerify: true})
			base.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				authHeader = req.Header.Get("Authorization")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("ok")),
					Request:    req,
				}, nil
			})
			stager := base.WithOverrides(taskCredentialOverrides())

			if err := stager.StageIn(context.Background(), tc.location, filepath.Join(t.TempDir(), "f"), staging.StageOptions{}); err != nil {
				t.Fatalf("StageIn failed: %v", err)
			}
			if sent := authHeader == "Bearer task-token"; sent != tc.want {
				t.Errorf("Authorization = %q, task credential sent = %v, want %v", authHeader, sent, tc.want)
			}
			if !tc.want && !strings.Contains(logs.String(), "--insecure") {
				t.Errorf("WARN does not say why (--insecure):\n%s", logs.String())
			}
		})
	}
}

// One WARN per task and host, naming the host only.
func TestHTTPStager_TaskCredential_WarnOncePerHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	defer server.Close()

	var logs bytes.Buffer
	base := NewHTTPStager(HTTPStagerConfig{
		Timeout:    10 * time.Second,
		MaxRetries: 1,
		Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
	}, nil)
	overrides := &StagerOverrides{
		HTTPCredential: &CredentialSet{Type: "bearer", Token: "task-token-secret"},
	}
	destPath := filepath.Join(t.TempDir(), "file.txt")
	location := server.URL + "/data/file.txt?sig=query-secret"

	stager := base.WithOverrides(overrides)
	for i := 0; i < 3; i++ {
		if err := stager.StageIn(context.Background(), location, destPath, staging.StageOptions{}); err != nil {
			t.Fatalf("StageIn failed: %v", err)
		}
	}
	out := logs.String()
	if n := strings.Count(out, "staging token not sent"); n != 1 {
		t.Fatalf("%d warnings for one task and host, want 1:\n%s", n, out)
	}
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, server.URL[len("http://"):]) {
		t.Errorf("warning without level WARN or the host:\n%s", out)
	}
	for _, leak := range []string{"task-token-secret", "query-secret", "/data/file.txt"} {
		if strings.Contains(out, leak) {
			t.Errorf("warning contains %q:\n%s", leak, out)
		}
	}

	// Another task warns again.
	if err := base.WithOverrides(overrides).StageIn(context.Background(), location, destPath, staging.StageOptions{}); err != nil {
		t.Fatalf("StageIn failed: %v", err)
	}
	if n := strings.Count(logs.String(), "staging token not sent"); n != 2 {
		t.Errorf("%d warnings after a second task, want 2", n)
	}
}

func TestHTTPStager_StageIn_UnsupportedScheme(t *testing.T) {
	stager := NewHTTPStager(HTTPStagerConfig{}, nil)

	tmpDir := t.TempDir()
	destPath := filepath.Join(tmpDir, "file.txt")

	err := stager.StageIn(context.Background(), "file:///local/file", destPath, staging.StageOptions{})
	if err == nil {
		t.Fatal("expected error for file:// scheme")
	}
}

func TestHTTPStager_StageOut_NoUploadPath(t *testing.T) {
	stager := NewHTTPStager(HTTPStagerConfig{}, nil)

	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "file.txt")
	os.WriteFile(srcPath, []byte("data"), 0o644)

	_, err := stager.StageOut(context.Background(), srcPath, "task123", staging.StageOptions{})
	if err == nil {
		t.Fatal("expected error when no upload path configured")
	}
}

func TestHTTPStager_URLTemplateExpansion(t *testing.T) {
	var receivedPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:      10 * time.Second,
		MaxRetries:   1,
		UploadMethod: "PUT",
		UploadPath:   server.URL + "/data/{taskID}/outputs/{basename}.processed",
	}, nil)

	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "results.csv")
	os.WriteFile(srcPath, []byte("data"), 0o644)

	_, err := stager.StageOut(context.Background(), srcPath, "job-42", staging.StageOptions{})
	if err != nil {
		t.Fatalf("StageOut failed: %v", err)
	}

	expected := "/data/job-42/outputs/results.processed"
	if receivedPath != expected {
		t.Errorf("path = %s, want %s", receivedPath, expected)
	}
}

func TestHTTPStager_RelPathToken(t *testing.T) {
	var gotPaths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	stager := NewHTTPStager(HTTPStagerConfig{
		Timeout:      10 * time.Second,
		MaxRetries:   1,
		UploadMethod: "PUT",
		UploadPath:   server.URL + "/o/{taskID}/{relpath}",
	}, nil)

	src := filepath.Join(t.TempDir(), "f.js")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		rel     string
		want    string
		wantErr bool
	}{
		{"empty is basename", "", "/o/t1/f.js", false},
		{"nested", "a/b/f.js", "/o/t1/a/b/f.js", false},
		{"escape rejected", "../x", "", true},
		{"absolute rejected", "/etc/x", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotPaths = nil
			_, err := stager.StageOut(context.Background(), src, "t1", staging.StageOptions{RelPath: tc.rel})
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				if len(gotPaths) != 0 {
					t.Fatalf("request sent despite unsafe relpath: %v", gotPaths)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(gotPaths) != 1 || gotPaths[0] != tc.want {
				t.Fatalf("paths = %v, want %s", gotPaths, tc.want)
			}
		})
	}
}
