package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/me/gowe/internal/execution"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// The storage credential (StagerOverrides.StorageCredential, a service
// identity's own Shock secret) is for Shock staging only.

const storageTestCred = "shocksvc_worker-test-SECRET-42"

// recordingServer records the Authorization header and body of every
// request and answers status with body.
type recordingServer struct {
	mu       sync.Mutex
	auth     []string
	bodies   []string
	status   int
	response string
}

func newRecordingServer(t *testing.T, status int, response string) (*recordingServer, *httptest.Server) {
	t.Helper()
	rs := &recordingServer{status: status, response: response}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rs.mu.Lock()
		rs.auth = append(rs.auth, r.Header.Get("Authorization"))
		rs.bodies = append(rs.bodies, string(b))
		rs.mu.Unlock()
		rw.WriteHeader(rs.status)
		_, _ = rw.Write([]byte(rs.response))
	}))
	t.Cleanup(srv.Close)
	return rs, srv
}

// saw reports whether any recorded header or body contains s, and how many
// requests there were.
func (rs *recordingServer) saw(s string) (bool, int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for i := range rs.auth {
		if strings.Contains(rs.auth[i], s) || strings.Contains(rs.bodies[i], s) {
			return true, len(rs.auth)
		}
	}
	return false, len(rs.auth)
}

// stagerWithOverrides gives the storage credential to the Shock handler
// (ahead of the task's token) and never to the http(s) or ws handlers.
func TestStagerWithOverrides_StorageCredentialShockOnly(t *testing.T) {
	tests := []struct {
		name      string
		overrides *model.StagerOverrides
		wantShock string // Authorization the Shock server must see
		wantHTTP  string // Authorization the http server must see
		wsToken   bool   // the ws handler has a token (the task's)
	}{
		{
			name:      "storage credential only",
			overrides: &model.StagerOverrides{StorageCredential: storageTestCred},
			wantShock: "OAuth " + storageTestCred,
			wantHTTP:  "",
		},
		{
			name: "storage credential and the task's token",
			overrides: &model.StagerOverrides{
				HTTPCredential:    &model.HTTPCredential{Type: "bearer", Token: testToken},
				StorageCredential: storageTestCred,
			},
			wantShock: "OAuth " + storageTestCred,
			wantHTTP:  "Bearer " + testToken,
			wsToken:   true,
		},
		{
			name:      "task's token only (unchanged)",
			overrides: &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}},
			wantShock: "OAuth " + testToken,
			wantHTTP:  "Bearer " + testToken,
			wsToken:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			lg := slog.New(slog.NewTextHandler(io.Discard, nil))
			fshock, shockHost := newWorkerFakeShock(t, "node data")
			httpRec, httpSrv := newRecordingServer(t, http.StatusOK, "file content")
			wsRec, wsSrv := newRecordingServer(t, http.StatusInternalServerError, `{"error":{"message":"no"}}`)
			httpHost := strings.TrimPrefix(httpSrv.URL, "http://")
			shock := staging.NewShockStager(staging.ShockConfig{DefaultHost: shockHost, Hosts: []string{shockHost}, UseHTTP: true})
			w := &Worker{
				stageOut: "local",
				logger:   lg,
				httpStager: execution.NewHTTPStager(execution.HTTPStagerConfig{
					MaxRetries:        1,
					StagingTokenHosts: []string{httpHost}, // the task's token may go there
					Logger:            lg,
				}, nil),
				wsStager: staging.NewWorkspaceStager(staging.WorkspaceConfig{WorkspaceURL: wsSrv.URL, MaxRetries: 1}, nil),
				shock:    shock,
				stager:   execution.NewCompositeStager(map[string]execution.Stager{"shock": shock}, nil),
			}
			overrides := *tt.overrides
			if overrides.StorageCredential != "" {
				overrides.StorageCredentialHost = shockHost
			}
			st := w.stagerWithOverrides(&overrides)

			// Shock.
			if err := st.StageIn(ctx, "shock://"+shockHost+"/node/"+shockInNode, filepath.Join(t.TempDir(), "in"), staging.StageOptions{}); err != nil {
				t.Fatalf("shock StageIn: %v", err)
			}
			for _, r := range fshock.seen() {
				if !strings.HasSuffix(r, " "+tt.wantShock) {
					t.Errorf("Shock request %q, want Authorization %q", r, tt.wantShock)
				}
			}

			// http(s): never the storage credential.
			if err := st.StageIn(ctx, httpSrv.URL+"/f", filepath.Join(t.TempDir(), "f"), staging.StageOptions{}); err != nil {
				t.Fatalf("http StageIn: %v", err)
			}
			if sawCred, n := httpRec.saw(storageTestCred); sawCred || n != 1 {
				t.Errorf("http server: storage credential seen %v, requests %d", sawCred, n)
			}
			httpRec.mu.Lock()
			gotHTTP := httpRec.auth[0]
			httpRec.mu.Unlock()
			if gotHTTP != tt.wantHTTP {
				t.Errorf("http Authorization = %q, want %q", gotHTTP, tt.wantHTTP)
			}

			// ws: never the storage credential; without the task's token
			// it has none at all and sends nothing.
			wsErr := st.StageIn(ctx, "ws:///svc@service.gowe/home/x.txt", filepath.Join(t.TempDir(), "ws"), staging.StageOptions{})
			if wsErr == nil {
				t.Fatal("ws StageIn against a failing server succeeded")
			}
			if strings.Contains(wsErr.Error(), storageTestCred) {
				t.Errorf("ws error contains the storage credential: %v", wsErr)
			}
			sawCred, n := wsRec.saw(storageTestCred)
			if sawCred {
				t.Error("the Workspace server received the storage credential")
			}
			if !tt.wsToken {
				if n != 0 || !strings.Contains(wsErr.Error(), "no authentication token") {
					t.Errorf("ws without the task's token: requests %d, err %v; want none and a missing-token error", n, wsErr)
				}
			} else if sawTok, _ := wsRec.saw(testToken); n > 0 && !sawTok {
				t.Error("the Workspace requests did not carry the task's token")
			}
		})
	}
}

// The storage credential stages a task only on its one host, which must be
// on --shock-host: a missing host, a host not listed, and a Shock
// destination or input on another (even allowed) host are refused before
// anything runs.
func TestShockRefusal_StorageCredential(t *testing.T) {
	const allowed = "shock.example.org"
	const second = "second.example.org" // allowed too, but not the storage host
	w := &Worker{shock: staging.NewShockStager(staging.ShockConfig{DefaultHost: allowed, Hosts: []string{allowed, second}})}
	withStorageFor := func(host string) func(*model.Task) *model.Task {
		return func(task *model.Task) *model.Task {
			task.RuntimeHints.StagerOverrides = &model.StagerOverrides{StorageCredential: storageTestCred, StorageCredentialHost: host}
			return task
		}
	}
	withStorage := withStorageFor(allowed)
	tests := []struct {
		name    string
		task    *model.Task
		wantErr string
	}{
		{"destination, storage credential only", withStorage(shockTask("shock://"+allowed, nil)), ""},
		{"input, storage credential only", withStorage(shockTask("", shockFile("shock://"+allowed+"/node/"+shockInNode))), ""},
		{"input on the default host", withStorage(shockTask("", shockFile("shock://"+shockInNode))), ""},
		{"destination with the default port", withStorage(shockTask("shock://"+allowed+":443", nil)), ""},
		{"destination, no credential at all", noCred(shockTask("shock://"+allowed, nil)), "storage_token"},
		{"destination host not listed, storage credential", withStorage(shockTask("shock://other.example.org", nil)), "not on this worker's --shock-host list"},
		{"storage credential without its host", withStorageFor("")(shockTask("shock://"+allowed, nil)), "without the Shock host"},
		{"storage host not listed", withStorageFor("other.example.org")(shockTask("shock://"+allowed, nil)), "not on this worker's --shock-host list"},
		{"destination on another allowed host", withStorage(shockTask("shock://"+second, nil)), `not the Shock host "` + allowed + `"`},
		{"input on another allowed host", withStorage(shockTask("shock://"+allowed, shockFile("shock://"+second+"/node/"+shockInNode))), `not the Shock host "` + allowed + `"`},
		{"input on the default host, credential for the second host", withStorageFor(second)(shockTask("", shockFile("shock://"+shockInNode))), `not the Shock host "` + second + `"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := w.shockRefusal(tt.task)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected refusal: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), storageTestCred) {
				t.Errorf("refusal contains the credential: %v", err)
			}
		})
	}
}

// The per-task Shock stager of a task with a storage credential sends no
// request to any Shock host but the credential's, even one on --shock-host,
// and none at all when the host is missing; the task's own token (no storage
// credential) still goes to every listed host.
func TestStagerWithOverrides_StorageCredentialBoundToItsHost(t *testing.T) {
	ctx := context.Background()
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	bound, boundHost := newWorkerFakeShock(t, "bound data")
	other, otherHost := newWorkerFakeShock(t, "other data")
	shock := staging.NewShockStager(staging.ShockConfig{DefaultHost: boundHost, Hosts: []string{boundHost, otherHost}, UseHTTP: true})
	w := &Worker{
		stageOut:   "local",
		logger:     lg,
		httpStager: execution.NewHTTPStager(execution.HTTPStagerConfig{MaxRetries: 1, Logger: lg}, nil),
		shock:      shock,
		stager:     execution.NewCompositeStager(map[string]execution.Stager{"shock": shock}, nil),
	}
	stageIn := func(st execution.Stager, host string) error {
		return st.StageIn(ctx, "shock://"+host+"/node/"+shockInNode, filepath.Join(t.TempDir(), "in"), staging.StageOptions{})
	}

	st := w.stagerWithOverrides(&model.StagerOverrides{StorageCredential: storageTestCred, StorageCredentialHost: boundHost})
	if err := stageIn(st, boundHost); err != nil {
		t.Fatalf("StageIn from the storage host: %v", err)
	}
	err := stageIn(st, otherHost)
	var he *staging.ShockCredentialHostError
	if !errors.As(err, &he) {
		t.Fatalf("StageIn from another listed host: err = %v, want a ShockCredentialHostError", err)
	}
	if strings.Contains(err.Error(), storageTestCred) {
		t.Errorf("error contains the credential: %v", err)
	}
	if n := len(other.seen()); n != 0 {
		t.Fatalf("the other host got %d requests, want 0", n)
	}

	// No host: nothing is sent anywhere.
	before := len(bound.seen())
	if err := stageIn(w.stagerWithOverrides(&model.StagerOverrides{StorageCredential: storageTestCred}), boundHost); err == nil {
		t.Error("a storage credential without its host was used")
	}
	if len(bound.seen()) != before {
		t.Error("a request was sent with a storage credential that has no host")
	}

	// The task's token (provider-token path) is unchanged.
	tokSt := w.stagerWithOverrides(&model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}})
	if err := stageIn(tokSt, otherHost); err != nil {
		t.Fatalf("StageIn with the task's token from another listed host: %v", err)
	}
	for _, r := range other.seen() {
		if strings.Contains(r, storageTestCred) {
			t.Errorf("the other host saw the storage credential: %q", r)
		}
	}
}

// deleteShockUploads of a task with a storage credential deletes with the
// stager bound to the credential's host: the DELETE on that host carries the
// storage credential, and a node on another host on --shock-host gets no
// request at all (with WithToken it would get one carrying the credential).
func TestDeleteShockUploads_StorageCredentialBoundToItsHost(t *testing.T) {
	bound, boundHost := newWorkerFakeShock(t, "")
	other, otherHost := newWorkerFakeShock(t, "")
	w := &Worker{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		shock:  staging.NewShockStager(staging.ShockConfig{DefaultHost: boundHost, Hosts: []string{boundHost, otherHost}, UseHTTP: true}),
	}
	task := &model.Task{ID: "task_del", RuntimeHints: &model.RuntimeHints{
		StagerOverrides: &model.StagerOverrides{StorageCredential: storageTestCred, StorageCredentialHost: boundHost},
	}}
	w.deleteShockUploads(context.Background(), task, []string{
		"shock://" + boundHost + "/node/" + shockOutNode,
		"shock://" + otherHost + "/node/" + shockOutNode2,
	})

	got := bound.seen()
	if len(got) != 1 || got[0] != http.MethodDelete+" OAuth "+storageTestCred {
		t.Errorf("storage host requests = %q, want one DELETE with Authorization OAuth <storage credential>", got)
	}
	bound.mu.Lock()
	deletes := append([]string(nil), bound.deletes...)
	bound.mu.Unlock()
	if len(deletes) != 1 || deletes[0] != shockOutNode {
		t.Errorf("storage host deletes = %v, want [%s]", deletes, shockOutNode)
	}
	for _, r := range other.seen() {
		if strings.Contains(r, storageTestCred) {
			t.Errorf("the other host got a request carrying the storage credential: %q", r)
		}
	}
	if n := len(other.seen()); n != 0 {
		t.Errorf("the other host got %d request(s), want 0", n)
	}
}

// The storage credential joins every mask the task's token is in, and
// scrubTaskCredentials drops it.
func TestStorageCredential_RedactionAndScrub(t *testing.T) {
	hints := &model.RuntimeHints{StagerOverrides: &model.StagerOverrides{
		HTTPCredential:    &model.HTTPCredential{Type: "bearer", Token: testToken},
		StorageCredential: storageTestCred,
	}}
	mask := taskCredentialMask(hints)
	if mask["_delegated_token"] != testToken || mask["_storage_credential"] != storageTestCred {
		t.Fatalf("mask = %v", mask)
	}
	if m := taskCredentialMask(&model.RuntimeHints{StagerOverrides: &model.StagerOverrides{StorageCredential: storageTestCred}}); len(m) != 1 {
		t.Errorf("storage-only mask = %v", m)
	}
	if m := taskCredentialMask(nil); m != nil {
		t.Errorf("mask of no hints = %v", m)
	}
	if taskShockToken(hints) != storageTestCred || taskToken(hints) != testToken {
		t.Error("taskShockToken must prefer the storage credential; taskToken must stay the task's token")
	}

	// Error messages.
	err := newRedactedError(errors.New("shock said: bad OAuth "+storageTestCred), mask)
	if strings.Contains(err.Error(), storageTestCred) || !strings.Contains(err.Error(), "***REDACTED***") {
		t.Errorf("error not redacted: %v", err)
	}
	s := &outputStager{task: &model.Task{RuntimeHints: hints}}
	if got := s.redact(errors.New("echo " + storageTestCred)); strings.Contains(got, storageTestCred) {
		t.Errorf("stage-out log line not redacted: %q", got)
	}

	// Reported outputs.
	w := &Worker{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	outs := w.redactOutputsForReport("task_x", map[string]any{"a": "x " + storageTestCred, "b": testToken}, testToken, storageTestCred)
	if strings.Contains(outs["a"].(string), storageTestCred) || strings.Contains(outs["b"].(string), testToken) {
		t.Errorf("outputs not redacted: %v", outs)
	}

	// Dropped at the end of the task.
	task := &model.Task{RuntimeHints: hints}
	scrubTaskCredentials(task)
	if task.RuntimeHints.StagerOverrides != nil {
		t.Errorf("credentials survive scrubTaskCredentials: %+v", task.RuntimeHints.StagerOverrides)
	}
	storageOnly := &model.Task{RuntimeHints: &model.RuntimeHints{StagerOverrides: &model.StagerOverrides{
		StorageCredential: storageTestCred, StorageCredentialHost: "shock.example.org"}}}
	scrubTaskCredentials(storageOnly)
	if storageOnly.RuntimeHints.StagerOverrides != nil {
		t.Errorf("storage credential survives scrubTaskCredentials: %+v", storageOnly.RuntimeHints.StagerOverrides)
	}
}

// The redaction WARN names the credential it found: a storage credential is
// never logged as the delegated token.
func TestRedactOutputsForReport_NamesTheCredential(t *testing.T) {
	var logs strings.Builder
	w := &Worker{logger: slog.New(slog.NewTextHandler(&logs, nil))}
	w.redactOutputsForReport("task_x", map[string]any{"a": "x " + storageTestCred}, testToken, storageTestCred)
	if got := logs.String(); !strings.Contains(got, "storage credential found") || strings.Contains(got, "delegated token found") ||
		strings.Contains(got, storageTestCred) {
		t.Errorf("log = %q, want the storage credential named (never its value), not the delegated token", got)
	}
	logs.Reset()
	w.redactOutputsForReport("task_x", map[string]any{"a": "x " + testToken}, testToken, storageTestCred)
	if got := logs.String(); !strings.Contains(got, "delegated token found") || strings.Contains(got, "storage credential found") {
		t.Errorf("log = %q, want the delegated token named", got)
	}
}

func TestServiceRefusal_StorageCredential(t *testing.T) {
	task := &model.Task{RuntimeHints: &model.RuntimeHints{
		Service:         &model.ServiceSpec{PortInput: "port"},
		StagerOverrides: &model.StagerOverrides{StorageCredential: storageTestCred},
	}}
	err := serviceRefusal(task)
	if err == nil || !strings.Contains(err.Error(), "storage credential") {
		t.Fatalf("serviceRefusal = %v, want a storage credential refusal", err)
	}
	if strings.Contains(err.Error(), storageTestCred) {
		t.Errorf("refusal contains the credential: %v", err)
	}
	task.RuntimeHints.StagerOverrides = &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}}
	if err := serviceRefusal(task); err != nil {
		t.Errorf("a service with only the task's token is refused: %v", err)
	}
}

// End to end: a task carrying only the storage credential stages its
// shock:// input and uploads its output with it, and the credential a tool
// prints is masked in the reported stdout.
func TestExecuteTask_ShockWithStorageCredential(t *testing.T) {
	f, host := newWorkerFakeShock(t, "hello shock\n")
	var logs strings.Builder
	w := newCWLTestWorker(t, "", &logs)
	w.containerRuntime = "none"
	w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true})
	task := &model.Task{
		ID: "task_storage_e2e", SubmissionID: "sub_1", StepID: "s1",
		Job: map[string]any{
			"f":   map[string]any{"class": "File", "location": "shock://" + host + "/node/" + shockInNode, "basename": "greeting.txt"},
			"msg": storageTestCred,
		},
		Tool: map[string]any{
			"class": "CommandLineTool", "cwlVersion": "v1.2",
			"baseCommand": []any{"sh", "-c", `cp "$0" out.txt && echo "credential: $1"`},
			"inputs": map[string]any{
				"f":   map[string]any{"type": "File", "inputBinding": map[string]any{"position": 1}},
				"msg": map[string]any{"type": "string", "inputBinding": map[string]any{"position": 2}},
			},
			"outputs": map[string]any{
				"o": map[string]any{"type": "File", "outputBinding": map[string]any{"glob": "out.txt"}},
			},
		},
		RuntimeHints: &model.RuntimeHints{
			OutputDestination: "shock://" + host,
			StagerOverrides:   &model.StagerOverrides{StorageCredential: storageTestCred, StorageCredentialHost: host},
		},
	}

	res := runCWLTask(t, w, task)
	if res.State != model.TaskStateSuccess {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	if string(f.uploaded) != "hello shock\n" {
		t.Errorf("uploaded %q", f.uploaded)
	}
	if len(f.seen()) == 0 {
		t.Fatal("no Shock request")
	}
	for _, r := range f.seen() {
		if !strings.HasSuffix(r, " OAuth "+storageTestCred) {
			t.Errorf("Shock request %q did not carry the storage credential", r)
		}
	}
	if strings.Contains(res.Stdout, storageTestCred) || !strings.Contains(res.Stdout, "***REDACTED***") {
		t.Errorf("stdout not masked: %q", res.Stdout)
	}
	if strings.Contains(res.Stderr, storageTestCred) || strings.Contains(logs.String(), storageTestCred) {
		t.Error("the storage credential reached stderr or the worker log")
	}
	if task.RuntimeHints.StagerOverrides != nil {
		t.Error("the storage credential was not dropped after the task")
	}
}
