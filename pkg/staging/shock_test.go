package staging

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testNodeID  = "2b1c6f0e-8a52-4c1e-9f0a-3d5e7b9c1a20"
	testNodeID2 = "7d0e5a4b-1c2f-4e3d-8b9a-0f1e2d3c4b5a"
)

func TestParseShockURI(t *testing.T) {
	tests := []struct {
		name        string
		uri         string
		defaultHost string
		wantHost    string
		wantNodeID  string
		wantErr     bool
	}{
		{name: "full URI", uri: "shock://p3.theseed.org/node/" + testNodeID, wantHost: "p3.theseed.org", wantNodeID: testNodeID},
		{name: "with download query", uri: "shock://p3.theseed.org/node/" + testNodeID + "?download", wantHost: "p3.theseed.org", wantNodeID: testNodeID},
		{name: "host with port", uri: "shock://127.0.0.1:7445/node/" + testNodeID, wantHost: "127.0.0.1:7445", wantNodeID: testNodeID},
		{name: "scheme in upper case", uri: "SHOCK://p3.theseed.org/node/" + testNodeID, wantHost: "p3.theseed.org", wantNodeID: testNodeID},
		{name: "just nodeID with default host", uri: "shock://" + testNodeID, defaultHost: "default.example.com", wantHost: "default.example.com", wantNodeID: testNodeID},
		{name: "node/id format with default host", uri: "shock://node/" + testNodeID, defaultHost: "default.example.com", wantHost: "default.example.com", wantNodeID: testNodeID},
		{name: "just nodeID without default host", uri: "shock://" + testNodeID, wantErr: true},
		{name: "wrong scheme", uri: "http://p3.theseed.org/node/" + testNodeID, wantErr: true},
		{name: "invalid format", uri: "shock://", wantErr: true},
		{name: "node id not a UUID", uri: "shock://p3.theseed.org/node/abc123", wantErr: true},
		{name: "host alone is no node", uri: "shock://p3.theseed.org", defaultHost: "d.example.com", wantErr: true},
		{name: "extra path segments", uri: "shock://p3.theseed.org/node/" + testNodeID + "/acl", wantErr: true},
		{name: "userinfo in host", uri: "shock://user@evil.example/node/" + testNodeID, wantErr: true},
		{name: "bad port", uri: "shock://h.example:99999/node/" + testNodeID, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, nodeID, err := parseShockURI(tt.uri, tt.defaultHost)
			if tt.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if host != tt.wantHost {
				t.Errorf("host = %q, want %q", host, tt.wantHost)
			}
			if nodeID != tt.wantNodeID {
				t.Errorf("nodeID = %q, want %q", nodeID, tt.wantNodeID)
			}
		})
	}
}

func TestShockDestinationHost(t *testing.T) {
	tests := []struct {
		dest    string
		want    string
		wantErr bool
	}{
		{dest: "shock://shock.example.org", want: "shock.example.org"},
		{dest: "shock://shock.example.org/", want: "shock.example.org"},
		{dest: "shock://127.0.0.1:7445/results/sub", want: "127.0.0.1:7445"},
		{dest: "Shock://[::1]:7445", want: "[::1]:7445"},
		{dest: "shock://", wantErr: true},
		{dest: "shock://a@b.example", wantErr: true},
		{dest: "ws:///alice@bvbrc/home/", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.dest, func(t *testing.T) {
			got, err := ShockDestinationHost(tt.dest)
			if tt.wantErr {
				if err == nil {
					t.Errorf("expected error, got host %q", got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("ShockDestinationHost = (%q, %v), want %q", got, err, tt.want)
			}
		})
	}
}

func TestValidateOutputDestination(t *testing.T) {
	tests := []struct {
		dest    string
		wantErr string // "" = accepted
	}{
		{dest: ""},
		{dest: "shock://shock.example.org"},
		{dest: "shock://shock.example.org/"},
		{dest: "shock://127.0.0.1:7445"},
		{dest: "shock://[::1]:7445/"},
		{dest: "shock://shock.example.org/results", wantErr: "without a path"},
		{dest: "shock://shock.example.org?token=x", wantErr: "without a path"},
		{dest: "shock://user@shock.example.org", wantErr: "without a path"},
		{dest: "Shock://shock.example.org", wantErr: "lower case"},
		{dest: "shock://", wantErr: "missing host"},
		{dest: "shock://bad_host", wantErr: "only ASCII letters"},
		{dest: "ws:///alice@bvbrc/home/out/"},
		{dest: "ws:///alice@bvbrc/home/out" + string([]byte{0xe2, 0x80, 0x90}) + "draft/", wantErr: "U+2010"},
		{dest: "s3://bucket/prefix"},
	}
	for _, tt := range tests {
		t.Run(tt.dest, func(t *testing.T) {
			err := ValidateOutputDestination(tt.dest)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), "output_destination") {
				t.Fatalf("err = %v, want it to name output_destination and contain %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), "token=x") {
				t.Errorf("error repeats the query: %v", err)
			}
		})
	}
}

func TestCheckShockDestinationCaller(t *testing.T) {
	tests := []struct {
		name       string
		dest       string
		hasToken   bool
		service    bool
		storageTok bool
		wantErr    string // "" = accepted
	}{
		{"shock, provider token", "shock://shock.example.org", true, false, false, ""},
		{"shock, anonymous", "shock://shock.example.org", false, false, false, "provider token"},
		{"shock, service identity", "shock://shock.example.org", false, true, false, "storage_token"},
		{"shock, service identity with a token", "shock://shock.example.org", true, true, false, "storage_token"},
		{"shock, service identity with a storage token", "shock://shock.example.org", false, true, true, ""},
		{"shock, user with a provider token and a storage token", "shock://shock.example.org", true, false, true, ""},
		{"shock, anonymous with a storage token", "shock://shock.example.org", false, false, true, "provider token"},
		{"ws, anonymous", "ws:///alice@bvbrc/home/out/", false, false, false, ""},
		{"ws, service identity", "ws:///alice@bvbrc/home/out/", false, true, false, ""},
		{"none, anonymous", "", false, false, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckShockDestinationCaller(tt.dest, tt.hasToken, tt.service, tt.storageTok)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "output_destination") || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want one naming output_destination and %q", err, tt.wantErr)
			}
		})
	}
}

func TestValidShockExpiration(t *testing.T) {
	for s, want := range map[string]bool{"30D": true, "12H": true, "90M": true, "1D": true, "01D": true, "0D": false, "00H": false, "": false, "30d": false, "D": false, "30": false, "1W": false, " 30D": false, "99999999999999999999D": false} {
		if got := ValidShockExpiration(s); got != want {
			t.Errorf("ValidShockExpiration(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestShockStager_Supports(t *testing.T) {
	stager := NewShockStager(ShockConfig{})

	tests := []struct {
		scheme string
		want   bool
	}{
		{"shock", true},
		{"Shock", false},
		{"s3", false},
		{"file", false},
		{"http", false},
		{"", false},
	}

	for _, tt := range tests {
		got := stager.Supports(tt.scheme)
		if got != tt.want {
			t.Errorf("Supports(%q) = %v, want %v", tt.scheme, got, tt.want)
		}
	}
}

func TestShockConfig_Defaults(t *testing.T) {
	stager := NewShockStager(ShockConfig{})

	if stager.config.Timeout == 0 {
		t.Error("Timeout should have default value")
	}

	if stager.config.MaxRetries == 0 {
		t.Error("MaxRetries should have default value")
	}
}

func TestShockStager_HostAllowed(t *testing.T) {
	tests := []struct {
		name    string
		cfg     ShockConfig
		host    string
		allowed bool
	}{
		{"listed host", ShockConfig{Hosts: []string{"shock.example.org"}}, "shock.example.org", true},
		{"case-insensitive", ShockConfig{Hosts: []string{"Shock.Example.org"}}, "SHOCK.example.ORG", true},
		{"default https port implied", ShockConfig{Hosts: []string{"shock.example.org"}}, "shock.example.org:443", true},
		{"default port in entry", ShockConfig{Hosts: []string{"shock.example.org:443"}}, "shock.example.org", true},
		{"other port", ShockConfig{Hosts: []string{"shock.example.org"}}, "shock.example.org:8443", false},
		{"http default port", ShockConfig{Hosts: []string{"127.0.0.1"}, UseHTTP: true}, "127.0.0.1:80", true},
		{"other host", ShockConfig{Hosts: []string{"shock.example.org"}}, "evil.example.org", false},
		{"suffix is not a match", ShockConfig{Hosts: []string{"example.org"}}, "shock.example.org", false},
		{"no list: default host only", ShockConfig{DefaultHost: "d.example.org"}, "d.example.org", true},
		{"no list: other host", ShockConfig{DefaultHost: "d.example.org"}, "e.example.org", false},
		{"nothing configured (lookalike)", ShockConfig{}, "shock.examplе.org", false},
		{"non-ASCII host (bytes)", ShockConfig{Hosts: []string{"shock.example.org"}}, "shock.exampl" + string([]byte{0xd0, 0xb5}) + ".org", false},
		{"nothing configured (lookalike 2)", ShockConfig{}, "shock.examplе.org", false},
		{"escaped host", ShockConfig{Hosts: []string{"shock.example.org"}}, "shock%2eexample.org", false},
		{"nothing configured", ShockConfig{}, "shock.example.org", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NewShockStager(tt.cfg).HostAllowed(tt.host); got != tt.allowed {
				t.Errorf("HostAllowed(%q) = %v, want %v", tt.host, got, tt.allowed)
			}
		})
	}
}

// fakeShock is a minimal Shock v3 server: POST /node creates a node, PUT
// /node/{id} stores the "upload" field, GET /node/{id}?download returns it,
// GET /node/{id} its JSON, DELETE /node/{id} deletes it.
type fakeShock struct {
	mu sync.Mutex

	requests   int
	auth       []string
	posts      int
	puts       []string // node id per PUT
	deletes    []string
	attrs      map[string]any
	expiration string
	hasExpForm bool
	content    []byte
	putLength  int64
	putChunked bool

	putFailures   int // the first putFailures PUTs answer putFailStatus
	putFailStatus int
	storeThenFail int               // the first storeThenFail PUTs store the file, then answer 502 (reply lost)
	rejectReput   bool              // a PUT to a node that holds a file answers 400
	reportSize    int64             // >0: size reported instead of the real one
	reportSums    map[string]string // non-nil: checksums reported instead of the real ones
	nextIDs       []string
}

func newFakeShock(t *testing.T) (*fakeShock, *httptest.Server, string) {
	t.Helper()
	f := &fakeShock{nextIDs: []string{testNodeID, testNodeID2}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv, strings.TrimPrefix(srv.URL, "http://")
}

func writeNode(w http.ResponseWriter, node *ShockNode) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "data": node, "error": nil})
}

func (f *fakeShock) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	f.auth = append(f.auth, r.Header.Get("Authorization"))

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/node":
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.posts++
		f.attrs = nil
		_ = json.Unmarshal([]byte(r.FormValue("attributes_str")), &f.attrs)
		_, f.hasExpForm = r.MultipartForm.Value["expiration"]
		f.expiration = r.FormValue("expiration")
		id := f.nextIDs[0]
		if len(f.nextIDs) > 1 {
			f.nextIDs = f.nextIDs[1:]
		}
		writeNode(w, &ShockNode{ID: id})
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/node/"):
		id := strings.TrimPrefix(r.URL.Path, "/node/")
		f.puts = append(f.puts, id)
		f.putLength = r.ContentLength
		f.putChunked = len(r.TransferEncoding) > 0
		if f.rejectReput && f.content != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			http.Error(w, `{"status":400,"error":["file already set"]}`, http.StatusBadRequest)
			return
		}
		if f.putFailures > 0 {
			f.putFailures--
			_, _ = io.Copy(io.Discard, r.Body)
			http.Error(w, `{"status":500,"error":["boom"]}`, f.putFailStatus)
			return
		}
		data, err := readUploadField(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.content = data
		if f.storeThenFail > 0 {
			f.storeThenFail--
			http.Error(w, "reply lost", http.StatusBadGateway)
			return
		}
		f.writeStored(w, id, data)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/node/"):
		f.deletes = append(f.deletes, strings.TrimPrefix(r.URL.Path, "/node/"))
		writeNode(w, &ShockNode{})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/node/"):
		if _, ok := r.URL.Query()["download"]; ok {
			_, _ = w.Write(f.content)
			return
		}
		if f.content != nil {
			// The node holding the file: its size and checksums.
			f.writeStored(w, strings.TrimPrefix(r.URL.Path, "/node/"), f.content)
			return
		}
		writeNode(w, &ShockNode{ID: strings.TrimPrefix(r.URL.Path, "/node/"), File: ShockFile{Name: "data.txt", Size: 1024}})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeShock) writeStored(w http.ResponseWriter, id string, data []byte) {
	sha := sha256.Sum256(data)
	sum := md5.Sum(data)
	node := &ShockNode{ID: id, File: ShockFile{Name: "f", Size: int64(len(data)), Checksum: map[string]string{
		"sha256": hex.EncodeToString(sha[:]), "md5": hex.EncodeToString(sum[:]),
	}}}
	if f.reportSize > 0 {
		node.File.Size = f.reportSize
	}
	if f.reportSums != nil {
		node.File.Checksum = f.reportSums
	}
	writeNode(w, node)
}

// readUploadField returns the content of the multipart field "upload".
func readUploadField(r *http.Request) ([]byte, error) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return nil, err
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	for {
		part, err := mr.NextPart()
		if err != nil {
			return nil, fmt.Errorf("no upload field: %w", err)
		}
		if part.FormName() == "upload" {
			return io.ReadAll(part)
		}
	}
}

func shortRetryDelay(t *testing.T) {
	t.Helper()
	old := shockRetryDelay
	shockRetryDelay = time.Millisecond
	t.Cleanup(func() { shockRetryDelay = old })
}

func writeTestFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestShockStager_StageIn(t *testing.T) {
	f, _, host := newFakeShock(t)
	f.content = []byte("shock file content")
	stager := NewShockStager(ShockConfig{Hosts: []string{host}, DefaultHost: host, UseHTTP: true}).WithToken("task-token")

	dest := filepath.Join(t.TempDir(), "sub", "downloaded.txt")
	if err := stager.StageIn(context.Background(), "shock://"+host+"/node/"+testNodeID, dest, StageOptions{}); err != nil {
		t.Fatalf("StageIn: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != "shock file content" {
		t.Fatalf("content = %q (%v)", got, err)
	}
	if f.auth[0] != "OAuth task-token" {
		t.Errorf("Authorization = %q, want the task's token", f.auth[0])
	}
}

// A location naming a host that is not allowed fails before any request,
// with and without a credential; the credential goes to allowed hosts only.
func TestShockStager_HostAllowList_StageIn(t *testing.T) {
	allowedSrv, _, allowedHost := newFakeShock(t)
	allowedSrv.content = []byte("x")
	other, _, otherHost := newFakeShock(t)

	for _, token := range []string{"", "task-token"} {
		t.Run("token="+token, func(t *testing.T) {
			stager := NewShockStager(ShockConfig{Hosts: []string{allowedHost}, DefaultHost: allowedHost, UseHTTP: true}).WithToken(token)
			dest := filepath.Join(t.TempDir(), "f")
			err := stager.StageIn(context.Background(), "shock://"+otherHost+"/node/"+testNodeID, dest, StageOptions{})
			var he *ShockHostError
			if !errors.As(err, &he) || he.Host != otherHost {
				t.Fatalf("err = %v, want a ShockHostError for %s", err, otherHost)
			}
			if !strings.Contains(err.Error(), "--shock-host") {
				t.Errorf("error does not name the flag: %v", err)
			}
			if other.requests != 0 {
				t.Errorf("the other host got %d requests, want 0", other.requests)
			}
			if err := stager.StageIn(context.Background(), "shock://"+testNodeID, dest, StageOptions{}); err != nil {
				t.Fatalf("StageIn from the default host: %v", err)
			}
		})
	}
	// Two requests per StageIn: the node (its size), then the download.
	want := []string{"", "", "OAuth task-token", "OAuth task-token"}
	if strings.Join(allowedSrv.auth, "|") != strings.Join(want, "|") || len(allowedSrv.auth) != len(want) {
		t.Errorf("allowed host saw Authorization %q, want %q", allowedSrv.auth, want)
	}
	if other.requests != 0 {
		t.Errorf("the other host got %d requests", other.requests)
	}
}

// GetNode, DeleteNode, SetACL and StageOut to a host that is not allowed are
// refused before any request.
func TestShockStager_HostAllowList_AllOperations(t *testing.T) {
	other, _, otherHost := newFakeShock(t)
	_, _, allowedHost := newFakeShock(t)
	stager := NewShockStager(ShockConfig{Hosts: []string{allowedHost}, UseHTTP: true}).WithToken("task-token")
	ctx := context.Background()
	src := writeTestFile(t, "a.txt", []byte("a"))

	ops := map[string]func() error{
		"GetNode":    func() error { _, err := stager.GetNode(ctx, otherHost, testNodeID, StageOptions{}); return err },
		"DeleteNode": func() error { return stager.DeleteNode(ctx, otherHost, testNodeID, StageOptions{}) },
		"SetACL": func() error {
			return stager.SetACL(ctx, otherHost, testNodeID, ShockACL{Read: []string{"bob"}}, StageOptions{})
		},
		"StageOut": func() error {
			_, err := stager.StageOut(ctx, src, "task_1", StageOptions{Metadata: map[string]string{"destination": "shock://" + otherHost}})
			return err
		},
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			var he *ShockHostError
			if err := op(); !errors.As(err, &he) {
				t.Fatalf("err = %v, want a ShockHostError", err)
			}
		})
	}
	if other.requests != 0 {
		t.Errorf("the other host got %d requests, want 0", other.requests)
	}
}

// A redirect to another host is not followed, even to another allowed host.
func TestShockStager_NoCrossHostRedirect(t *testing.T) {
	target, _, targetHost := newFakeShock(t)
	target.content = []byte("x")
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+targetHost+r.URL.RequestURI(), http.StatusFound)
	}))
	defer redirector.Close()
	redirHost := strings.TrimPrefix(redirector.URL, "http://")

	shortRetryDelay(t)
	stager := NewShockStager(ShockConfig{Hosts: []string{redirHost, targetHost}, UseHTTP: true}).WithToken("task-token")
	err := stager.StageIn(context.Background(), "shock://"+redirHost+"/node/"+testNodeID, filepath.Join(t.TempDir(), "f"), StageOptions{})
	if !errors.Is(err, errShockRedirect) {
		t.Fatalf("err = %v, want a refused redirect", err)
	}
	if strings.Contains(err.Error(), "?download") {
		t.Errorf("error carries the URL's query: %v", err)
	}
	if target.requests != 0 {
		t.Errorf("redirect target got %d requests, want 0", target.requests)
	}
}

func TestShockStager_StageOut_CreateThenPut(t *testing.T) {
	f, _, host := newFakeShock(t)
	stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true}).WithToken("task-token")
	content := []byte("test content")
	src := writeTestFile(t, "out.txt", content)

	loc, err := stager.StageOut(context.Background(), src, "task_1", StageOptions{
		RelPath: "dir/out.txt",
		Metadata: map[string]string{
			"destination":      "shock://" + host + "/sub",
			"submission_id":    "sub_1",
			"step_id":          "s1",
			"gowe_role":        "intermediate",
			ShockExpirationKey: "30D",
		},
	})
	if err != nil {
		t.Fatalf("StageOut: %v", err)
	}
	if want := "shock://" + host + "/node/" + testNodeID; loc != want {
		t.Errorf("location = %q, want %q", loc, want)
	}
	if f.posts != 1 || len(f.puts) != 1 || f.puts[0] != testNodeID {
		t.Errorf("posts = %d, puts = %v; want 1 POST then 1 PUT to the new node", f.posts, f.puts)
	}
	if !bytes.Equal(f.content, content) {
		t.Errorf("stored %q, want %q", f.content, content)
	}
	if f.putChunked || f.putLength <= int64(len(content)) {
		t.Errorf("PUT Content-Length = %d, chunked = %v; want a known length", f.putLength, f.putChunked)
	}
	wantAttrs := map[string]any{"task_id": "task_1", "submission_id": "sub_1", "step_id": "s1", "relpath": "dir/out.txt", "gowe_role": "intermediate"}
	if len(f.attrs) != len(wantAttrs) {
		t.Errorf("attributes = %v, want %v", f.attrs, wantAttrs)
	}
	for k, v := range wantAttrs {
		if f.attrs[k] != v {
			t.Errorf("attribute %s = %v, want %v", k, f.attrs[k], v)
		}
	}
	if f.expiration != "30D" {
		t.Errorf("expiration = %q, want 30D", f.expiration)
	}
	for i, a := range f.auth {
		if a != "OAuth task-token" {
			t.Errorf("request %d Authorization = %q", i, a)
		}
	}
	if len(f.deletes) != 0 {
		t.Errorf("deleted %v after a good upload", f.deletes)
	}

	t.Run("no expiration: field not sent", func(t *testing.T) {
		if _, err := stager.StageOut(context.Background(), src, "task_1", StageOptions{Metadata: map[string]string{"destination": "shock://" + host}}); err != nil {
			t.Fatal(err)
		}
		if f.hasExpForm {
			t.Error("expiration field sent for a final output")
		}
	})
	t.Run("invalid expiration refused before any request", func(t *testing.T) {
		before := f.requests
		_, err := stager.StageOut(context.Background(), src, "task_1", StageOptions{Metadata: map[string]string{"destination": "shock://" + host, ShockExpirationKey: "30 days"}})
		if err == nil || f.requests != before {
			t.Errorf("err = %v, requests %d -> %d", err, before, f.requests)
		}
	})
}

// gatedReader hands out the first open bytes freely, then waits until the
// server has received part of the body: a client that read the whole file
// before sending would fail here.
type gatedReader struct {
	data []byte
	off  int
	open int
	gate <-chan struct{}
}

func (g *gatedReader) Read(p []byte) (int, error) {
	if g.off >= len(g.data) {
		return 0, io.EOF
	}
	if g.off >= g.open {
		select {
		case <-g.gate:
		case <-time.After(5 * time.Second):
			return 0, errors.New("file read past the first chunk before the server received anything: the upload is buffered")
		}
	}
	end := len(g.data)
	if g.off < g.open && end > g.open {
		end = g.open
	}
	n := copy(p, g.data[g.off:end])
	g.off += n
	return n, nil
}

func (g *gatedReader) Close() error { return nil }

func TestShockStager_StageOut_Streams(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // 1 MiB
	src := writeTestFile(t, "big.bin", content)
	gate := make(chan struct{})
	reads := 0
	old := shockOpenFile
	shockOpenFile = func(string) (io.ReadCloser, error) {
		reads++
		return &gatedReader{data: content, open: 64 << 10, gate: gate}, nil
	}
	t.Cleanup(func() { shockOpenFile = old })

	var stored []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			writeNode(w, &ShockNode{ID: testNodeID})
		case http.MethodPut:
			first := make([]byte, 1024)
			if _, err := io.ReadFull(r.Body, first); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			close(gate)
			r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(first), r.Body))
			data, err := readUploadField(r)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			stored = data
			sha := sha256.Sum256(data)
			writeNode(w, &ShockNode{ID: testNodeID, File: ShockFile{Size: int64(len(data)), Checksum: map[string]string{"sha256": hex.EncodeToString(sha[:])}}})
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true, MaxRetries: 1}).WithToken("task-token")
	if _, err := stager.StageOut(context.Background(), src, "task_1", StageOptions{Metadata: map[string]string{"destination": "shock://" + host}}); err != nil {
		t.Fatalf("StageOut: %v", err)
	}
	if !bytes.Equal(stored, content) {
		t.Errorf("stored %d bytes, want %d", len(stored), len(content))
	}
	if reads != 1 {
		t.Errorf("file opened %d times, want 1", reads)
	}
}

func TestShockStager_StageOut_RetryReusesNode(t *testing.T) {
	shortRetryDelay(t)
	f, _, host := newFakeShock(t)
	f.putFailures, f.putFailStatus = 1, http.StatusInternalServerError
	stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true}).WithToken("task-token")
	src := writeTestFile(t, "a.txt", []byte("retry me"))

	loc, err := stager.StageOut(context.Background(), src, "task_1", StageOptions{Metadata: map[string]string{"destination": "shock://" + host}})
	if err != nil {
		t.Fatalf("StageOut: %v", err)
	}
	if f.posts != 1 {
		t.Errorf("posts = %d, want 1 (the retry reuses the node)", f.posts)
	}
	if len(f.puts) != 2 || f.puts[0] != testNodeID || f.puts[1] != testNodeID {
		t.Errorf("puts = %v, want two PUTs to %s", f.puts, testNodeID)
	}
	if string(f.content) != "retry me" || !strings.HasSuffix(loc, testNodeID) {
		t.Errorf("stored %q at %s", f.content, loc)
	}
	if len(f.deletes) != 0 {
		t.Errorf("deleted %v", f.deletes)
	}
}

func TestShockStager_StageOut_FailureDeletesNode(t *testing.T) {
	shortRetryDelay(t)
	tests := []struct {
		name     string
		status   int
		wantPuts int
	}{
		{"4xx not retried", http.StatusBadRequest, 1},
		{"401 not retried", http.StatusUnauthorized, 1},
		{"5xx retried, then given up", http.StatusBadGateway, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, _, host := newFakeShock(t)
			f.putFailures, f.putFailStatus = 100, tt.status
			stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true}).WithToken("task-token")
			src := writeTestFile(t, "a.txt", []byte("x"))
			if _, err := stager.StageOut(context.Background(), src, "task_1", StageOptions{Metadata: map[string]string{"destination": "shock://" + host}}); err == nil {
				t.Fatal("StageOut succeeded")
			}
			if len(f.puts) != tt.wantPuts {
				t.Errorf("puts = %d, want %d", len(f.puts), tt.wantPuts)
			}
			if len(f.deletes) != 1 || f.deletes[0] != testNodeID {
				t.Errorf("deletes = %v, want [%s]", f.deletes, testNodeID)
			}
		})
	}
}

func TestShockStager_StageOut_VerifiesStoredFile(t *testing.T) {
	tests := []struct {
		name  string
		size  int64
		sums  map[string]string
		valid bool
	}{
		{name: "size mismatch", size: 999},
		{name: "sha256 mismatch", sums: map[string]string{"sha256": strings.Repeat("0", 64), "md5": "irrelevant"}},
		{name: "md5 mismatch without sha256", sums: map[string]string{"md5": strings.Repeat("0", 32)}},
		{name: "no checksum: size only", sums: map[string]string{}, valid: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, _, host := newFakeShock(t)
			f.reportSize, f.reportSums = tt.size, tt.sums
			stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true}).WithToken("task-token")
			src := writeTestFile(t, "a.txt", []byte("hello"))
			_, err := stager.StageOut(context.Background(), src, "task_1", StageOptions{Metadata: map[string]string{"destination": "shock://" + host}})
			if tt.valid {
				if err != nil || len(f.deletes) != 0 {
					t.Errorf("err = %v, deletes = %v", err, f.deletes)
				}
				return
			}
			if !errors.Is(err, errShockMismatch) {
				t.Fatalf("err = %v, want a mismatch", err)
			}
			if len(f.puts) != 1 {
				t.Errorf("puts = %d, want 1 (a mismatch is not retried)", len(f.puts))
			}
			if len(f.deletes) != 1 {
				t.Errorf("deletes = %v, want the node deleted", f.deletes)
			}
		})
	}
}

func TestShockStager_StatusHandling(t *testing.T) {
	shortRetryDelay(t)
	tests := []struct {
		name         string
		statuses     []int
		retryAfter   string
		wantRequests int
		wantErr      bool
	}{
		{name: "401 not retried", statuses: []int{401}, wantRequests: 1, wantErr: true},
		{name: "404 not retried", statuses: []int{404}, wantRequests: 1, wantErr: true},
		{name: "503 with Retry-After retried", statuses: []int{503, 200}, retryAfter: "1", wantRequests: 2},
		{name: "500 retried", statuses: []int{500, 200}, wantRequests: 2},
		{name: "429 retried", statuses: []int{429, 200}, wantRequests: 2},
		{name: "408 retried", statuses: []int{408, 200}, wantRequests: 2},
		{name: "always 502: gives up", statuses: []int{502, 502, 502, 502}, wantRequests: 3, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			n := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, ok := r.URL.Query()["download"]; !ok {
					// The node read before the download (not counted).
					writeNode(w, &ShockNode{ID: testNodeID, File: ShockFile{Size: 4}})
					return
				}
				mu.Lock()
				status := tt.statuses[n]
				n++
				mu.Unlock()
				if status != 200 {
					if tt.retryAfter != "" {
						w.Header().Set("Retry-After", tt.retryAfter)
					}
					http.Error(w, "no", status)
					return
				}
				_, _ = w.Write([]byte("data"))
			}))
			defer srv.Close()
			host := strings.TrimPrefix(srv.URL, "http://")
			stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true})
			start := time.Now()
			err := stager.StageIn(context.Background(), "shock://"+host+"/node/"+testNodeID, filepath.Join(t.TempDir(), "f"), StageOptions{})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if n != tt.wantRequests {
				t.Errorf("requests = %d, want %d", n, tt.wantRequests)
			}
			if tt.retryAfter == "1" && time.Since(start) < time.Second {
				t.Errorf("Retry-After not honoured: retried after %s", time.Since(start))
			}
		})
	}
}

// A download that stops making progress fails after the stall timeout
// (there is no total transfer timeout).
func TestShockStager_StallWatchdog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.URL.Query()["download"]; !ok {
			writeNode(w, &ShockNode{ID: testNodeID, File: ShockFile{Size: 100}})
			return
		}
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true, Timeout: 200 * time.Millisecond, MaxRetries: 1})
	start := time.Now()
	err := stager.StageIn(context.Background(), "shock://"+host+"/node/"+testNodeID, filepath.Join(t.TempDir(), "f"), StageOptions{})
	if !errors.Is(err, errShockStalled) {
		t.Fatalf("err = %v, want a stall", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("stall detected after %s", time.Since(start))
	}
}

func TestShockStager_Auth(t *testing.T) {
	tests := []struct {
		name        string
		configToken string
		taskToken   string
		want        string
	}{
		{"task token", "", "task-token", "OAuth task-token"},
		{"task token wins over config token", "config-token", "task-token", "OAuth task-token"},
		{"config token (upload proxy)", "config-token", "", "OAuth config-token"},
		{"anonymous", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, _, host := newFakeShock(t)
			f.content = []byte("ok")
			stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true, Token: tt.configToken})
			if tt.taskToken != "" {
				stager = stager.WithToken(tt.taskToken)
			}
			if err := stager.StageIn(context.Background(), "shock://"+host+"/node/"+testNodeID, filepath.Join(t.TempDir(), "f"), StageOptions{}); err != nil {
				t.Fatal(err)
			}
			if f.auth[0] != tt.want {
				t.Errorf("Authorization = %q, want %q", f.auth[0], tt.want)
			}
		})
	}
}

func TestShockStager_GetNode(t *testing.T) {
	_, _, host := newFakeShock(t)
	stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true})

	node, err := stager.GetNode(context.Background(), host, testNodeID, StageOptions{})
	if err != nil {
		t.Fatalf("GetNode failed: %v", err)
	}
	if node.ID != testNodeID || node.File.Name != "data.txt" || node.File.Size != 1024 {
		t.Errorf("node = %+v", node)
	}
	if _, err := stager.GetNode(context.Background(), host, "../acl", StageOptions{}); err == nil {
		t.Error("GetNode accepted a node id that is not a UUID")
	}
}

func TestShockStager_DeleteNode(t *testing.T) {
	f, _, host := newFakeShock(t)
	stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true})

	if err := stager.DeleteNode(context.Background(), host, testNodeID, StageOptions{}); err != nil {
		t.Fatalf("DeleteNode failed: %v", err)
	}
	if len(f.deletes) != 1 || f.deletes[0] != testNodeID {
		t.Errorf("deleted = %v, want [%s]", f.deletes, testNodeID)
	}
	if err := stager.DeleteNode(context.Background(), host, "delete-me", StageOptions{}); err == nil {
		t.Error("DeleteNode accepted a node id that is not a UUID")
	}
}

// --insecure: no credential is sent over https with TLS verification off
// (the request is refused before anything is sent); anonymous reads work.
func TestShockStager_InsecureNeverSendsCredential(t *testing.T) {
	var mu sync.Mutex
	var auth []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = append(auth, r.Header.Get("Authorization"))
		mu.Unlock()
		if _, ok := r.URL.Query()["download"]; ok {
			_, _ = w.Write([]byte("ok"))
			return
		}
		writeNode(w, &ShockNode{ID: testNodeID, File: ShockFile{Size: 2}})
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	base := NewShockStager(ShockConfig{Hosts: []string{host}, TLSConfig: &tls.Config{InsecureSkipVerify: true}}) //nolint:gosec // the point of the test
	withToken := base.WithToken("task-token")
	ctx := context.Background()
	loc := "shock://" + host + "/node/" + testNodeID

	if err := withToken.StageIn(ctx, loc, filepath.Join(t.TempDir(), "f"), StageOptions{}); !errors.Is(err, errShockInsecure) {
		t.Fatalf("StageIn with a token: err = %v, want the --insecure refusal", err)
	}
	src := writeTestFile(t, "a.txt", []byte("a"))
	if _, err := withToken.StageOut(ctx, src, "task_1", StageOptions{Metadata: map[string]string{"destination": "shock://" + host}}); !errors.Is(err, errShockInsecure) {
		t.Fatalf("StageOut with a token: err = %v, want the --insecure refusal", err)
	}
	mu.Lock()
	n := len(auth)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("the server got %d requests, want none", n)
	}

	if err := base.StageIn(ctx, loc, filepath.Join(t.TempDir(), "f"), StageOptions{}); err != nil {
		t.Fatalf("anonymous StageIn: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for i, a := range auth {
		if a != "" {
			t.Errorf("request %d carried Authorization %q", i, a)
		}
	}
}

// An upload without a credential is refused before any request.
func TestShockStager_StageOut_RefusesWithoutToken(t *testing.T) {
	f, _, host := newFakeShock(t)
	stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true})
	src := writeTestFile(t, "a.txt", []byte("a"))
	_, err := stager.StageOut(context.Background(), src, "task_1", StageOptions{Metadata: map[string]string{"destination": "shock://" + host}})
	if !errors.Is(err, errShockNoToken) {
		t.Fatalf("err = %v, want the no-credential refusal", err)
	}
	if f.requests != 0 {
		t.Errorf("requests = %d, want 0", f.requests)
	}
}

// A download is bounded by the node's reported size: more bytes stop it
// (not retried), fewer fail it; nothing is left behind either way.
func TestShockStager_StageIn_NodeSizeBound(t *testing.T) {
	tests := []struct {
		name     string
		nodeSize int64
		wantErr  string
	}{
		{"more bytes than the node's size", 3, "more bytes than the node's size"},
		{"fewer bytes than the node's size", 20, "truncated"},
		{"exactly the node's size", 10, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			downloads := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, ok := r.URL.Query()["download"]; !ok {
					writeNode(w, &ShockNode{ID: testNodeID, File: ShockFile{Size: tt.nodeSize}})
					return
				}
				mu.Lock()
				downloads++
				mu.Unlock()
				_, _ = w.Write([]byte("0123456789"))
			}))
			defer srv.Close()
			host := strings.TrimPrefix(srv.URL, "http://")
			stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true, MaxRetries: 1})
			dir := t.TempDir()
			dest := filepath.Join(dir, "f")
			err := stager.StageIn(context.Background(), "shock://"+host+"/node/"+testNodeID, dest, StageOptions{})
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if got, _ := os.ReadFile(dest); string(got) != "0123456789" {
					t.Errorf("content = %q", got)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("left behind: %v", entries)
			}
			mu.Lock()
			defer mu.Unlock()
			if downloads != 1 {
				t.Errorf("downloads = %d, want 1", downloads)
			}
		})
	}
}

// A node whose attributes exceed 1 MiB does not fail the read before a
// download; an error reply is still read only up to shockMaxReply.
func TestShockStager_StageIn_LargeNodeAttributes(t *testing.T) {
	big := strings.Repeat("a", 2<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch _, ok := r.URL.Query()["download"]; {
		case ok:
			_, _ = w.Write([]byte("data"))
		case r.URL.Path == "/node/"+testNodeID2:
			http.Error(w, big, http.StatusNotFound)
		default:
			writeNode(w, &ShockNode{ID: testNodeID, File: ShockFile{Size: 4}, Attributes: map[string]any{"blob": big}})
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true, MaxRetries: 1})

	dest := filepath.Join(t.TempDir(), "f")
	if err := stager.StageIn(context.Background(), "shock://"+host+"/node/"+testNodeID, dest, StageOptions{}); err != nil {
		t.Fatalf("StageIn: %v", err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "data" {
		t.Errorf("content = %q", got)
	}

	status, data, _, err := stager.roundTripMax(context.Background(), http.MethodGet, stager.nodeURL(host, testNodeID2, ""), nil, 0, "", StageOptions{}, shockMaxNodeReply)
	if err != nil || status != http.StatusNotFound {
		t.Fatalf("status = %d, err = %v", status, err)
	}
	if len(data) != shockMaxReply {
		t.Errorf("error reply read = %d bytes, want %d (capped)", len(data), shockMaxReply)
	}
}

// The client speaks HTTP/1.1 only (an empty, non-nil TLSNextProto), with
// and without a custom TLS config, also to a server offering HTTP/2.
func TestShockStager_HTTP1Only(t *testing.T) {
	for i, cfg := range []*tls.Config{nil, {MinVersion: tls.VersionTLS12}} {
		tr := NewShockStager(ShockConfig{TLSConfig: cfg}).client.Transport.(*shockHostCheck).next.(*http.Transport)
		if tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
			t.Errorf("config %d (custom TLS: %v): TLSNextProto = %v, want an empty non-nil map", i, cfg != nil, tr.TLSNextProto)
		}
	}

	var mu sync.Mutex
	var protos []int
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		protos = append(protos, r.ProtoMajor)
		mu.Unlock()
		if _, ok := r.URL.Query()["download"]; ok {
			_, _ = w.Write([]byte("ok"))
			return
		}
		writeNode(w, &ShockNode{ID: testNodeID, File: ShockFile{Size: 2}})
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	tlsCfg := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	stager := NewShockStager(ShockConfig{Hosts: []string{host}, TLSConfig: tlsCfg})
	if err := stager.StageIn(context.Background(), "shock://"+host+"/node/"+testNodeID, filepath.Join(t.TempDir(), "f"), StageOptions{}); err != nil {
		t.Fatalf("StageIn: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for i, p := range protos {
		if p != 1 {
			t.Errorf("request %d used HTTP/%d, want HTTP/1.1", i, p)
		}
	}
}

// A link at the destination is replaced, never written through; the
// temporary file is a fresh, exclusive file in the destination's directory.
func TestShockStager_StageIn_DestinationLinkNotFollowed(t *testing.T) {
	f, _, host := newFakeShock(t)
	f.content = []byte("node data")
	victim := writeTestFile(t, "victim", []byte("keep"))
	dir := t.TempDir()
	dest := filepath.Join(dir, "f")
	if err := os.Symlink(victim, dest); err != nil {
		t.Fatal(err)
	}
	stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true})
	if err := stager.StageIn(context.Background(), "shock://"+host+"/node/"+testNodeID, dest, StageOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "keep" {
		t.Errorf("the link target was written: %q", got)
	}
	fi, err := os.Lstat(dest)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("destination = %v (%v), want a regular file", fi, err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "node data" {
		t.Errorf("content = %q", got)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("entries = %v, want the file only (no temporary file left)", entries)
	}
}

func TestCreateShockTemp(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "out.bin")
	f1, p1, err := createShockTemp(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer f1.Close()
	f2, p2, err := createShockTemp(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	if p1 == p2 {
		t.Errorf("two temporary files share the name %s", p1)
	}
	for _, p := range []string{p1, p2} {
		if filepath.Dir(p) != dir || !strings.HasPrefix(filepath.Base(p), ".out.bin.") {
			t.Errorf("temporary file %s, want .out.bin.* in %s", p, dir)
		}
	}
}

// earlyReplyTransport answers PUTs with replies[i] for the i-th PUT. A
// non-2xx answer is returned before the body is read; the body is read and
// closed only afterwards, as a transport that got the answer before it sent
// the whole body does.
type earlyReplyTransport struct {
	mu      sync.Mutex
	replies []int
	puts    int
	size    int64
	wg      sync.WaitGroup
}

func (e *earlyReplyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	reply := func(status int, body string) *http.Response {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: req}
	}
	switch req.Method {
	case http.MethodPost:
		_, _ = io.Copy(io.Discard, req.Body)
		req.Body.Close()
		return reply(http.StatusOK, fmt.Sprintf(`{"status":200,"data":{"id":%q}}`, testNodeID)), nil
	case http.MethodPut:
		e.mu.Lock()
		status := e.replies[e.puts]
		e.puts++
		e.mu.Unlock()
		if status >= 200 && status < 300 {
			_, _ = io.Copy(io.Discard, req.Body)
			req.Body.Close()
			return reply(status, fmt.Sprintf(`{"status":200,"data":{"id":%q,"file":{"size":%d}}}`, testNodeID, e.size)), nil
		}
		body := req.Body
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			time.Sleep(50 * time.Millisecond)
			_, _ = io.Copy(io.Discard, body)
			body.Close()
		}()
		return reply(status, fmt.Sprintf(`{"status":%d,"error":["no"]}`, status)), nil
	case http.MethodDelete:
		if req.Body != nil {
			req.Body.Close()
		}
		return reply(http.StatusOK, `{"status":200,"data":null}`), nil
	}
	return reply(http.StatusNotFound, "not found"), nil
}

// The PUT's status is evaluated first, and the body's byte count only after
// a 2xx and once the transport released the body: an early 503 is retried,
// an early 401 is reported as such (not as a changed file).
func TestShockStager_StageOut_EarlyReply(t *testing.T) {
	shortRetryDelay(t)
	content := bytes.Repeat([]byte("abcdefgh"), 8<<10) // 64 KiB
	tests := []struct {
		name     string
		replies  []int
		wantErr  string // "" = uploaded
		wantPuts int
	}{
		{"503 then 201: retried", []int{503, 201}, "", 2},
		{"401: reported", []int{401}, "401", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const host = "shock.test"
			tr := &earlyReplyTransport{replies: tt.replies, size: int64(len(content))}
			stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true}).WithToken("task-token")
			stager.client.Transport.(*shockHostCheck).next = tr
			src := writeTestFile(t, "big.bin", content)
			loc, err := stager.StageOut(context.Background(), src, "task_1", StageOptions{Metadata: map[string]string{"destination": "shock://" + host}})
			tr.wg.Wait()
			if tt.wantErr == "" {
				if err != nil || !strings.HasSuffix(loc, testNodeID) {
					t.Fatalf("StageOut = %q, %v", loc, err)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to name %s", err, tt.wantErr)
				}
				if strings.Contains(err.Error(), "file changed") {
					t.Errorf("err = %v: a refused upload reported as a changed file", err)
				}
			}
			if tr.puts != tt.wantPuts {
				t.Errorf("PUTs = %d, want %d", tr.puts, tt.wantPuts)
			}
		})
	}
}

// A retry refused with a 4xx after a lost reply: the node is checked, and a
// node holding the file (size and checksum) is the upload.
func TestShockStager_StageOut_LostReplyThen4xx(t *testing.T) {
	shortRetryDelay(t)
	tests := []struct {
		name    string
		sums    map[string]string // reported by the node (nil = the real ones)
		wantErr bool
	}{
		{"stored file matches: uploaded", nil, false},
		{"stored file differs: failed", map[string]string{"sha256": strings.Repeat("0", 64)}, true},
		{"no checksum: not verified, failed", map[string]string{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, _, host := newFakeShock(t)
			f.storeThenFail, f.rejectReput, f.reportSums = 1, true, tt.sums
			stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true}).WithToken("task-token")
			src := writeTestFile(t, "a.txt", []byte("lost reply"))
			loc, err := stager.StageOut(context.Background(), src, "task_1", StageOptions{Metadata: map[string]string{"destination": "shock://" + host}})
			if len(f.puts) != 2 {
				t.Errorf("puts = %v, want 2", f.puts)
			}
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "400") {
					t.Fatalf("err = %v, want the 400", err)
				}
				if len(f.deletes) != 1 {
					t.Errorf("deletes = %v, want the node deleted", f.deletes)
				}
				return
			}
			if err != nil || !strings.HasSuffix(loc, testNodeID) {
				t.Fatalf("StageOut = %q, %v", loc, err)
			}
			if len(f.deletes) != 0 {
				t.Errorf("deleted %v after a verified upload", f.deletes)
			}
		})
	}
}

// An upload whose PUT gets no answer fails after the stall timeout, and the
// node is deleted.
func TestShockStager_UploadStallWatchdog(t *testing.T) {
	var mu sync.Mutex
	deletes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			writeNode(w, &ShockNode{ID: testNodeID})
		case http.MethodPut:
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		case http.MethodDelete:
			mu.Lock()
			deletes++
			mu.Unlock()
			writeNode(w, &ShockNode{})
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	stager := NewShockStager(ShockConfig{Hosts: []string{host}, UseHTTP: true, Timeout: 200 * time.Millisecond, MaxRetries: 1}).WithToken("task-token")
	src := writeTestFile(t, "a.bin", bytes.Repeat([]byte("x"), 64<<10))
	start := time.Now()
	_, err := stager.StageOut(context.Background(), src, "task_1", StageOptions{Metadata: map[string]string{"destination": "shock://" + host}})
	if !errors.Is(err, errShockStalled) {
		t.Fatalf("err = %v, want a stall", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("stall detected after %s", time.Since(start))
	}
	mu.Lock()
	defer mu.Unlock()
	if deletes != 1 {
		t.Errorf("deletes = %d, want 1", deletes)
	}
}
