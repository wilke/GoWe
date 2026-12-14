package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/me/gowe/internal/execution"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

const (
	shockInNode   = "2b1c6f0e-8a52-4c1e-9f0a-3d5e7b9c1a20"
	shockOutNode  = "7d0e5a4b-1c2f-4e3d-8b9a-0f1e2d3c4b5a"
	shockOutNode2 = "3c4d5e6f-7a8b-4c9d-8e0f-1a2b3c4d5e6f"
	shockOutNode3 = "4d5e6f7a-8b9c-4d0e-9f1a-2b3c4d5e6f70"
)

// workerFakeShock is a minimal Shock server: GET /node/{id} answers the
// node (size of inContent), GET /node/{id}?download serves inContent, POST
// /node creates shockOutNode (then shockOutNode2, shockOutNode3), PUT
// /node/{id} stores the "upload" field, DELETE /node/{id} is recorded. It
// records "<method> <Authorization>" per request.
type workerFakeShock struct {
	mu           sync.Mutex
	inContent    []byte
	requests     []string
	uploaded     []byte
	attrs        string
	nodes        []string          // ids handed out by POST, in order
	nodeRel      map[string]string // node id -> relpath attribute
	byRel        map[string]string // relpath -> uploaded content
	puts         int
	deletes      []string
	failPutsFrom int // > 0: this PUT and every later one answer 401, echoing the Authorization header
	posts        int
	failPost     func(n int) bool // set: called (under mu) for the n-th POST (from 1); true answers 500, no node handed out
	afterPut     func(rel string) // set: called (under mu) once a PUT stored the file of relpath rel
}

func newWorkerFakeShock(t *testing.T, inContent string) (*workerFakeShock, string) {
	t.Helper()
	f := &workerFakeShock{inContent: []byte(inContent), nodes: []string{shockOutNode, shockOutNode2, shockOutNode3},
		nodeRel: map[string]string{}, byRel: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, strings.TrimPrefix(srv.URL, "http://")
}

func (f *workerFakeShock) serve(rw http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.Header.Get("Authorization"))
	id := strings.TrimPrefix(r.URL.Path, "/node/")
	switch r.Method {
	case http.MethodGet:
		if _, ok := r.URL.Query()["download"]; ok {
			_, _ = rw.Write(f.inContent)
			return
		}
		fmt.Fprintf(rw, `{"status":200,"data":{"id":%q,"file":{"size":%d}}}`, id, len(f.inContent))
	case http.MethodPost:
		f.posts++
		if f.failPost != nil && f.failPost(f.posts) {
			http.Error(rw, "unavailable", http.StatusInternalServerError)
			return
		}
		_ = r.ParseMultipartForm(1 << 20)
		f.attrs = r.FormValue("attributes_str")
		node := f.nodes[0]
		if len(f.nodes) > 1 {
			f.nodes = f.nodes[1:]
		}
		var attrs struct {
			RelPath string `json:"relpath"`
		}
		_ = json.Unmarshal([]byte(f.attrs), &attrs)
		f.nodeRel[node] = attrs.RelPath
		fmt.Fprintf(rw, `{"status":200,"data":{"id":%q}}`, node)
	case http.MethodPut:
		f.puts++
		if f.failPutsFrom > 0 && f.puts >= f.failPutsFrom {
			_, _ = io.Copy(io.Discard, r.Body)
			http.Error(rw, "unauthorized: got "+r.Header.Get("Authorization"), http.StatusUnauthorized)
			return
		}
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		part, err := multipart.NewReader(r.Body, params["boundary"]).NextPart()
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		f.uploaded, _ = io.ReadAll(part)
		f.byRel[f.nodeRel[id]] = string(f.uploaded)
		if f.afterPut != nil {
			f.afterPut(f.nodeRel[id])
		}
		fmt.Fprintf(rw, `{"status":200,"data":{"id":%q,"file":{"size":%d}}}`, id, len(f.uploaded))
	case http.MethodDelete:
		f.deletes = append(f.deletes, id)
		fmt.Fprint(rw, `{"status":200,"data":null}`)
	default:
		http.NotFound(rw, r)
	}
}

func (f *workerFakeShock) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

// countingStager counts StageIn calls (a non-credential handler such as s3).
type countingStager struct{ stageIns int }

func (c *countingStager) StageIn(context.Context, string, string, staging.StageOptions) error {
	c.stageIns++
	return nil
}
func (c *countingStager) StageOut(context.Context, string, string, staging.StageOptions) (string, error) {
	return "", errors.New("not used")
}
func (c *countingStager) Supports(string) bool { return true }

func TestValidateShockSettings(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr string // "" = accepted
	}{
		{name: "no Shock settings", cfg: Config{StageOut: "local"}},
		{name: "--stage-out shock:// refused", cfg: Config{StageOut: "shock://shock.example.org"}, wantErr: "--stage-out"},
		{name: "--stage-out SHOCK:// refused", cfg: Config{Stager: StagerConfig{StageOutMode: "SHOCK://shock.example.org"}}, wantErr: "--stage-out"},
		{name: "https host", cfg: Config{Stager: StagerConfig{Shock: ShockStagerConfig{Hosts: []string{"shock.example.org"}}}}},
		{name: "http to loopback", cfg: Config{Stager: StagerConfig{Shock: ShockStagerConfig{Hosts: []string{"127.0.0.1:7445", "[::1]:7445"}, UseHTTP: true}}}},
		{name: "http to a name refused", cfg: Config{Stager: StagerConfig{Shock: ShockStagerConfig{Hosts: []string{"127.0.0.1:7445", "localhost:7445"}, UseHTTP: true}}}, wantErr: "--shock-use-http"},
		{name: "http credential for the Shock host refused", cfg: Config{Stager: StagerConfig{
			Shock: ShockStagerConfig{Hosts: []string{"shock.example.org"}},
			HTTP:  HTTPStagerConfig{Credentials: map[string]CredentialSet{"shock.example.org:443": {Type: "bearer"}}},
		}}, wantErr: "--http-credentials"},
		{name: "wildcard http credential covering the Shock host refused", cfg: Config{Stager: StagerConfig{
			Shock: ShockStagerConfig{Hosts: []string{"shock.example.org:8443"}},
			HTTP:  HTTPStagerConfig{Credentials: map[string]CredentialSet{"*.example.org": {Type: "bearer"}}},
		}}, wantErr: "--http-credentials"},
		{name: "http credential for another host", cfg: Config{Stager: StagerConfig{
			Shock: ShockStagerConfig{Hosts: []string{"shock.example.org"}},
			HTTP:  HTTPStagerConfig{Credentials: map[string]CredentialSet{"data.example.com": {Type: "bearer"}}},
		}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateShockSettings(tt.cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to name %s", err, tt.wantErr)
			}
		})
	}
}

// shockCred is the task credential the scheduler attaches.
func shockCred() *model.StagerOverrides {
	return &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}}
}

// shockTask is a task with a credential (shockCred).
func shockTask(dest string, job map[string]any) *model.Task {
	return &model.Task{
		ID:           "task_shock",
		Tool:         map[string]any{"class": "CommandLineTool"},
		Job:          job,
		RuntimeHints: &model.RuntimeHints{OutputDestination: dest, StagerOverrides: shockCred()},
	}
}

// noCred drops the task's credential.
func noCred(task *model.Task) *model.Task {
	task.RuntimeHints.StagerOverrides = nil
	return task
}

func shockFile(loc string) map[string]any {
	return map[string]any{"in": map[string]any{"class": "File", "location": loc, "basename": "reads.fq"}}
}

func TestShockRefusal(t *testing.T) {
	const allowed = "shock.example.org"
	withShock := &Worker{shock: staging.NewShockStager(staging.ShockConfig{DefaultHost: allowed, Hosts: []string{allowed}})}
	without := &Worker{}
	legacy := shockTask("shock://"+allowed, nil)
	legacy.Tool = nil

	tests := []struct {
		name    string
		w       *Worker
		task    *model.Task
		wantErr string // "" = runs
	}{
		{"no Shock at all", without, shockTask("ws:///alice@bvbrc/home/out/", shockFile("http://x.example/f")), ""},
		{"destination without Shock stager", without, shockTask("shock://"+allowed, nil), "--shock-host"},
		{"input without Shock stager", without, shockTask("", shockFile("shock://"+allowed+"/node/"+shockInNode)), "--shock-host"},
		{"destination on the list", withShock, shockTask("shock://"+allowed+"/", nil), ""},
		{"destination not on the list", withShock, shockTask("shock://other.example.org", nil), "not on this worker's --shock-host list"},
		{"destination scheme not lower case", withShock, shockTask("Shock://"+allowed, nil), "lower case"},
		{"input on the list", withShock, shockTask("", shockFile("shock://"+allowed+"/node/"+shockInNode+"?download")), ""},
		{"input by node id (default host)", withShock, shockTask("", shockFile("shock://"+shockInNode)), ""},
		{"input not on the list", withShock, shockTask("", shockFile("shock://other.example.org/node/"+shockInNode)), "not on this worker's --shock-host list"},
		{"input in a nested listing not on the list", withShock, shockTask("", map[string]any{"d": map[string]any{"class": "Directory", "listing": []any{
			map[string]any{"class": "File", "location": "shock://other.example.org/node/" + shockInNode},
		}}}), "other.example.org"},
		{"input not a valid Shock location", withShock, shockTask("", shockFile("shock://"+allowed+"/node/not-a-uuid")), "not a UUID"},
		{"legacy task with a Shock destination", withShock, legacy, "legacy"},
		{"destination without a credential", withShock, noCred(shockTask("shock://"+allowed, nil)), "no credential"},
		{"input without a credential", withShock, noCred(shockTask("", shockFile("shock://"+allowed+"/node/"+shockInNode))), "no credential"},
		{"no Shock and no credential", withShock, noCred(shockTask("ws:///alice@bvbrc/home/out/", shockFile("http://x.example/f"))), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.w.shockRefusal(tt.task)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected refusal: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), "?download") {
				t.Errorf("refusal carries a query: %v", err)
			}
		})
	}
}

// A worker without Shock staging fails a task with a shock:// destination
// before anything runs (no task dir, no tool).
func TestRunTask_ShockRefusalFailsBeforeExecution(t *testing.T) {
	w := newCWLTestWorker(t, "", io.Discard)
	w.containerRuntime = "none"
	task := &model.Task{ID: "task_refused", Job: map[string]any{}, Tool: map[string]any{
		"class": "CommandLineTool", "cwlVersion": "v1.2",
		"baseCommand": []any{"sh", "-c", "echo x > ran.txt"},
		"inputs":      map[string]any{},
		"outputs":     map[string]any{},
	}, RuntimeHints: &model.RuntimeHints{OutputDestination: "shock://shock.example.org"}}

	res := runCWLTask(t, w, task)
	if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "--shock-host") {
		t.Fatalf("result = %s %q, want FAILED naming --shock-host", res.State, res.Stderr)
	}
	if _, err := os.Stat(filepath.Join(w.workDir, task.ID)); !os.IsNotExist(err) {
		t.Errorf("task dir exists (err = %v): the task got past the refusal", err)
	}
}

// The stager a task with a credential gets has a Shock handler bound to the
// task's token (sent only to the listed host) and keeps the base stager's
// other handlers.
func TestStagerWithOverrides_ShockUsesTaskToken(t *testing.T) {
	f, host := newWorkerFakeShock(t, "node data")
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	shock := staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true})
	s3 := &countingStager{}
	base := execution.NewCompositeStager(map[string]execution.Stager{"shock": shock, "s3": s3}, nil)
	w := &Worker{
		stageOut:   "local",
		logger:     lg,
		httpStager: execution.NewHTTPStager(execution.HTTPStagerConfig{Logger: lg}, nil),
		shock:      shock,
		stager:     base,
	}
	st := w.stagerWithOverrides(&model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}})
	ctx := context.Background()

	dest := filepath.Join(t.TempDir(), "in")
	if err := st.StageIn(ctx, "shock://"+host+"/node/"+shockInNode, dest, staging.StageOptions{}); err != nil {
		t.Fatalf("StageIn: %v", err)
	}
	src := filepath.Join(t.TempDir(), "out.txt")
	if err := os.WriteFile(src, []byte("result"), 0o644); err != nil {
		t.Fatal(err)
	}
	loc, err := st.StageOut(ctx, src, "task_1", staging.StageOptions{Metadata: map[string]string{"destination": "shock://" + host}})
	if err != nil {
		t.Fatalf("StageOut: %v", err)
	}
	if want := "shock://" + host + "/node/" + shockOutNode; loc != want {
		t.Errorf("location = %q, want %q", loc, want)
	}
	for _, r := range f.seen() {
		if !strings.HasSuffix(r, " OAuth "+testToken) {
			t.Errorf("request %q did not carry the task's token", r)
		}
	}
	if len(f.seen()) != 4 {
		t.Errorf("requests = %v, want GET (node), GET (download), POST, PUT", f.seen())
	}

	// The base stager (a task without a credential) sends none.
	if err := base.StageIn(ctx, "shock://"+host+"/node/"+shockInNode, dest, staging.StageOptions{}); err != nil {
		t.Fatal(err)
	}
	if last := f.seen()[len(f.seen())-1]; last != "GET " {
		t.Errorf("base stager request = %q, want no Authorization", last)
	}

	// The non-credential handler of the base stager is kept.
	if err := st.StageIn(ctx, "s3://bucket/key", filepath.Join(t.TempDir(), "k"), staging.StageOptions{}); err != nil {
		t.Fatal(err)
	}
	if s3.stageIns != 1 {
		t.Errorf("s3 handler calls = %d, want 1 (kept for a task with a credential)", s3.stageIns)
	}
}

// A task with a token, a shock:// input and a shock:// destination: the
// input is staged in under its basename with the token, the tool runs, and
// the output is uploaded to the destination with the token.
func TestExecuteTask_ShockInputAndDestination(t *testing.T) {
	f, host := newWorkerFakeShock(t, "hello shock\n")
	w := newCWLTestWorker(t, "", io.Discard)
	w.containerRuntime = "none"
	w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true})
	task := &model.Task{
		ID: "task_shock_e2e", SubmissionID: "sub_1", StepID: "s1",
		Job: map[string]any{"f": map[string]any{"class": "File", "location": "shock://" + host + "/node/" + shockInNode, "basename": "greeting.txt"}},
		Tool: map[string]any{
			"class": "CommandLineTool", "cwlVersion": "v1.2",
			"baseCommand": []any{"sh", "-c", `test "$(basename "$0")" = greeting.txt && cp "$0" out.txt`},
			"inputs":      map[string]any{"f": map[string]any{"type": "File", "inputBinding": map[string]any{"position": 1}}},
			"outputs": map[string]any{
				"o": map[string]any{"type": "File", "outputBinding": map[string]any{"glob": "out.txt"}},
			},
		},
		RuntimeHints: &model.RuntimeHints{
			OutputDestination: "shock://" + host,
			StagerOverrides:   &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}},
		},
	}

	res := runCWLTask(t, w, task)
	if res.State != model.TaskStateSuccess {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	out, _ := res.Outputs["o"].(map[string]any)
	if want := "shock://" + host + "/node/" + shockOutNode; out["location"] != want {
		t.Errorf("output location = %v, want %s", out["location"], want)
	}
	if _, ok := out["path"]; ok {
		t.Errorf("output keeps a local path: %v", out)
	}
	if string(f.uploaded) != "hello shock\n" {
		t.Errorf("uploaded %q", f.uploaded)
	}
	for _, r := range f.seen() {
		if !strings.HasSuffix(r, " OAuth "+testToken) {
			t.Errorf("request %q did not carry the task's token", r)
		}
	}
	for _, attr := range []string{`"submission_id":"sub_1"`, `"step_id":"s1"`, `"task_id":"task_shock_e2e"`, `"gowe_role":"output"`, `"relpath":"out.txt"`} {
		if !strings.Contains(f.attrs, attr) {
			t.Errorf("attributes %s lack %s", f.attrs, attr)
		}
	}
}

// twoFileTool writes a.txt and b.txt, each an output.
func twoFileTool() map[string]any {
	return map[string]any{
		"class": "CommandLineTool", "cwlVersion": "v1.2",
		"baseCommand": []any{"sh", "-c", "echo a > a.txt && echo b > b.txt"},
		"inputs":      map[string]any{},
		"outputs": map[string]any{
			"a": map[string]any{"type": "File", "outputBinding": map[string]any{"glob": "a.txt"}},
			"b": map[string]any{"type": "File", "outputBinding": map[string]any{"glob": "b.txt"}},
		},
	}
}

// Under a shock:// destination a failed upload fails the task (retryable),
// the nodes the attempt already uploaded are deleted, and neither the
// reported stderr nor the worker's log carries the token a Shock error
// reply echoed; under another destination the task still succeeds with the
// local location.
func TestExecuteWithCWLTool_StageOutFailure(t *testing.T) {
	t.Run("shock destination: FAILED, uploaded nodes deleted", func(t *testing.T) {
		f, host := newWorkerFakeShock(t, "")
		f.failPutsFrom = 2 // the first upload succeeds, the second gets a 401
		var logs bytes.Buffer
		w := newCWLTestWorker(t, "", &logs)
		w.containerRuntime = "none"
		w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true})
		task := &model.Task{ID: "task_so_fail", Job: map[string]any{}, Tool: twoFileTool(),
			RuntimeHints: &model.RuntimeHints{OutputDestination: "shock://" + host, StagerOverrides: shockCred()}}

		res := runCWLTask(t, w, task)
		if res.State != model.TaskStateFailed || res.Permanent {
			t.Fatalf("state = %s permanent = %v (stderr %q), want a retryable FAILED", res.State, res.Permanent, res.Stderr)
		}
		if !strings.Contains(res.Stderr, "could not be uploaded") || !strings.Contains(res.Stderr, "401") {
			t.Errorf("stderr = %q", res.Stderr)
		}
		if strings.Contains(res.Stderr, testToken) || strings.Contains(logs.String(), testToken) {
			t.Error("the token echoed by Shock reached the stderr or the log")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		// The stager deletes the node of the failed upload, the worker the
		// one uploaded before it.
		deleted := strings.Join(f.deletes, ",")
		if len(f.deletes) != 2 || !strings.Contains(deleted, shockOutNode) || !strings.Contains(deleted, shockOutNode2) {
			t.Errorf("deletes = %v, want %s and %s", f.deletes, shockOutNode, shockOutNode2)
		}
	})
	t.Run("ws destination: SUCCESS as before", func(t *testing.T) {
		w := newCWLTestWorker(t, "", io.Discard)
		w.containerRuntime = "none"
		w.stager = failingStager{} // cleanup_test.go: every StageOut fails with "stager down"
		task := &model.Task{ID: "task_so_fail", Job: map[string]any{}, Tool: twoFileTool(),
			RuntimeHints: &model.RuntimeHints{OutputDestination: "ws:///alice@bvbrc/home/out/"}}
		if res := runCWLTask(t, w, task); res.State != model.TaskStateSuccess {
			t.Fatalf("state = %s (stderr %q), want SUCCESS", res.State, res.Stderr)
		}
	})
}

// The two other paths that delete what an attempt uploaded: a task the
// server cancels during stage-out (SKIPPED), and an output refused after an
// earlier one was uploaded (here it vanished: permanent FAILED, with the
// "output file does not exist" refusal).
func TestExecuteWithCWLTool_ShockUploadsDeleted(t *testing.T) {
	newWorker := func(t *testing.T, host string) *Worker {
		w := newCWLTestWorker(t, "", io.Discard)
		w.containerRuntime = "none"
		w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true})
		return w
	}
	checkDeleted := func(t *testing.T, f *workerFakeShock) {
		t.Helper()
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.deletes) != 1 || f.deletes[0] != shockOutNode {
			t.Errorf("deletes = %v, want [%s] (the node uploaded before)", f.deletes, shockOutNode)
		}
		if last := f.requests[len(f.requests)-1]; last != "DELETE OAuth "+testToken {
			t.Errorf("last request = %q, want a DELETE with the task's token", last)
		}
	}

	t.Run("cancelled during stage-out: SKIPPED, uploaded node deleted", func(t *testing.T) {
		f, host := newWorkerFakeShock(t, "")
		w := newWorker(t, host)
		task := &model.Task{ID: "task_so_cancel", Job: map[string]any{}, Tool: twoFileTool(),
			RuntimeHints: &model.RuntimeHints{OutputDestination: "shock://" + host, StagerOverrides: shockCred()}}
		// The server's cancel arrives once the first output is uploaded,
		// while the second one's node is being created.
		f.failPost = func(n int) bool {
			if n == 2 {
				w.active.cancel(task.ID)
				return true
			}
			return false
		}
		res := runCWLTask(t, w, task)
		if res.State != model.TaskStateSkipped {
			t.Fatalf("state = %s (stderr %q), want SKIPPED", res.State, res.Stderr)
		}
		checkDeleted(t, f)
	})

	t.Run("output refused after an upload: permanent FAILED, uploaded node deleted", func(t *testing.T) {
		f, host := newWorkerFakeShock(t, "")
		w := newWorker(t, host)
		task := &model.Task{ID: "task_so_refused", Job: map[string]any{}, Tool: twoFileTool(),
			RuntimeHints: &model.RuntimeHints{OutputDestination: "shock://" + host, StagerOverrides: shockCred()}}
		taskDir := filepath.Join(w.workDir, task.ID)
		// The output not uploaded yet vanishes once the first one is stored.
		f.afterPut = func(rel string) {
			other := "b.txt"
			if rel == "b.txt" {
				other = "a.txt"
			}
			_ = os.Remove(filepath.Join(taskDir, other))
		}
		res := runCWLTask(t, w, task)
		if res.State != model.TaskStateFailed || !res.Permanent || !strings.Contains(res.Stderr, "output file does not exist") {
			t.Fatalf("state = %s permanent = %v (stderr %q), want a permanent FAILED naming the missing file", res.State, res.Permanent, res.Stderr)
		}
		checkDeleted(t, f)
	})
}

// shockUploadStager accepts every StageOut and records its options.
type shockUploadStager struct {
	countingStager
	opts []staging.StageOptions
}

func (s *shockUploadStager) StageOut(_ context.Context, src, _ string, o staging.StageOptions) (string, error) {
	s.opts = append(s.opts, o)
	return "shock://shock.example.org/node/" + shockOutNode, nil
}

func TestOutputStager_ShockMetadata(t *testing.T) {
	tests := []struct {
		name       string
		dest       string
		expiration string
		want       map[string]string
	}{
		{"final output", "shock://shock.example.org", "", map[string]string{
			"destination": "shock://shock.example.org", "submission_id": "sub_1", "step_id": "s1", "gowe_role": "output",
		}},
		{"intermediate output", "shock://shock.example.org/", "30D", map[string]string{
			"destination": "shock://shock.example.org/", "submission_id": "sub_1", "step_id": "s1", "gowe_role": "intermediate", staging.ShockExpirationKey: "30D",
		}},
		{"ws destination unchanged", "ws:///alice@bvbrc/home/out/", "30D", map[string]string{
			"destination": "ws:///alice@bvbrc/home/out/",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := quietWorker(t)
			task := &model.Task{ID: "t1", SubmissionID: "sub_1", StepID: "s1",
				RuntimeHints: &model.RuntimeHints{OutputDestination: tt.dest, OutputExpiration: tt.expiration}}
			taskDir := filepath.Join(w.workDir, task.ID)
			writeOut(t, filepath.Join(taskDir, "a.txt"), "a")
			st := &shockUploadStager{}
			w.newOutputStager(context.Background(), task, st, taskDir).stage(fileObj(filepath.Join(taskDir, "a.txt")), "")
			if len(st.opts) != 1 {
				t.Fatalf("StageOut calls = %d", len(st.opts))
			}
			got := st.opts[0].Metadata
			if len(got) != len(tt.want) {
				t.Errorf("metadata = %v, want %v", got, tt.want)
			}
			for k, v := range tt.want {
				if got[k] != v {
					t.Errorf("metadata[%s] = %q, want %q", k, got[k], v)
				}
			}
		})
	}
}

func TestOutputStager_ShockDirectory(t *testing.T) {
	w := quietWorker(t)
	task := &model.Task{ID: "t1", RuntimeHints: &model.RuntimeHints{OutputDestination: "shock://shock.example.org"}}
	taskDir := filepath.Join(w.workDir, task.ID)
	dirPath := filepath.Join(taskDir, "d")
	writeOut(t, filepath.Join(dirPath, "a.txt"), "a")

	t.Run("with listing: files uploaded, no local path", func(t *testing.T) {
		st := &shockUploadStager{}
		dir := map[string]any{
			"class": "Directory", "basename": "d", "path": dirPath, "location": "file://" + dirPath, "dirname": taskDir,
			"listing": []any{fileObj(filepath.Join(dirPath, "a.txt"))},
		}
		walker := w.newOutputStager(context.Background(), task, st, taskDir)
		walker.stage(dir, "")
		if err := walker.err(); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"path", "location", "dirname"} {
			if _, ok := dir[k]; ok {
				t.Errorf("Directory keeps %s: %v", k, dir)
			}
		}
		entry := dir["listing"].([]any)[0].(map[string]any)
		if entry["location"] != "shock://shock.example.org/node/"+shockOutNode || entry["path"] != nil {
			t.Errorf("listing entry = %v", entry)
		}
	})
	t.Run("without listing and without precheck: refused", func(t *testing.T) {
		st := &shockUploadStager{}
		dir := map[string]any{"class": "Directory", "basename": "d", "path": dirPath, "location": "file://" + dirPath}
		walker := w.newOutputStager(context.Background(), task, st, taskDir)
		walker.stage(dir, "")
		if err := walker.err(); err == nil || !strings.Contains(err.Error(), "has no listing") {
			t.Fatalf("err = %v, want a refusal", err)
		}
		if len(st.opts) != 0 {
			t.Errorf("uploads = %d, want none", len(st.opts))
		}
	})
}

// precheckShock: a Directory without a listing inside the task's own
// directories gets a deep listing (files, sub-directories, an empty
// directory, a link inside); every refusal (a File, a Directory or a link
// outside them, a destination collision) is found before any upload.
func TestOutputStager_ShockPrecheck(t *testing.T) {
	task := &model.Task{ID: "t1", RuntimeHints: &model.RuntimeHints{OutputDestination: "shock://shock.example.org", StagerOverrides: shockCred()}}

	t.Run("Directory without listing: deep listing built and uploaded", func(t *testing.T) {
		w := quietWorker(t)
		taskDir := filepath.Join(w.workDir, task.ID)
		d := filepath.Join(taskDir, "d")
		writeOut(t, filepath.Join(d, "a.txt"), "a")
		writeOut(t, filepath.Join(d, "sub", "b.txt"), "b")
		if err := os.MkdirAll(filepath.Join(d, "empty"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(d, "a.txt"), filepath.Join(d, "link.txt")); err != nil {
			t.Fatal(err)
		}
		st := &shockUploadStager{}
		dir := map[string]any{"class": "Directory", "basename": "d", "path": d, "location": "file://" + d}
		outputs := map[string]any{"d": dir}
		walker := w.newOutputStager(context.Background(), task, st, taskDir)
		walker.precheckShock(outputs, "")
		if err := walker.err(); err != nil {
			t.Fatal(err)
		}
		walker.stage(outputs["d"], "")
		if err := walker.err(); err != nil || walker.failed != 0 {
			t.Fatalf("err = %v, failed = %d", err, walker.failed)
		}
		var rels []string
		for _, o := range st.opts {
			rels = append(rels, o.RelPath)
		}
		sort.Strings(rels)
		if got, want := strings.Join(rels, ","), "d/a.txt,d/link.txt,d/sub/b.txt"; got != want {
			t.Errorf("uploaded %s, want %s", got, want)
		}
		if _, ok := dir["path"]; ok {
			t.Errorf("Directory keeps its local path: %v", dir)
		}
		names := map[string]map[string]any{}
		for _, e := range dir["listing"].([]any) {
			m := e.(map[string]any)
			names[m["basename"].(string)] = m
		}
		empty := names["empty"]
		if empty == nil || empty["class"] != "Directory" || empty["path"] != nil {
			t.Fatalf("empty directory entry = %v", empty)
		}
		if l, ok := empty["listing"].([]any); !ok || len(l) != 0 {
			t.Errorf("empty directory listing = %#v, want an empty listing", empty["listing"])
		}
	})

	t.Run("refusals found before any upload", func(t *testing.T) {
		w := quietWorker(t)
		taskDir := filepath.Join(w.workDir, task.ID)
		outside := t.TempDir()
		writeOut(t, filepath.Join(outside, "secret.txt"), "s")
		writeOut(t, filepath.Join(taskDir, "ok.txt"), "ok")
		writeOut(t, filepath.Join(taskDir, "x", "same.txt"), "1")
		writeOut(t, filepath.Join(outside, "same.txt"), "2")
		if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(taskDir, "link.txt")); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(taskDir, "withlink")
		writeOut(t, filepath.Join(linkDir, "fine.txt"), "f")
		if err := os.Symlink(outside, filepath.Join(linkDir, "escape")); err != nil {
			t.Fatal(err)
		}
		inStaging := filepath.Join(taskStagingDir(taskDir), "in.txt")
		writeOut(t, inStaging, "staged")

		st := &shockUploadStager{}
		outputs := map[string]any{}
		outputs["ok"] = fileObj(filepath.Join(taskDir, "ok.txt"))
		outputs["staged"] = fileObj(inStaging)
		outputs["link"] = fileObj(filepath.Join(taskDir, "link.txt"))
		outputs["external"] = map[string]any{"class": "Directory", "basename": "ext", "path": outside}
		outputs["linkdir"] = map[string]any{"class": "Directory", "basename": "withlink", "path": linkDir}
		outputs["echoed"] = map[string]any{"class": "Directory", "basename": "x", "path": filepath.Join(taskDir, "x"),
			"listing": []any{fileObj(filepath.Join(taskDir, "x", "same.txt"))}}
		outputs["secondary"] = map[string]any{"class": "File", "path": filepath.Join(taskDir, "ok.txt"), "basename": "ok.txt",
			"secondaryFiles": []any{map[string]any{"class": "File", "path": filepath.Join(outside, "secret.txt"), "basename": "secret.txt"}}}
		outputs["collide"] = map[string]any{"class": "File", "path": filepath.Join(outside, "same.txt"), "basename": "same.txt"}
		walker := w.newOutputStager(context.Background(), task, st, taskDir)
		walker.precheckShock(outputs, "")
		err := walker.err()
		if err == nil {
			t.Fatal("precheck found nothing")
		}
		for _, want := range []string{"File output link.txt resolves outside", "Directory output ext resolves outside", "escape is a symbolic link that resolves outside", "File output secret.txt resolves outside", "File output same.txt resolves outside"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusals lack %q:\n%v", want, err)
			}
		}
		if strings.Contains(err.Error(), "ok.txt resolves") || strings.Contains(err.Error(), "in.txt") {
			t.Errorf("an output inside the task's directories was refused:\n%v", err)
		}
		if len(st.opts) != 0 {
			t.Errorf("uploads = %d, want none", len(st.opts))
		}
	})

	t.Run("missing File: its own refusal", func(t *testing.T) {
		w := quietWorker(t)
		taskDir := filepath.Join(w.workDir, task.ID)
		writeOut(t, filepath.Join(taskDir, "ok.txt"), "ok")
		st := &shockUploadStager{}
		outputs := map[string]any{"gone": fileObj(filepath.Join(taskDir, "gone.txt"))}
		walker := w.newOutputStager(context.Background(), task, st, taskDir)
		walker.precheckShock(outputs, "")
		err := walker.err()
		if err == nil || !strings.Contains(err.Error(), "File output gone.txt: output file does not exist") || strings.Contains(err.Error(), "resolves outside") {
			t.Fatalf("err = %v, want only an \"output file does not exist\" refusal", err)
		}
		if len(st.opts) != 0 {
			t.Errorf("uploads = %d, want none", len(st.opts))
		}
	})

	t.Run("destination collision found before any upload", func(t *testing.T) {
		w := quietWorker(t)
		taskDir := filepath.Join(w.workDir, task.ID)
		staged := filepath.Join(taskStagingDir(taskDir), "out", "r.txt")
		writeOut(t, filepath.Join(taskDir, "r.txt"), "1")
		writeOut(t, staged, "2")
		st := &shockUploadStager{}
		outputs := map[string]any{
			"a": fileObj(filepath.Join(taskDir, "r.txt")),
			"b": fileObj(staged), // outside outDir: destination "r.txt" too
		}
		walker := w.newOutputStager(context.Background(), task, st, taskDir)
		walker.precheckShock(outputs, "")
		if err := walker.err(); err == nil || !strings.Contains(err.Error(), "claimed by both") {
			t.Fatalf("err = %v, want a collision", err)
		}
		if len(st.opts) != 0 {
			t.Errorf("uploads = %d, want none", len(st.opts))
		}
	})
}

// shockInStager writes each location's text to the destination path.
type shockInStager struct{ countingStager }

func (s *shockInStager) StageIn(_ context.Context, loc, dest string, _ staging.StageOptions) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dest, []byte(loc), 0o644)
}

// A shock:// File is staged in under its CWL basename (not the node id), in
// a fresh directory below the task's staging dir (never the tool's working
// directory), so two inputs with the same basename never meet. An unusable
// basename falls back to the node id. Other schemes keep the last URI
// segment, in a fresh directory below the task's staging dir too.
func TestStageRemoteInputs_ShockBasename(t *testing.T) {
	workDir := t.TempDir()
	locA := "shock://shock.example.org/node/" + shockInNode
	locB := "shock://shock.example.org/node/" + shockOutNode
	inputs := map[string]any{
		"a":    map[string]any{"class": "File", "location": locA, "basename": "reads.fq"},
		"b":    map[string]any{"class": "File", "location": locB, "basename": "reads.fq"},
		"bad":  map[string]any{"class": "File", "location": "shock://shock.example.org/node/" + "9f8e7d6c-5b4a-4321-9876-0fedcba98765", "basename": "../escape"},
		"http": map[string]any{"class": "File", "location": "http://x.example/data/file.bin", "basename": "other.bin"},
	}
	if err := stageRemoteInputs(context.Background(), &shockInStager{}, inputs, workDir, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	pa := inputs["a"].(map[string]any)["path"].(string)
	pb := inputs["b"].(map[string]any)["path"].(string)
	if filepath.Base(pa) != "reads.fq" || filepath.Base(pb) != "reads.fq" || pa == pb {
		t.Fatalf("paths = %s, %s; want two distinct reads.fq", pa, pb)
	}
	gotA, errA := os.ReadFile(pa)
	gotB, errB := os.ReadFile(pb)
	if errA != nil || errB != nil || string(gotA) != locA || string(gotB) != locB {
		t.Errorf("staged contents = %q (%v), %q (%v); want each input's own data", gotA, errA, gotB, errB)
	}
	stagingPrefix := taskStagingDir(workDir) + string(filepath.Separator)
	for _, p := range []string{pa, pb} {
		if !strings.HasPrefix(p, stagingPrefix) {
			t.Errorf("shock input staged at %s, want below %s", p, stagingPrefix)
		}
	}
	if p := inputs["bad"].(map[string]any)["path"].(string); !strings.HasPrefix(p, stagingPrefix) || filepath.Base(p) != "9f8e7d6c-5b4a-4321-9876-0fedcba98765" {
		t.Errorf("unsafe basename used: %s", p)
	}
	if p := inputs["http"].(map[string]any)["path"].(string); !strings.HasPrefix(p, stagingPrefix) || filepath.Base(p) != "file.bin" {
		t.Errorf("http input staged at %s, want the last URI segment below %s", p, stagingPrefix)
	}
}

// A shock:// secondaryFile of a primary staged from Shock lands beside it, in
// the primary's fresh directory (x.bam.bai next to x.bam, both real files, no
// co-location links), at the top level and for a File in a Directory
// listing.
func TestStageRemoteInputs_ShockSecondaryBesidePrimary(t *testing.T) {
	loc := func(node string) string { return "shock://shock.example.org/node/" + node }
	bam := func() map[string]any {
		return map[string]any{"class": "File", "location": loc(shockInNode), "basename": "x.bam",
			"secondaryFiles": []any{map[string]any{"class": "File", "location": loc(shockOutNode), "basename": "x.bam.bai"}}}
	}
	top, listed := bam(), bam()
	localDir := t.TempDir() // an accessible Directory: its listing entries are staged one by one
	inputs := map[string]any{
		"top": top,
		"d":   map[string]any{"class": "Directory", "location": "file://" + localDir, "basename": "d", "listing": []any{listed}},
	}
	workDir := filepath.Join(t.TempDir(), "task")
	if err := stageRemoteInputs(context.Background(), &shockInStager{}, inputs, workDir, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	stagingPrefix := taskStagingDir(workDir) + string(filepath.Separator)
	for name, f := range map[string]map[string]any{"top level": top, "in a listing": listed} {
		p, _ := f["path"].(string)
		sec := f["secondaryFiles"].([]any)[0].(map[string]any)
		sp, _ := sec["path"].(string)
		if filepath.Base(p) != "x.bam" || !strings.HasPrefix(p, stagingPrefix) || sp != filepath.Join(filepath.Dir(p), "x.bam.bai") {
			t.Errorf("%s: primary %s, secondary %s; want x.bam.bai beside x.bam below %s", name, p, sp, stagingPrefix)
			continue
		}
		for _, q := range []string{p, sp} {
			if fi, err := os.Lstat(q); err != nil || !fi.Mode().IsRegular() {
				t.Errorf("%s: %s is not a regular file (%v)", name, q, err)
			}
		}
		if got, err := os.ReadFile(sp); err != nil || string(got) != loc(shockOutNode) {
			t.Errorf("%s: secondary = %q (%v), want its own data", name, got, err)
		}
	}
}

// Every basename that names a local path below a reconstructed Directory
// (its listing entries, at any depth, and the Directory's own) must be a
// plain file name; otherwise stage-in fails and writes nothing outside.
func TestStageRemoteInputs_ListingBasenames(t *testing.T) {
	remote := func(base string) map[string]any {
		return map[string]any{"class": "File", "location": "shock://shock.example.org/node/" + shockInNode, "basename": base}
	}
	dir := func(base string, entries ...any) map[string]any {
		return map[string]any{"class": "Directory", "basename": base, "listing": entries}
	}
	tests := []struct {
		name    string
		input   map[string]any
		wantErr string // "" = staged
	}{
		{"plain names", dir("d", remote("x.txt"), dir("sub", remote("y.txt"))), ""},
		{"entry climbing out", dir("d", remote("../escape")), "not a plain file name"},
		{"entry with a path", dir("d", remote("a/b")), "not a plain file name"},
		{"no entry name and a location ending in /", dir("d", map[string]any{"class": "File", "location": "http://x.example/data/"}), "empty basename"},
		{"no entry name and a location ending in ..", dir("d", map[string]any{"class": "File", "location": "http://x.example/data/.."}), "not a file name"},
		{"nested Directory without a name", dir("d", dir("", remote("y.txt"))), "empty basename"},
		{"empty nested Directory without a name", dir("d", dir("")), "empty basename"},
		{"dot entry", dir("d", remote(".")), "not a file name"},
		{"dot-dot entry", dir("d", remote("..")), "not a file name"},
		{"NUL in entry", dir("d", remote("a\x00b")), "NUL"},
		{"nested Directory climbing out", dir("d", dir("../sub", remote("y.txt"))), "not a plain file name"},
		{"empty nested Directory climbing out", dir("d", dir("../empty")), "not a plain file name"},
		{"Directory's own basename", dir("..", remote("x.txt")), "not a file name"},
		{"Directory's own basename with a path", dir("a/b", remote("x.txt")), "not a plain file name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workDir := filepath.Join(t.TempDir(), "task")
			err := stageRemoteInputs(context.Background(), &shockInStager{}, map[string]any{"in": tt.input}, workDir, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				p, _ := tt.input["path"].(string)
				if _, err := os.Stat(filepath.Join(p, "sub", "y.txt")); err != nil {
					t.Errorf("nested entry not staged: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			for _, p := range []string{"escape", "sub", "empty"} {
				if _, err := os.Lstat(filepath.Join(filepath.Dir(workDir), p)); err == nil {
					t.Errorf("%s written outside the staging dir", p)
				}
			}
		})
	}
}

// A remote File listing entry without a basename is named after the last
// path segment of its location (no query), as a local entry is named after
// its path.
func TestStageRemoteInputs_ListingEntryWithoutBasename(t *testing.T) {
	locShock := "shock://shock.example.org/node/" + shockInNode + "?download"
	locHTTP := "http://x.example/data/file.bin?sig=abc"
	inputs := map[string]any{"d": map[string]any{"class": "Directory", "basename": "d", "listing": []any{
		map[string]any{"class": "File", "location": locShock},
		map[string]any{"class": "File", "location": locHTTP},
	}}}
	workDir := filepath.Join(t.TempDir(), "task")
	if err := stageRemoteInputs(context.Background(), &shockInStager{}, inputs, workDir, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	d, _ := inputs["d"].(map[string]any)["path"].(string)
	for name, want := range map[string]string{shockInNode: locShock, "file.bin": locHTTP} {
		if got, err := os.ReadFile(filepath.Join(d, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q (%v), want %q", name, got, err, want)
		}
	}
}

// A consumer stages a Directory a Shock upload left: no path or location,
// a listing of shock:// Files, a nested Directory, an empty Directory; and a
// top-level empty Directory (an empty listing, no location) becomes an empty
// local directory.
func TestStageRemoteInputs_ListingOnlyDirectory(t *testing.T) {
	loc := func(node string) string { return "shock://shock.example.org/node/" + node }
	inputs := map[string]any{
		"d": map[string]any{"class": "Directory", "basename": "results", "listing": []any{
			map[string]any{"class": "File", "basename": "a.txt", "location": loc(shockInNode)},
			map[string]any{"class": "Directory", "basename": "sub", "listing": []any{
				map[string]any{"class": "File", "basename": "b.txt", "location": loc(shockOutNode)},
			}},
			map[string]any{"class": "Directory", "basename": "empty", "listing": []any{}},
		}},
		"e": map[string]any{"class": "Directory", "basename": "nothing", "listing": []any{}},
	}
	workDir := filepath.Join(t.TempDir(), "task")
	if err := stageRemoteInputs(context.Background(), &shockInStager{}, inputs, workDir, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	d, _ := inputs["d"].(map[string]any)["path"].(string)
	if d == "" || !strings.HasPrefix(d, taskStagingDir(workDir)) {
		t.Fatalf("directory staged at %q, want below the staging dir", d)
	}
	for rel, want := range map[string]string{"a.txt": loc(shockInNode), "sub/b.txt": loc(shockOutNode)} {
		got, err := os.ReadFile(filepath.Join(d, rel))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q (%v), want %q", rel, got, err, want)
		}
	}
	if fi, err := os.Stat(filepath.Join(d, "empty")); err != nil || !fi.IsDir() {
		t.Errorf("nested empty directory: %v", err)
	}
	e, _ := inputs["e"].(map[string]any)["path"].(string)
	entries, err := os.ReadDir(e)
	if e == "" || err != nil || len(entries) != 0 {
		t.Errorf("empty Directory staged at %q (%v, %d entries), want an empty directory", e, err, len(entries))
	}
}

// A tool with a globbed Directory output (no listing asked for) under a
// shock:// destination, through the worker's CWL path: the worker lists the
// directory, uploads its files under their relative paths, and reports a
// Directory with a listing of shock:// Files (an empty sub-directory kept)
// and no local path.
func TestExecuteTask_ShockGlobbedDirectoryOutput(t *testing.T) {
	f, host := newWorkerFakeShock(t, "")
	w := newCWLTestWorker(t, "", io.Discard)
	w.containerRuntime = "none"
	w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true})
	task := &model.Task{
		ID: "task_shock_dir", SubmissionID: "sub_1", StepID: "s1", Job: map[string]any{},
		Tool: map[string]any{
			"class": "CommandLineTool", "cwlVersion": "v1.2",
			"baseCommand": []any{"sh", "-c", "mkdir -p res/sub res/empty && echo a > res/a.txt && echo b > res/sub/b.txt"},
			"inputs":      map[string]any{},
			"outputs": map[string]any{
				"d": map[string]any{"type": "Directory", "outputBinding": map[string]any{"glob": "res"}},
			},
		},
		RuntimeHints: &model.RuntimeHints{OutputDestination: "shock://" + host, StagerOverrides: shockCred()},
	}

	res := runCWLTask(t, w, task)
	if res.State != model.TaskStateSuccess {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	d, _ := res.Outputs["d"].(map[string]any)
	for _, k := range []string{"path", "location"} {
		if _, ok := d[k]; ok {
			t.Errorf("Directory keeps %s: %v", k, d)
		}
	}
	names := map[string]map[string]any{}
	listing, _ := d["listing"].([]any)
	for _, e := range listing {
		m, _ := e.(map[string]any)
		name, _ := m["basename"].(string)
		names[name] = m
	}
	if a := names["a.txt"]; a == nil || !strings.HasPrefix(fmt.Sprint(a["location"]), "shock://"+host+"/node/") {
		t.Errorf("a.txt entry = %v", a)
	}
	if e := names["empty"]; e == nil || e["class"] != "Directory" {
		t.Errorf("empty entry = %v", e)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.byRel["res/a.txt"] != "a\n" || f.byRel["res/sub/b.txt"] != "b\n" || len(f.byRel) != 2 {
		t.Errorf("uploads by relpath = %v", f.byRel)
	}
}
