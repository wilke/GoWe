package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/config"
	"github.com/me/gowe/internal/groupacl"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// storage_token on POST /api/v1/submissions: a service identity's own Shock
// secret bound to one Shock host (storage_host), accepted only from a
// service identity, never returned or logged.

const (
	storageAPIToken = "shocksvc_api-test-secret-0123"
	storageAPIHost  = "shock.example.org"
	storageAPIDest  = "shock://" + storageAPIHost
)

// storageAPIServer is a server with "admin" as CLI admin, anonymous access
// on, and its log (DEBUG and up) in the returned buffer.
func storageAPIServer(t *testing.T, opts ...Option) (*Server, store.Store, *bytes.Buffer) {
	t.Helper()
	st := testAuthStore(t)
	adminCfg := NewAdminConfig(st, "GOWE_TEST_ADMINS_UNSET_VAR", "")
	adminCfg.WithCLIAdmins([]string{"admin"})
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv := New(config.DefaultServerConfig(), st, nil, logger, append([]Option{
		WithAnonymousConfig(&AnonymousConfig{Enabled: true, AllowedExecutors: []model.ExecutorType{model.ExecutorTypeLocal, model.ExecutorTypeWorker}}),
		WithAdminConfig(adminCfg)}, opts...)...)
	return srv, st, logs
}

// svcGroupPolicy is a live worker-group policy whose rule for group lists
// the service identity of svcTestName (a service identity uses only such
// groups) and the user of userAuthToken.
func svcGroupPolicy(t *testing.T, group string) *groupacl.Policy {
	t.Helper()
	ctx := context.Background()
	st := testAuthStore(t)
	if err := st.UpsertWorkerGroupPolicy(ctx, &model.WorkerGroupPolicy{Group: group, Users: []string{model.ServiceUsername(svcTestName), "tester"}}); err != nil {
		t.Fatal(err)
	}
	p := groupacl.New()
	if err := p.Reload(ctx, st); err != nil {
		t.Fatal(err)
	}
	return p
}

// registerStorageWorkflow registers gpDoc("") as the service identity and
// returns its id.
func registerStorageWorkflow(t *testing.T, srv *Server, svcRaw string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"name": "storage-wf", "cwl": gpDoc("")})
	w, env := doPostAs(t, srv, "/api/v1/workflows", string(body), svcRaw)
	if w.Code != http.StatusCreated {
		t.Fatalf("register workflow: %d %s", w.Code, w.Body.String())
	}
	var wf struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(env.Data, &wf); err != nil || wf.ID == "" {
		t.Fatalf("register answer: %v %s", err, env.Data)
	}
	return wf.ID
}

func TestCreateSubmission_StorageToken(t *testing.T) {
	ptr := func(s string) *string { return &s }
	tests := []struct {
		name        string
		caller      string  // "service", "user", "anonymous"
		storage     *string // nil = field absent
		host        *string // nil = storageAPIHost when storage is set, else absent
		omitHost    bool    // send no storage_host even with a storage token
		dest        string
		wantCode    int
		wantMsg     string // substring of the error message
		wantEcho    bool   // storage_credential: true in the answer
		wantStored  string // StorageToken of the stored submission
		wantHost    string // StorageHost of the stored submission
		wantNoEchoK bool   // the answer has no storage_credential key
	}{
		{name: "service, storage token, shock destination", caller: "service", storage: ptr(storageAPIToken), dest: storageAPIDest,
			wantCode: http.StatusCreated, wantEcho: true, wantStored: storageAPIToken, wantHost: storageAPIHost},
		{name: "service, storage token, no destination", caller: "service", storage: ptr(storageAPIToken),
			wantCode: http.StatusCreated, wantEcho: true, wantStored: storageAPIToken, wantHost: storageAPIHost},
		{name: "service, storage host normalised (case, default port)", caller: "service", storage: ptr(storageAPIToken), host: ptr("SHOCK.Example.org:443"),
			dest: storageAPIDest, wantCode: http.StatusCreated, wantEcho: true, wantStored: storageAPIToken, wantHost: storageAPIHost},
		{name: "service, storage host with a port", caller: "service", storage: ptr(storageAPIToken), host: ptr("shock.example.org:7445"),
			dest: "shock://shock.example.org:7445", wantCode: http.StatusCreated, wantEcho: true, wantStored: storageAPIToken, wantHost: "shock.example.org:7445"},
		{name: "service, storage token without storage_host", caller: "service", storage: ptr(storageAPIToken), omitHost: true, dest: storageAPIDest,
			wantCode: http.StatusBadRequest, wantMsg: model.StorageHostRequired},
		{name: "service, storage token, empty storage_host", caller: "service", storage: ptr(storageAPIToken), host: ptr(""), dest: storageAPIDest,
			wantCode: http.StatusBadRequest, wantMsg: model.StorageHostRequired},
		{name: "service, storage_host without storage token", caller: "service", host: ptr(storageAPIHost),
			wantCode: http.StatusBadRequest, wantMsg: model.StorageHostWithoutToken},
		{name: "service, invalid storage_host", caller: "service", storage: ptr(storageAPIToken), host: ptr("shock.example.org/node"),
			wantCode: http.StatusBadRequest, wantMsg: "storage_host"},
		{name: "service, non-ASCII storage_host", caller: "service", storage: ptr(storageAPIToken), host: ptr("shöck.example.org"),
			wantCode: http.StatusBadRequest, wantMsg: "storage_host"},
		{name: "service, shock destination on another host", caller: "service", storage: ptr(storageAPIToken), dest: "shock://other.example.org",
			wantCode: http.StatusBadRequest, wantMsg: `bound to "` + storageAPIHost + `"`},
		{name: "service, shock destination on another port", caller: "service", storage: ptr(storageAPIToken), dest: "shock://shock.example.org:7445",
			wantCode: http.StatusBadRequest, wantMsg: "storage_host"},
		{name: "service, no storage token, shock destination", caller: "service", dest: storageAPIDest,
			wantCode: http.StatusForbidden, wantMsg: "storage_token"},
		{name: "service, no storage token, no destination (unchanged)", caller: "service",
			wantCode: http.StatusCreated, wantNoEchoK: true},
		{name: "service, storage token too short", caller: "service", storage: ptr("short"), dest: storageAPIDest,
			wantCode: http.StatusBadRequest, wantMsg: "8 to 4096"},
		{name: "service, storage token too long", caller: "service", storage: ptr(strings.Repeat("x", model.MaxStorageTokenLen+1)),
			wantCode: http.StatusBadRequest, wantMsg: "8 to 4096"},
		{name: "service, storage token with white space", caller: "service", storage: ptr("shocksvc_with space-inside"),
			wantCode: http.StatusBadRequest, wantMsg: "printable ASCII"},
		{name: "service, storage token that looks encrypted", caller: "service", storage: ptr("enc:v2:QUFBQUFBQUFBQUFB"),
			wantCode: http.StatusBadRequest, wantMsg: "must not start with"},
		{name: "service, empty storage token", caller: "service", storage: ptr(""),
			wantCode: http.StatusBadRequest, wantMsg: "storage_token"},
		{name: "user, storage token", caller: "user", storage: ptr(storageAPIToken), dest: storageAPIDest,
			wantCode: http.StatusForbidden, wantMsg: model.StorageTokenServiceOnly},
		{name: "user, empty storage token", caller: "user", storage: ptr(""),
			wantCode: http.StatusForbidden, wantMsg: model.StorageTokenServiceOnly},
		{name: "anonymous, storage token", caller: "anonymous", storage: ptr(storageAPIToken),
			wantCode: http.StatusForbidden, wantMsg: model.StorageTokenServiceOnly},
		{name: "user, shock destination, no storage token (unchanged)", caller: "user", dest: storageAPIDest,
			wantCode: http.StatusCreated, wantNoEchoK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, st, logs := storageAPIServer(t)
			svcRaw, _ := mintServiceToken(t, st, svcTestName, nil)
			wfID := registerStorageWorkflow(t, srv, svcRaw)

			req := map[string]any{"workflow_id": wfID, "inputs": map[string]any{}}
			if tt.storage != nil {
				req["storage_token"] = *tt.storage
				if !tt.omitHost {
					req["storage_host"] = storageAPIHost
				}
			}
			if tt.host != nil {
				req["storage_host"] = *tt.host
			}
			if tt.dest != "" {
				req["output_destination"] = tt.dest
			}
			body, _ := json.Marshal(req)
			var w *httptest.ResponseRecorder
			var env envelope
			switch tt.caller {
			case "service":
				w, env = doPostAs(t, srv, "/api/v1/submissions", string(body), svcRaw)
			case "user":
				w, env = doPostAs(t, srv, "/api/v1/submissions", string(body), userAuthToken)
			default:
				w, env = doPost(t, srv, "/api/v1/submissions", string(body))
			}
			if w.Code != tt.wantCode {
				t.Fatalf("status %d, want %d: %s", w.Code, tt.wantCode, w.Body.String())
			}
			if tt.storage != nil && len(*tt.storage) >= model.MinStorageTokenLen {
				if strings.Contains(w.Body.String(), *tt.storage) {
					t.Errorf("the answer contains the storage token: %s", w.Body.String())
				}
				if strings.Contains(logs.String(), *tt.storage) {
					t.Errorf("the server log contains the storage token:\n%s", logs.String())
				}
			}
			if tt.wantMsg != "" {
				if env.Error == nil || !strings.Contains(env.Error.Message, tt.wantMsg) {
					t.Errorf("error = %+v, want it to contain %q", env.Error, tt.wantMsg)
				}
				return
			}
			var data map[string]any
			if err := json.Unmarshal(env.Data, &data); err != nil {
				t.Fatal(err)
			}
			echo, has := data["storage_credential"]
			if tt.wantEcho && echo != true {
				t.Errorf("storage_credential = %v, want true", echo)
			}
			if tt.wantNoEchoK && has {
				t.Errorf("storage_credential present without a storage token: %v", echo)
			}
			id, _ := data["id"].(string)
			stored, err := st.GetSubmission(context.Background(), id)
			if err != nil || stored == nil {
				t.Fatalf("stored submission: %v %v", stored, err)
			}
			if stored.StorageToken != tt.wantStored {
				t.Errorf("stored storage token set = %v, want %v", stored.StorageToken != "", tt.wantStored != "")
			}
			if stored.StorageHost != tt.wantHost {
				t.Errorf("stored storage host = %q, want %q", stored.StorageHost, tt.wantHost)
			}
			if stored.UserToken != "" && tt.caller == "service" {
				t.Error("a service submission stored a user token")
			}

			// GET (owner) never shows it either.
			if tt.caller == "service" {
				gw, _ := doGetAs(t, srv, "/api/v1/submissions/"+id, svcRaw)
				if gw.Code != http.StatusOK || strings.Contains(gw.Body.String(), storageAPIToken) {
					t.Errorf("GET submission: %d, leaks: %v", gw.Code, strings.Contains(gw.Body.String(), storageAPIToken))
				}
				lw, _ := doGetAs(t, srv, "/api/v1/submissions/", svcRaw)
				if lw.Code != http.StatusOK || strings.Contains(lw.Body.String(), storageAPIToken) {
					t.Errorf("list submissions: %d, leaks: %v", lw.Code, strings.Contains(lw.Body.String(), storageAPIToken))
				}
			}
		})
	}
}

// A service workflow (gowe:Service) submitted with a storage_token is
// refused with 400; without one it is not refused for that reason.
func TestCreateSubmission_ServiceWorkflowRefusesStorageToken(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := storageAPIServer(t)
	svcRaw, _ := mintServiceToken(t, st, svcTestName, nil)
	now := time.Now().UTC()
	wf := &model.Workflow{ID: "wf_svc_storage", Name: "svc-storage", Class: "Workflow", CreatedAt: now, UpdatedAt: now,
		Steps: []model.Step{{ID: "s", Hints: &model.StepHints{WorkerGroup: "llm", DockerImage: "vllm.sif",
			Service: &model.ServiceSpec{PortInput: "port"}}}}}
	if err := st.CreateWorkflow(ctx, wf); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"workflow_id": wf.ID, "inputs": map[string]any{"port": 8000},
		"storage_token": storageAPIToken, "storage_host": storageAPIHost})
	w, env := doPostAs(t, srv, "/api/v1/submissions", string(body), svcRaw)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", w.Code, w.Body.String())
	}
	if env.Error == nil || env.Error.Message != model.ServiceStorageCredentialRefused {
		t.Errorf("error = %+v, want %q", env.Error, model.ServiceStorageCredentialRefused)
	}
	if strings.Contains(w.Body.String(), storageAPIToken) {
		t.Errorf("the answer contains the storage token: %s", w.Body.String())
	}
	subs, _, err := st.ListSubmissions(ctx, model.ListOptions{})
	if err != nil || len(subs) != 0 {
		t.Errorf("submissions stored: %d (%v), want none", len(subs), err)
	}
}

// The secrets purge route clears the storage token (and its host) of a
// submission whose only secret it is, and of its descendants, with the
// tasks' copies; a retry of the purged submission is refused with a 409
// that names the storage credential.
func TestDeleteSubmissionSecrets_StorageToken(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := storageAPIServer(t)
	svcRaw, _ := mintServiceToken(t, st, svcTestName, nil)
	wfID := registerStorageWorkflow(t, srv, svcRaw)

	body, _ := json.Marshal(map[string]any{"workflow_id": wfID, "inputs": map[string]any{},
		"storage_token": storageAPIToken, "storage_host": storageAPIHost, "output_destination": storageAPIDest})
	w, env := doPostAs(t, srv, "/api/v1/submissions", string(body), svcRaw)
	if w.Code != http.StatusCreated {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(env.Data, &created)

	// A worker task with the credential, a sub-workflow proxy and its child
	// (which inherited the token).
	now := time.Now().UTC()
	task := &model.Task{ID: "task_st_w", SubmissionID: created.ID, StepID: "s", State: model.TaskStateSuccess,
		ExecutorType: model.ExecutorTypeWorker, Inputs: map[string]any{}, Outputs: map[string]any{}, ScatterIndex: -1, CreatedAt: now,
		RuntimeHints: &model.RuntimeHints{StagerOverrides: &model.StagerOverrides{StorageCredential: storageAPIToken, StorageCredentialHost: storageAPIHost}}}
	proxy := &model.Task{ID: "task_st_proxy", SubmissionID: created.ID, StepID: "sub", State: model.TaskStateSuccess,
		ExecutorType: model.ExecutorTypeSubworkflow, Inputs: map[string]any{}, Outputs: map[string]any{}, ScatterIndex: -1, CreatedAt: now}
	for _, tk := range []*model.Task{task, proxy} {
		if err := st.CreateTask(ctx, tk); err != nil {
			t.Fatalf("create task %s: %v", tk.ID, err)
		}
	}
	child := &model.Submission{ID: "sub_st_child", WorkflowID: wfID, WorkflowName: "storage-wf", State: model.SubmissionStateCompleted,
		Inputs: map[string]any{}, Outputs: map[string]any{}, Labels: map[string]string{}, SubmittedBy: svcTestUser,
		ParentTaskID: proxy.ID, StorageToken: storageAPIToken, StorageHost: storageAPIHost, CreatedAt: now}
	if err := st.CreateSubmission(ctx, child); err != nil {
		t.Fatal(err)
	}

	// Not while the submission runs.
	if w := doDeleteAs(t, srv, "/api/v1/submissions/"+created.ID+"/secrets", svcRaw); w.Code != http.StatusConflict {
		t.Fatalf("purge of a non-terminal submission: %d, want 409", w.Code)
	}
	sub, _ := st.GetSubmission(ctx, created.ID)
	sub.State = model.SubmissionStateFailed
	sub.CompletedAt = &now
	if err := st.UpdateSubmission(ctx, sub); err != nil {
		t.Fatal(err)
	}

	w = doDeleteAs(t, srv, "/api/v1/submissions/"+created.ID+"/secrets", svcRaw)
	if w.Code != http.StatusOK {
		t.Fatalf("purge: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), storageAPIToken) {
		t.Errorf("the purge answer contains the token: %s", w.Body.String())
	}
	for _, id := range []string{created.ID, child.ID} {
		got, err := st.GetSubmission(ctx, id)
		if err != nil || got == nil || got.StorageToken != "" || got.StorageHost != "" || got.StorageTokenPurgedAt == nil {
			t.Errorf("submission %s after purge: storage token or host kept, or not recorded (%v)", id, err)
		}
	}
	gotTask, err := st.GetTask(ctx, task.ID)
	if err != nil || (gotTask.RuntimeHints.StagerOverrides != nil &&
		(gotTask.RuntimeHints.StagerOverrides.StorageCredential != "" || gotTask.RuntimeHints.StagerOverrides.StorageCredentialHost != "")) {
		t.Errorf("task keeps the storage credential after purge (%v)", err)
	}

	// The retry of the purged (FAILED) submission names the storage credential.
	rw, renv := doPutAs(t, srv, "/api/v1/submissions/"+created.ID+"/retry", "", svcRaw)
	if rw.Code != http.StatusConflict || renv.Error == nil || !strings.Contains(renv.Error.Message, "storage credential") {
		t.Errorf("retry after the purge: %d %+v, want 409 naming the storage credential", rw.Code, renv.Error)
	}

	// Nothing left: 404 as before.
	if w := doDeleteAs(t, srv, "/api/v1/submissions/"+created.ID+"/secrets", svcRaw); w.Code != http.StatusNotFound {
		t.Errorf("second purge: %d, want 404", w.Code)
	}
}
