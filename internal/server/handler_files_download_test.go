package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

func dlToken(user string) string {
	return "un=" + user + "|tokenid=t-" + user + "|expiry=4102444800|sig=x"
}

// dlGet requests a download of location (with submissionID when set) as
// the user of token ("" = anonymous).
func dlGet(t *testing.T, srv *Server, location, submissionID, token string) *httptest.ResponseRecorder {
	t.Helper()
	q := "?location=" + url.QueryEscape(location)
	if submissionID != "" {
		q += "&submission_id=" + url.QueryEscape(submissionID)
	}
	req := httptest.NewRequest("GET", "/api/v1/files/download"+q, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

// dlUpload uploads content as the user of token and returns its location.
func dlUpload(t *testing.T, srv *Server, name, content, token string) string {
	t.Helper()
	body, contentType := buildMultipartUpload(t, name, []byte(content))
	req := httptest.NewRequest("POST", "/api/v1/files", body)
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", w.Code, w.Body.String())
	}
	var env envelope
	var data map[string]any
	if json.Unmarshal(w.Body.Bytes(), &env) != nil || json.Unmarshal(env.Data, &data) != nil {
		t.Fatalf("upload answer: %s", w.Body.String())
	}
	return data["location"].(string)
}

func dlWrite(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// dlTaskID returns a task id of the scheduler's form ending in hex.
func dlTaskID(hex string) string {
	return "task_00000000-0000-4000-8000-" + strings.Repeat("0", 12-len(hex)) + hex
}

func dlFile(p string) map[string]any {
	return map[string]any{"class": "File", "location": "file://" + p}
}

// The download route serves an admin anything below the download
// directories, and anyone else only their own uploads and the outputs of a
// submission they may read, inside that submission's task directories.
func TestDownloadFile_PerCaller(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	uploads := filepath.Join(base, "uploads")
	stage := filepath.Join(base, "stage")
	adminCfg := NewAdminConfig(nil, "GOWE_TEST_ADMINS_UNSET_VAR", "")
	adminCfg.WithCLIAdmins([]string{"admin"})
	srv, st := testServerWithStore(WithAdminConfig(adminCfg), WithFileUploadConfig(&FileUploadConfig{
		Enabled: true, Backend: "local", MaxSize: 1 << 20, TempDir: t.TempDir(),
		Local:               LocalUploadConfig{Dir: uploads},
		AllowedDownloadDirs: []string{uploads, stage},
	}))
	alice, bob, admin := dlToken("alice"), dlToken("bob"), dlToken("admin")
	tA1, tA2, tB1, tC1 := dlTaskID("a1"), dlTaskID("a2"), dlTaskID("b1"), dlTaskID("c1")
	tE1, tF1 := dlTaskID("e1"), dlTaskID("f1")

	aliceUp := dlUpload(t, srv, "a.txt", "alice-upload", alice)
	bobUp := dlUpload(t, srv, "b.txt", "bob-upload", bob)
	anonUp := dlUpload(t, srv, "n.txt", "anon-upload", "")
	for _, p := range []string{uploads, filepath.Dir(strings.TrimPrefix(aliceUp, "file://"))} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, want mode 0700", p, err)
		}
	}

	// Task directories in the stage-out directory.
	out := dlWrite(t, filepath.Join(stage, tA1, "out.txt"), "alice-out")
	outDir := filepath.Join(stage, tA1, "res")
	deep := dlWrite(t, filepath.Join(outDir, "sub", "deep.txt"), "alice-deep")
	notOut := dlWrite(t, filepath.Join(stage, tA1, "work.log"), "alice-log")
	childOut := dlWrite(t, filepath.Join(stage, tC1, "c.txt"), "child-out")
	bobOut := dlWrite(t, filepath.Join(stage, tB1, "secret.txt"), "bob-secret")
	// Outputs of earlier submissions (alice's, bob's) passed through.
	earlierOut := dlWrite(t, filepath.Join(stage, tE1, "e.txt"), "alice-earlier")
	bobEarlier := dlWrite(t, filepath.Join(stage, tF1, "f.txt"), "bob-earlier")
	if err := os.Symlink(bobOut, filepath.Join(outDir, "link.txt")); err != nil {
		t.Fatal(err)
	}

	// Links named like a task directory of the tree, inside another task
	// directory of the tree (not itself a download directory).
	work := filepath.Join(base, "work")
	linkDir := filepath.Join(work, tA2, "x")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stageLink, upLink := filepath.Join(linkDir, tA1+"_tmp"), filepath.Join(linkDir, tA1+"_output")
	if err := os.Symlink(stage, stageLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(uploads, upLink); err != nil {
		t.Fatal(err)
	}
	bobUpRel, _ := filepath.Rel(uploads, strings.TrimPrefix(bobUp, "file://"))
	// The same, with the task's own directory in a download directory.
	stageLink2 := filepath.Join(stage, tA1, tA1+"_tmp")
	if err := os.Symlink(stage, stageLink2); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	seed := func(id, owner, parentTask string, outputs map[string]any, taskIDs ...string) {
		t.Helper()
		if err := st.CreateSubmission(ctx, &model.Submission{
			ID: id, WorkflowID: "wf_x", WorkflowName: "x", State: model.SubmissionStateCompleted,
			SubmittedBy: owner, ParentTaskID: parentTask, Inputs: map[string]any{}, Outputs: outputs,
			Labels: map[string]string{}, CreatedAt: now, CompletedAt: &now,
		}); err != nil {
			t.Fatal(err)
		}
		for _, tid := range taskIDs {
			exec := model.ExecutorTypeWorker
			if strings.HasPrefix(tid, "task_proxy") {
				exec = model.ExecutorTypeSubworkflow
			}
			if err := st.CreateTask(ctx, &model.Task{
				ID: tid, SubmissionID: id, StepID: "s", State: model.TaskStateSuccess, ExecutorType: exec,
				Inputs: map[string]any{}, Outputs: map[string]any{}, Job: map[string]any{}, ScatterIndex: -1,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	seed("sub_a", "alice", "", map[string]any{
		"out":   dlFile(out),
		"res":   map[string]any{"class": "Directory", "location": "file://" + outDir},
		"child": dlFile(childOut),
		// An output naming another user's file is not a grant.
		"foreign":    dlFile(bobOut),
		"stage_link": map[string]any{"class": "Directory", "location": "file://" + stageLink},
		"up_link":    map[string]any{"class": "Directory", "location": "file://" + upLink},
		"own_link":   map[string]any{"class": "Directory", "location": "file://" + stageLink2},
	}, tA1, tA2, "task_proxy_a")
	seed("sub_c", "alice", "task_proxy_a", map[string]any{"c": dlFile(childOut)}, tC1)
	seed("sub_b", "bob", "", map[string]any{"secret": dlFile(bobOut)}, tB1)
	seed("sub_e", "alice", "", map[string]any{"e": dlFile(earlierOut)}, tE1)
	seed("sub_f", "bob", "", map[string]any{"f": dlFile(bobEarlier)}, tF1)
	seed("sub_later", "alice", "", map[string]any{"e": dlFile(earlierOut), "f": dlFile(bobEarlier)})
	seed("sub_n", model.AnonymousUser.Username, "", map[string]any{"foreign": dlFile(bobOut)}, "task_n1")

	tests := []struct {
		name, location, sub, token string
		want                       int
		body                       string
	}{
		{"own upload", aliceUp, "", alice, 200, "alice-upload"},
		{"own upload folder listed", "file://" + filepath.Dir(strings.TrimPrefix(aliceUp, "file://")), "", alice, 200, "a.txt"},
		{"another user's upload", bobUp, "", alice, 403, ""},
		{"the upload directory", "file://" + uploads, "", alice, 403, ""},
		{"anonymous: own upload", anonUp, "", "", 200, "anon-upload"},
		{"anonymous: another user's upload", aliceUp, "", "", 403, ""},
		{"admin: any upload", bobUp, "", admin, 200, "bob-upload"},
		{"admin: lists a download dir", "file://" + stage, "", admin, 200, tB1},

		{"output file", "file://" + out, "sub_a", alice, 200, "alice-out"},
		{"output without the submission", "file://" + out, "", alice, 403, ""},
		{"output named with another user's submission", "file://" + out, "sub_b", alice, 403, ""},
		{"another user's output, own submission named", "file://" + out, "sub_a", bob, 403, ""},
		{"output directory listed", "file://" + outDir, "sub_a", alice, 200, `"basename":"sub"`},
		{"below an output directory", "file://" + deep, "sub_a", alice, 200, "alice-deep"},
		{"subdirectory of an output directory listed", "file://" + filepath.Dir(deep), "sub_a", alice, 200, "deep.txt"},
		{"task directory is not an output", "file://" + filepath.Dir(out), "sub_a", alice, 403, ""},
		{"task file that is not an output", "file://" + notOut, "sub_a", alice, 403, ""},
		{"output of a child submission", "file://" + childOut, "sub_a", alice, 200, "child-out"},
		{"output naming another task's file", "file://" + bobOut, "sub_a", alice, 403, ""},
		{"anonymous: output naming another task's file", "file://" + bobOut, "sub_n", "", 403, ""},
		{"link out of the task directory", "file://" + filepath.Join(outDir, "link.txt"), "sub_a", alice, 403, ""},
		{"dot-dot out of an output directory", "file://" + outDir + "/../../" + tB1 + "/secret.txt", "sub_a", alice, 403, ""},
		{"owner", "file://" + bobOut, "sub_b", bob, 200, "bob-secret"},
		{"output from the caller's earlier submission", "file://" + earlierOut, "sub_later", alice, 200, "alice-earlier"},
		{"output from another user's earlier submission", "file://" + bobEarlier, "sub_later", alice, 403, ""},
		{"missing output file", "file://" + filepath.Join(outDir, "nope.txt"), "sub_a", alice, 404, ""},
		{"link named like a task directory: listing", "file://" + stageLink, "sub_a", alice, 403, ""},
		{"link named like a task directory: file", "file://" + filepath.Join(stageLink, tB1, "secret.txt"), "sub_a", alice, 403, ""},
		{"link named like a task directory: upload listing", "file://" + upLink, "sub_a", alice, 403, ""},
		{"link named like a task directory: upload file", "file://" + filepath.Join(upLink, bobUpRel), "sub_a", alice, 403, ""},
		{"link named like a task directory in a download dir: listing", "file://" + stageLink2, "sub_a", alice, 403, ""},
		{"link named like a task directory in a download dir: file", "file://" + filepath.Join(stageLink2, tB1, "secret.txt"), "sub_a", alice, 403, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := dlGet(t, srv, tt.location, tt.sub, tt.token)
			if w.Code != tt.want {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tt.want, w.Body.String())
			}
			if tt.body != "" && !strings.Contains(w.Body.String(), tt.body) {
				t.Errorf("body = %q, want it to contain %q", w.Body.String(), tt.body)
			}
			if tt.want != 200 && strings.Contains(w.Body.String(), "secret") {
				t.Errorf("refused answer carries content: %s", w.Body.String())
			}
		})
	}
}

// An upload directory configured as a symlink to a private directory works;
// one that cannot be used is reported by PrepareLocalUploadDir (start-up).
func TestPrepareLocalUploadDir(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := PrepareLocalUploadDir(link); err != nil {
		t.Errorf("symlinked directory: %v", err)
	}
	if err := PrepareLocalUploadDir(filepath.Join(base, "new", "uploads")); err != nil {
		t.Errorf("missing directory: %v", err)
	}
	file := dlWrite(t, filepath.Join(base, "file"), "x")
	if err := PrepareLocalUploadDir(file); err == nil {
		t.Error("a regular file was accepted")
	}

	srv, _ := testServerWithStore(WithFileUploadConfig(&FileUploadConfig{
		Enabled: true, Backend: "local", MaxSize: 1 << 20, TempDir: t.TempDir(),
		Local:               LocalUploadConfig{Dir: link},
		AllowedDownloadDirs: []string{link},
	}))
	loc := dlUpload(t, srv, "a.txt", "content", dlToken("alice"))
	if w := dlGet(t, srv, loc, "", dlToken("alice")); w.Code != 200 || w.Body.String() != "content" {
		t.Errorf("download of own upload: %d %s", w.Code, w.Body.String())
	}
}

// countingStore counts the task-list reads of the download check.
type countingStore struct {
	store.Store
	lists int
	gets  int
}

func (c *countingStore) GetTask(ctx context.Context, id string) (*model.Task, error) {
	c.gets++
	return c.Store.GetTask(ctx, id)
}

func (c *countingStore) ListTasksBySubmission(ctx context.Context, id string) ([]*model.Task, error) {
	c.lists++
	return c.Store.ListTasksBySubmission(ctx, id)
}

// The download check of a child submission's output reads the task named by
// the path and its ancestors, not every task of the tree.
func TestDownloadFile_ChildOutputLookup(t *testing.T) {
	ctx := context.Background()
	stage := t.TempDir()
	srv, st := testServerWithStore(WithFileUploadConfig(&FileUploadConfig{
		Enabled: true, Backend: "local", MaxSize: 1 << 20, AllowedDownloadDirs: []string{stage},
	}))
	now := time.Now().UTC()
	mkSub := func(id, parent string, outputs map[string]any) {
		if err := st.CreateSubmission(ctx, &model.Submission{
			ID: id, WorkflowID: "wf_x", WorkflowName: "x", State: model.SubmissionStateCompleted,
			SubmittedBy: "alice", ParentTaskID: parent, Inputs: map[string]any{}, Outputs: outputs,
			Labels: map[string]string{}, CreatedAt: now, CompletedAt: &now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	mkTask := func(id, sub string, exec model.ExecutorType) {
		if err := st.CreateTask(ctx, &model.Task{
			ID: id, SubmissionID: sub, StepID: "s", State: model.TaskStateSuccess, ExecutorType: exec,
			Inputs: map[string]any{}, Outputs: map[string]any{}, Job: map[string]any{}, ScatterIndex: -1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	const n = 8
	var outs []any
	for i := range n {
		outs = append(outs, dlFile(dlWrite(t, filepath.Join(stage, dlTaskID(fmt.Sprintf("c%d", i)), "c.txt"), fmt.Sprint("child-", i))))
	}
	mkSub("sub_top", "", map[string]any{"cs": outs})
	for i := range n {
		proxy, child := fmt.Sprintf("task_proxy%d", i), fmt.Sprintf("sub_c%d", i)
		mkTask(proxy, "sub_top", model.ExecutorTypeSubworkflow)
		mkSub(child, proxy, map[string]any{})
		mkTask(dlTaskID(fmt.Sprintf("c%d", i)), child, model.ExecutorTypeWorker)
	}
	cs := &countingStore{Store: st}
	srv.store = cs
	loc := outs[n-1].(map[string]any)["location"].(string)
	if w := dlGet(t, srv, loc, "sub_top", dlToken("alice")); w.Code != 200 || w.Body.String() != fmt.Sprint("child-", n-1) {
		t.Fatalf("download: %d %s", w.Code, w.Body.String())
	}
	// The submission named and the child's submission.
	if cs.lists > 2 {
		t.Errorf("%d task-list reads, want at most 2", cs.lists)
	}
}

// The download check looks up at most a bounded number of path components
// per request, and only components that can be task ids.
func TestDownloadFile_TaskLookupBound(t *testing.T) {
	ctx := context.Background()
	stage := t.TempDir()
	srv, st := testServerWithStore(WithFileUploadConfig(&FileUploadConfig{
		Enabled: true, Backend: "local", MaxSize: 1 << 20, AllowedDownloadDirs: []string{stage},
	}))
	now := time.Now().UTC()
	tid := dlTaskID("a1")
	var parts []string
	for i := range 12 {
		parts = append(parts, dlTaskID(fmt.Sprintf("f%d", i)))
	}
	for i := range 50 {
		parts = append(parts, fmt.Sprintf("task_x%d", i))
	}
	// Components named like task ids above the real task directory.
	deep := dlWrite(t, filepath.Join(append(append([]string{stage}, parts[:12]...), tid, "o.txt")...), "deep")
	shallow := dlWrite(t, filepath.Join(stage, tid, "o.txt"), "shallow")
	nonID := dlWrite(t, filepath.Join(append(append([]string{stage}, parts[12:]...), tid, "o.txt")...), "non-id")
	if err := st.CreateSubmission(ctx, &model.Submission{
		ID: "sub_l", WorkflowID: "wf_x", WorkflowName: "x", State: model.SubmissionStateCompleted,
		SubmittedBy: "alice", Inputs: map[string]any{},
		Outputs: map[string]any{"d": dlFile(deep), "s": dlFile(shallow), "n": dlFile(nonID)},
		Labels:  map[string]string{}, CreatedAt: now, CompletedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	// The task directory belongs to an earlier submission of the caller,
	// so the submission named holds no task and every candidate is looked up.
	if err := st.CreateSubmission(ctx, &model.Submission{
		ID: "sub_e", WorkflowID: "wf_x", WorkflowName: "x", State: model.SubmissionStateCompleted,
		SubmittedBy: "alice", Inputs: map[string]any{}, Outputs: map[string]any{},
		Labels: map[string]string{}, CreatedAt: now, CompletedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTask(ctx, &model.Task{
		ID: tid, SubmissionID: "sub_e", StepID: "s", State: model.TaskStateSuccess, ExecutorType: model.ExecutorTypeWorker,
		Inputs: map[string]any{}, Outputs: map[string]any{}, Job: map[string]any{}, ScatterIndex: -1,
	}); err != nil {
		t.Fatal(err)
	}
	cs := &countingStore{Store: st}
	srv.store = cs
	for _, tt := range []struct {
		name, path string
		want       int
		maxGets    int
	}{
		{"shallow", shallow, 200, 1},
		{"components that cannot be task ids", nonID, 200, 1},
		{"many task-id components", deep, 403, maxTaskLookups},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cs.gets = 0
			w := dlGet(t, srv, "file://"+tt.path, "sub_l", dlToken("alice"))
			if w.Code != tt.want {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tt.want, w.Body.String())
			}
			if cs.gets > tt.maxGets {
				t.Errorf("%d task reads, want at most %d", cs.gets, tt.maxGets)
			}
		})
	}
}
