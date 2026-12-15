package cli

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTestClient builds a bare Client pointed at the given base URL, with a
// quiet logger (no auth token needed for these tests).
func newTestClient(baseURL string) *Client {
	logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelError}))
	return &Client{
		BaseURL:    baseURL,
		HTTPClient: &http.Client{},
		Logger:     logger,
	}
}

// TestDownloadFile_HappyPath verifies a normal download, where the server's
// declared Content-Length matches what is actually sent, still succeeds and
// produces byte-identical content.
func TestDownloadFile_HappyPath(t *testing.T) {
	content := bytes.Repeat([]byte("a"), 300000) // spans the 256 KiB boundary from #215

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
		w.WriteHeader(http.StatusOK)
		w.Write(content)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	destPath := filepath.Join(t.TempDir(), "out.bin")

	if err := c.DownloadFile("file:///whatever", "", destPath); err != nil {
		t.Fatalf("DownloadFile failed: %v", err)
	}

	got, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("content mismatch: got %d bytes, want %d bytes", len(got), len(content))
	}
}

// truncatedContentLengthHandler hijacks the connection so it can send a
// Content-Length header that promises declaredLen bytes while only ever
// writing the shorter body, then closes the connection. This reproduces the
// GoWe #215 signature (a transfer that ends short of what was declared) at
// the transport level, bypassing the normal http.ResponseWriter machinery
// which would otherwise refuse a Content-Length/body-size mismatch outright.
func truncatedContentLengthHandler(body []byte, declaredLen int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", declaredLen)
		rw.Write(body)
		rw.Flush()
		// Close the connection now, before declaredLen bytes have actually
		// been sent -- the client will observe an early EOF.
	}
}

// TestDownloadFile_ShortBody verifies that a body shorter than the
// server-declared Content-Length is treated as a loud, retryable failure
// naming both the expected and actual byte counts -- never as a silently
// accepted truncated file.
func TestDownloadFile_ShortBody(t *testing.T) {
	const declaredLen = 268866 // the exact expected size from the captured #215 incident
	const actualLen = 262144   // the exact truncated size from the captured #215 incident

	body := bytes.Repeat([]byte("b"), actualLen)

	srv := httptest.NewServer(truncatedContentLengthHandler(body, declaredLen))
	defer srv.Close()

	c := newTestClient(srv.URL)
	destPath := filepath.Join(t.TempDir(), "out.bin")

	err := c.DownloadFile("file:///whatever", "", destPath)
	if err == nil {
		t.Fatal("expected error for short body, got nil")
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%d", declaredLen)) {
		t.Errorf("error %q does not mention expected size %d", err.Error(), declaredLen)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%d", actualLen)) {
		t.Errorf("error %q does not mention actual size %d", err.Error(), actualLen)
	}
}

// NewClient's redirect policy: a POST is never redirected (its body may hold
// a secret), a GET may be redirected on the same scheme and host, and never
// to another host.
func TestClient_RedirectPolicy(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // NewClient reads no stored credentials
	var otherHits int
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","data":{}}`))
	}))
	defer other.Close()

	var postBodies int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/post-redirect":
			http.Redirect(w, r, "/landing", http.StatusTemporaryRedirect)
		case "/get-same-host":
			http.Redirect(w, r, "/landing", http.StatusFound)
		case "/get-other-host":
			http.Redirect(w, r, other.URL+"/landing", http.StatusFound)
		case "/landing":
			if r.Method == http.MethodPost {
				postBodies++
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","data":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL, slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelError})))
	c.Token = ""

	if _, err := c.PostSensitive("/post-redirect", map[string]any{"storage_token": "shocksvc_redirect-secret"}); err == nil ||
		!strings.Contains(err.Error(), "redirect of a POST request") {
		t.Errorf("POST redirect: err = %v, want a refusal", err)
	}
	if postBodies != 0 {
		t.Error("the POST body was re-sent to the redirect target")
	}
	if _, err := c.Get("/get-same-host"); err != nil {
		t.Errorf("GET redirect on the same host: %v", err)
	}
	if _, err := c.Get("/get-other-host"); err == nil || !strings.Contains(err.Error(), "another scheme or host") {
		t.Errorf("GET redirect to another host: err = %v, want a refusal", err)
	}
	if otherHits != 0 {
		t.Errorf("the other host got %d request(s), want 0", otherHits)
	}
}

// At debug level Post logs the request body and PostSensitive does not: the
// storage token and a secret value never reach the log, while the server
// still gets them.
func TestPostSensitive_DebugLogOmitsBody(t *testing.T) {
	const (
		storageTok  = "shocksvc_debug-log-storage-secret"
		secretValue = "debug-log-secret-value-42"
	)
	var received []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		received = append(received, string(b))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","data":{"id":"sub_x"}}`))
	}))
	defer srv.Close()

	body := map[string]any{
		"workflow_id":   "wf_x",
		"storage_token": storageTok,
		"storage_host":  "shock.example.org",
		"secrets":       map[string]string{"API_KEY": secretValue},
	}
	post := func(sensitive bool) string {
		var logs bytes.Buffer
		c := newTestClient(srv.URL)
		c.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		var err error
		if sensitive {
			_, err = c.PostSensitive("/api/v1/submissions", body)
		} else {
			_, err = c.Post("/api/v1/submissions", body)
		}
		if err != nil {
			t.Fatalf("post (sensitive %v): %v", sensitive, err)
		}
		return logs.String()
	}

	// Post logs the body at debug level: the check below is meaningful.
	if out := post(false); !strings.Contains(out, storageTok) || !strings.Contains(out, secretValue) {
		t.Fatalf("Post at debug level does not log the request body: %s", out)
	}
	out := post(true)
	if strings.Contains(out, storageTok) || strings.Contains(out, secretValue) {
		t.Errorf("PostSensitive logged a secret: %s", out)
	}
	if !strings.Contains(out, "HTTP request body not logged") {
		t.Errorf("PostSensitive does not log that the body was omitted: %s", out)
	}
	if len(received) != 2 || !strings.Contains(received[1], storageTok) || !strings.Contains(received[1], secretValue) {
		t.Errorf("the server did not get the sensitive body (%d requests)", len(received))
	}
}

// TestDownloadFile_ServerError verifies non-200 responses still surface as
// errors (unchanged behavior).
func TestDownloadFile_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	destPath := filepath.Join(t.TempDir(), "out.bin")

	if err := c.DownloadFile("file:///whatever", "", destPath); err == nil {
		t.Fatal("expected error for 404 response, got nil")
	}
}

// An output download and listing name the submission the output belongs to.
func TestDownloadFile_NamesSubmission(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query().Get("location")+"|"+r.URL.Query().Get("submission_id"))
		if strings.HasSuffix(r.URL.Query().Get("location"), "/dir") {
			w.Write([]byte(`{"status":"ok","data":[]}`))
			return
		}
		w.Write([]byte("x"))
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	if err := c.DownloadFile("file:///o/a b.txt", "sub_1", filepath.Join(t.TempDir(), "a")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListDirectory("file:///o/dir", "sub_1"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"file:///o/a b.txt|sub_1", "file:///o/dir|sub_1"}; strings.Join(queries, ",") != strings.Join(want, ",") {
		t.Errorf("queries = %q, want %q", queries, want)
	}
}
