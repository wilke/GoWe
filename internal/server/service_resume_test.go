package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/me/gowe/internal/config"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// Services survive a worker restart, server side: a service-mode worker
// registers again under its worker id and takes its row up again
// ("resumed": true), and asks which services the server holds it
// responsible for (GET /api/v1/workers/{id}/services).

// resumeBody is the registration body of service-mode worker "svc" of group
// g1 on host-1 with one GPU; extra overrides fields (a nil value removes
// one). It carries no "resumable".
func resumeBody(extra map[string]any) string {
	fields := map[string]any{
		"name": "svc", "hostname": "h1", "runtime": "apptainer", "group": "g1", "version": "v1",
		"service_mode": true, "host_id": "host-1", "gpu_enabled": true,
		"gpus": []map[string]any{{"index": 0, "uuid": "GPU-0", "name": "H200", "mem_total_mb": 1000}},
	}
	for k, v := range extra {
		if v == nil {
			delete(fields, k)
		} else {
			fields[k] = v
		}
	}
	b, _ := json.Marshal(fields)
	return string(b)
}

// with returns a copy of base with the fields of extra added (extra wins).
func withFields(base, extra map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// registerWith posts body to the registration route with worker key secret
// ("" = no key) and returns the status, the decoded data object and the
// envelope.
func registerWith(t *testing.T, srv *Server, secret, body string) (int, map[string]any, envelope) {
	t.Helper()
	var code int
	var env envelope
	if secret == "" {
		w, e := doPost(t, srv, "/api/v1/workers/", body)
		code, env = w.Code, e
	} else {
		w, e := keyedDo(t, srv, secret, "POST", "/api/v1/workers/", body)
		code, env = w.Code, e
	}
	var data map[string]any
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &data); err != nil {
			t.Fatalf("register: decode data %s: %v", env.Data, err)
		}
	}
	return code, data, env
}

// mustRegister registers body with secret, fails unless 201, and returns the
// worker id and the issued incarnation ("" when none).
func mustRegister(t *testing.T, srv *Server, secret, body string) (string, string) {
	t.Helper()
	code, data, env := registerWith(t, srv, secret, body)
	if code != http.StatusCreated {
		t.Fatalf("register = %d %+v, want 201", code, env.Error)
	}
	inc, _ := data["incarnation"].(string)
	return data["id"].(string), inc
}

// workerDo sends a worker request with worker key secret and, when inc is
// not empty, the X-Worker-Incarnation header.
func workerDo(t *testing.T, srv *Server, secret, inc, method, path, body string) (*httptest.ResponseRecorder, envelope) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Worker-Key", secret)
	if inc != "" {
		req.Header.Set(WorkerIncarnationHeader, inc)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	var env envelope
	json.Unmarshal(w.Body.Bytes(), &env)
	return w, env
}

// newResumeServer returns a server whose logs (every level) go to the
// returned buffer, on a store wrapped by wrap (nil: none), with the static
// worker keys secretG1 (keyG1) and secretG1b (keyG1b), both naming group
// g1; secretA (keyA) and secretB (keyB), naming no group; secretNoID (no id:
// its key id is hashKey("secretNoID")), naming g1; secretOff (keyOff,
// disabled) and secretExp (keyExp, expired), naming g1. The returned store
// is the unwrapped one.
func newResumeServer(t *testing.T, wrap func(store.Store) store.Store) (*Server, store.Store, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	quiet := slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelError}))
	st, err := store.NewSQLiteStore(":memory:", quiet)
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate test store: %v", err)
	}
	var s store.Store = st
	if wrap != nil {
		s = wrap(st)
	}
	past := time.Now().Add(-time.Hour)
	cfg := &WorkerKeyConfig{Keys: map[string]WorkerKeyEntry{
		"secretA":    {ID: "keyA"},
		"secretB":    {ID: "keyB"},
		"secretG1":   {ID: "keyG1", Groups: []string{"g1"}},
		"secretG1b":  {ID: "keyG1b", Groups: []string{"g1"}},
		"secretNoID": {Groups: []string{"g1"}},
		"secretOff":  {ID: "keyOff", Groups: []string{"g1"}, Disabled: true},
		"secretExp":  {ID: "keyExp", Groups: []string{"g1"}, ExpiresAt: &past},
	}}
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv := New(config.DefaultServerConfig(), s, nil, logger,
		WithAnonymousConfig(&AnonymousConfig{
			Enabled:          true,
			AllowedExecutors: []model.ExecutorType{model.ExecutorTypeLocal, model.ExecutorTypeContainer, model.ExecutorTypeWorker, model.ExecutorTypeBVBRC},
		}),
		WithWorkerKeyConfig(cfg))
	return srv, st, &logs
}

// createDBKey stores worker key id naming groups and returns its secret and
// record.
func createDBKey(t *testing.T, st store.Store, id string, groups ...string) (string, *model.WorkerKey) {
	t.Helper()
	raw, hash, prefix, err := model.GenerateWorkerKey()
	if err != nil {
		t.Fatal(err)
	}
	key := &model.WorkerKey{ID: id, Label: id, KeyHash: hash, KeyPrefix: prefix, Groups: groups, CreatedAt: time.Now().UTC()}
	if err := st.CreateWorkerKey(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	return raw, key
}

// makeServicesLost marks the RUNNING services of workerID missing (a
// heartbeat with running_tasks omitted them) and then lost (the worker fell
// silent and the reaper marked it offline).
func makeServicesLost(t *testing.T, st store.Store, workerID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.ReconcileWorkerTasks(ctx, workerID, []string{}, time.Minute); err != nil {
		t.Fatal(err)
	}
	makeWorkerSilent(t, st, workerID)
}

// makeWorkerSilent sets last_seen of workerID an hour back and runs the
// reaper.
func makeWorkerSilent(t *testing.T, st store.Store, workerID string) {
	t.Helper()
	ctx := context.Background()
	w, err := st.GetWorker(ctx, workerID)
	if err != nil || w == nil {
		t.Fatalf("GetWorker(%s) = (%v, %v)", workerID, w, err)
	}
	w.LastSeen = time.Now().UTC().Add(-time.Hour)
	if err := st.UpdateWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ReapStaleWorkers(ctx, defaultWorkerTimeout); err != nil {
		t.Fatal(err)
	}
}

// countWorkers returns the number of worker rows.
func countWorkers(t *testing.T, st store.Store) int {
	t.Helper()
	workers, err := st.ListWorkers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(workers)
}

// seedResumableRow stores service-mode row id of worker "svc" (group g1,
// host-1, inventory GPU-0) bound to keyID and modified by mod, holding the
// RUNNING service task_svc charged one GPU, missing and lost (the row is
// offline). It returns the row and the task as stored.
func seedResumableRow(t *testing.T, st store.Store, id, keyID string, mod func(w *model.Worker)) (*model.Worker, *model.Task) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	old := &model.Worker{
		ID: id, Name: "svc", Hostname: "h1", Group: "g1", State: model.WorkerStateOnline,
		Runtime: model.RuntimeApptainer, LastSeen: now, RegisteredAt: now, KeyID: keyID,
		HostID: "host-1", ServiceMode: true, GPUEnabled: true,
		GPUs:   []model.GPUInfo{{Index: 0, UUID: "GPU-0", Name: "H200", MemTotalMB: 1000}},
		Labels: map[string]string{}, Datasets: map[string]string{},
	}
	if mod != nil {
		mod(old)
	}
	if err := st.CreateWorker(ctx, old); err != nil {
		t.Fatal(err)
	}
	seedChargedService(t, st, "sub_resume", "task_svc", id)
	makeServicesLost(t, st, id)
	before, err := st.GetWorker(ctx, id)
	if err != nil || before == nil {
		t.Fatalf("GetWorker = (%v, %v)", before, err)
	}
	return before, mustTask(t, st, "task_svc")
}

// checkRowUntouched fails unless row id equals before and task_svc is still
// RUNNING on it, charged one GPU, lost and missing as in taskBefore.
func checkRowUntouched(t *testing.T, st store.Store, id string, before *model.Worker, taskBefore *model.Task) {
	t.Helper()
	after, err := st.GetWorker(context.Background(), id)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Errorf("old worker changed:\nbefore %+v\nafter  %+v (%v)", before, after, err)
	}
	tk := mustTask(t, st, "task_svc")
	if tk.State != model.TaskStateRunning || tk.ExternalID != id || tk.ChargedGPUs == nil || *tk.ChargedGPUs != 1 ||
		tk.ServiceLostAt == nil || !tk.ServiceLostAt.Equal(*taskBefore.ServiceLostAt) ||
		tk.ServiceMissingAt == nil || !tk.ServiceMissingAt.Equal(*taskBefore.ServiceMissingAt) {
		t.Errorf("service = %s on %q (gpus %v, lost %v, missing %v), want untouched", tk.State, tk.ExternalID,
			tk.ChargedGPUs, tk.ServiceLostAt, tk.ServiceMissingAt)
	}
}

// checkNewRow fails unless the registration answer is a new row: an id other
// than oldID, of the worker id form, without "resumed".
func checkNewRow(t *testing.T, data map[string]any, oldID string) {
	t.Helper()
	if id, _ := data["id"].(string); id == oldID || !validWorkerID(id) {
		t.Errorf("id = %v, want a new worker id", data["id"])
	}
	if _, ok := data["resumed"]; ok {
		t.Errorf("answer has resumed: %v", data)
	}
}

// resumableField is the registration field "resumable": true.
var resumableField = map[string]any{"resumable": true}

// logLine returns the first log line holding msg (failing the test when
// there is none).
func logLine(t *testing.T, logs *bytes.Buffer, msg string) string {
	t.Helper()
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, msg) {
			return l
		}
	}
	t.Errorf("no log line %q in:\n%s", msg, logs)
	return ""
}

func TestRegisterWorker_Resume(t *testing.T) {
	tests := []struct {
		name  string
		extra map[string]any
	}{
		{"same GPU inventory", nil},
		// The new inventory holds the stored one and more: allowed.
		{"GPU inventory grown", map[string]any{"gpus": []map[string]any{
			{"index": 0, "uuid": "GPU-0", "name": "H200", "mem_total_mb": 1000},
			{"index": 1, "uuid": "GPU-1", "name": "H200", "mem_total_mb": 1000},
		}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			srv, st, logs := newResumeServer(t, nil)
			id, inc1 := mustRegister(t, srv, "secretG1", resumeBody(resumableField))
			old, err := st.GetWorker(ctx, id)
			if err != nil || old == nil {
				t.Fatalf("GetWorker = (%v, %v)", old, err)
			}
			seedChargedService(t, st, "sub_resume", "task_svc", id)
			makeServicesLost(t, st, id)
			missing := mustTask(t, st, "task_svc").ServiceMissingAt
			if tk := mustTask(t, st, "task_svc"); tk.ServiceLostAt == nil || missing == nil {
				t.Fatalf("setup: lost %v, missing %v; want both set", tk.ServiceLostAt, missing)
			}

			extra := withFields(resumableField, map[string]any{"worker_id": id, "hostname": "h2", "version": "v2"})
			code, data, env := registerWith(t, srv, "secretG1", resumeBody(withFields(extra, tt.extra)))
			if code != http.StatusCreated {
				t.Fatalf("resume = %d %+v, want 201", code, env.Error)
			}
			inc2, _ := data["incarnation"].(string)
			if data["id"] != id || data["resumed"] != true || data["hostname"] != "h2" || data["state"] != "online" ||
				inc2 == "" || inc2 == inc1 {
				t.Errorf("resume answer = %v, want id %s, resumed true, hostname h2, online, a new incarnation", data, id)
			}
			if _, ok := data["peer_addr"]; ok {
				t.Errorf("resume answer shows peer_addr: %v", data)
			}
			if n := countWorkers(t, st); n != 1 {
				t.Errorf("workers = %d, want 1 (resumed in place)", n)
			}
			w, err := st.GetWorker(ctx, id)
			if err != nil || w == nil || w.State != model.WorkerStateOnline || w.Hostname != "h2" || w.Version != "v2" ||
				!w.RegisteredAt.Equal(old.RegisteredAt) || w.Incarnation != inc2 {
				t.Errorf("worker = %+v, %v; want online, h2, v2, registered_at kept, the new incarnation", w, err)
			}

			// service_lost_at is cleared; service_missing_at stays until a
			// heartbeat lists the service.
			tk := mustTask(t, st, "task_svc")
			if tk.State != model.TaskStateRunning || tk.ExternalID != id || tk.ChargedGPUs == nil || *tk.ChargedGPUs != 1 {
				t.Errorf("service = %s on %q, gpus %v; want RUNNING on %s charged 1 GPU", tk.State, tk.ExternalID, tk.ChargedGPUs, id)
			}
			if tk.ServiceLostAt != nil || tk.ServiceMissingAt == nil || !tk.ServiceMissingAt.Equal(*missing) {
				t.Errorf("service lost %v, missing %v; want lost cleared, missing kept at %v", tk.ServiceLostAt, tk.ServiceMissingAt, missing)
			}

			line := logLine(t, logs, "service-mode worker resumed under its worker id")
			for _, want := range []string{"previous_key_id=keyG1", " key_id=keyG1", "was_online=false", "peer_addr=192.0.2.1"} {
				if !strings.Contains(line, want) {
					t.Errorf("resume log line lacks %q: %s", want, line)
				}
			}

			// The resumed worker goes on heartbeating under its id with its
			// new incarnation; listing the service clears the omission.
			w2, env := workerDo(t, srv, "secretG1", inc2, "PUT", "/api/v1/workers/"+id+"/heartbeat", `{"running_tasks":["task_svc"]}`)
			if w2.Code != http.StatusOK {
				t.Fatalf("heartbeat = %d %+v", w2.Code, env.Error)
			}
			var hb model.HeartbeatResponse
			if err := json.Unmarshal(env.Data, &hb); err != nil || len(hb.CancelTasks) != 0 {
				t.Errorf("heartbeat answer = %+v, %v; want no cancel_tasks", hb, err)
			}
			if tk := mustTask(t, st, "task_svc"); tk.ServiceMissingAt != nil {
				t.Errorf("service missing %v after a heartbeat listing it, want cleared", tk.ServiceMissingAt)
			}
			for _, inc := range []string{inc1, inc2} {
				if strings.Contains(logs.String(), inc) {
					t.Errorf("logs contain an incarnation:\n%s", logs)
				}
			}
		})
	}
}

// The normal restart: the row is still online (the old process stopped a
// moment ago) and is resumed; the old process's incarnation no longer works.
func TestRegisterWorker_ResumeOnlineRow(t *testing.T) {
	srv, st, logs := newResumeServer(t, nil)
	id, inc1 := mustRegister(t, srv, "secretG1", resumeBody(resumableField))
	seedChargedService(t, st, "sub_resume", "task_svc", id)
	if w, err := st.GetWorker(context.Background(), id); err != nil || w == nil || w.State != model.WorkerStateOnline {
		t.Fatalf("setup: worker = %+v, %v; want online", w, err)
	}

	code, data, env := registerWith(t, srv, "secretG1", resumeBody(withFields(resumableField, map[string]any{"worker_id": id})))
	inc2, _ := data["incarnation"].(string)
	if code != http.StatusCreated || data["id"] != id || data["resumed"] != true || inc2 == "" || inc2 == inc1 {
		t.Fatalf("resume = %d %v %+v, want 201 resumed under %s with a new incarnation", code, data, env.Error, id)
	}
	if line := logLine(t, logs, "service-mode worker resumed under its worker id"); !strings.Contains(line, "was_online=true") {
		t.Errorf("resume log line lacks was_online=true: %s", line)
	}
	if tk := mustTask(t, st, "task_svc"); tk.State != model.TaskStateRunning || tk.ExternalID != id || tk.ChargedGPUs == nil || *tk.ChargedGPUs != 1 {
		t.Errorf("service = %s on %q (gpus %v), want RUNNING on %s, charged", tk.State, tk.ExternalID, tk.ChargedGPUs, id)
	}
	if w, env := workerDo(t, srv, "secretG1", inc1, "PUT", "/api/v1/workers/"+id+"/heartbeat", `{}`); w.Code != http.StatusConflict {
		t.Errorf("heartbeat with the old incarnation = %d %+v, want 409", w.Code, env.Error)
	}
	if w, env := workerDo(t, srv, "secretG1", inc2, "PUT", "/api/v1/workers/"+id+"/heartbeat", `{"running_tasks":["task_svc"]}`); w.Code != http.StatusOK {
		t.Errorf("heartbeat with the new incarnation = %d %+v, want 200", w.Code, env.Error)
	}
}

// Which key may resume a row: its own, any key when the row is keyless or
// its key can no longer authenticate (static or DB key disabled, expired,
// deleted, or an id that resolves to no key); never another key of the
// group while the row's key still works.
func TestRegisterWorker_ResumeKey(t *testing.T) {
	dbKey := func(change func(t *testing.T, st store.Store, k *model.WorkerKey)) func(t *testing.T, st store.Store) {
		return func(t *testing.T, st store.Store) {
			_, k := createDBKey(t, st, "wk_old", "g1")
			if change != nil {
				change(t, st, k)
			}
		}
	}
	update := func(mod func(k *model.WorkerKey)) func(t *testing.T, st store.Store, k *model.WorkerKey) {
		return func(t *testing.T, st store.Store, k *model.WorkerKey) {
			mod(k)
			if err := st.UpdateWorkerKey(context.Background(), k); err != nil {
				t.Fatal(err)
			}
		}
	}
	tests := []struct {
		name    string
		rowKey  string
		setup   func(t *testing.T, st store.Store)
		resumed bool
	}{
		{"same key", "keyG1", nil, true},
		{"keyless row", "", nil, true},
		{"other static key, still valid", "keyG1b", nil, false},
		{"other static key without id, still valid", hashKey("secretNoID"), nil, false},
		{"other static key, disabled", "keyOff", nil, true},
		{"other static key, expired", "keyExp", nil, true},
		{"other key, id resolves to no key", "keyGhost", nil, true},
		{"other static key, valid but not naming the group", "keyA", nil, true},
		{"other DB key, narrowed to another group", "wk_old", dbKey(update(func(k *model.WorkerKey) { k.Groups = []string{"g2"} })), true},
		{"other DB key, still valid", "wk_old", dbKey(nil), false},
		{"other DB key, deleted", "wk_old", dbKey(func(t *testing.T, st store.Store, k *model.WorkerKey) {
			if err := st.DeleteWorkerKey(context.Background(), k.ID); err != nil {
				t.Fatal(err)
			}
		}), true},
		{"other DB key, disabled", "wk_old", dbKey(update(func(k *model.WorkerKey) { k.Disabled = true })), true},
		{"other DB key, expired", "wk_old", dbKey(update(func(k *model.WorkerKey) {
			past := time.Now().UTC().Add(-time.Minute)
			k.ExpiresAt = &past
		})), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			srv, st, logs := newResumeServer(t, nil)
			if tt.setup != nil {
				tt.setup(t, st)
			}
			oldID := "wrk_" + uuid.New().String()
			before, taskBefore := seedResumableRow(t, st, oldID, tt.rowKey, nil)

			code, data, env := registerWith(t, srv, "secretG1", resumeBody(withFields(resumableField, map[string]any{"worker_id": oldID})))
			if code != http.StatusCreated {
				t.Fatalf("register = %d %+v, want 201", code, env.Error)
			}
			if !tt.resumed {
				checkNewRow(t, data, oldID)
				checkRowUntouched(t, st, oldID, before, taskBefore)
				if !strings.Contains(logs.String(), "the worker row is bound to another worker key that is still valid") {
					t.Errorf("logs lack the reason:\n%s", logs)
				}
				return
			}
			if data["id"] != oldID || data["resumed"] != true {
				t.Fatalf("answer = %v, want resumed under %s", data, oldID)
			}
			if w, err := st.GetWorker(ctx, oldID); err != nil || w == nil || w.KeyID != "keyG1" {
				t.Errorf("worker = %+v, %v; want bound to keyG1", w, err)
			}
			prev := "previous_key_id=" + tt.rowKey
			if tt.rowKey == "" {
				prev = `previous_key_id=""`
			}
			if line := logLine(t, logs, "service-mode worker resumed under its worker id"); !strings.Contains(line, prev) {
				t.Errorf("resume log line lacks %s: %s", prev, line)
			}
		})
	}
}

// A second key naming the group cannot take over a row whose key still
// works: the registration gets a new row, the old row and its service stay
// as they were, the old key keeps working on the old row, and the second key
// gets 403 on the old row's /services.
func TestRegisterWorker_ResumeOtherKeyRefused(t *testing.T) {
	srv, st, _ := newResumeServer(t, nil)
	oldID, inc := mustRegister(t, srv, "secretG1", resumeBody(resumableField))
	seedChargedService(t, st, "sub_resume", "task_svc", oldID)
	makeServicesLost(t, st, oldID)
	before, err := st.GetWorker(context.Background(), oldID)
	if err != nil || before == nil {
		t.Fatalf("GetWorker = (%v, %v)", before, err)
	}
	taskBefore := mustTask(t, st, "task_svc")

	code, data, env := registerWith(t, srv, "secretG1b", resumeBody(withFields(resumableField, map[string]any{"worker_id": oldID})))
	if code != http.StatusCreated {
		t.Fatalf("register = %d %+v, want 201", code, env.Error)
	}
	checkNewRow(t, data, oldID)
	checkRowUntouched(t, st, oldID, before, taskBefore)

	if w, env := workerDo(t, srv, "secretG1", inc, "GET", "/api/v1/workers/"+oldID+"/services", ""); w.Code != http.StatusOK ||
		!strings.Contains(string(env.Data), "task_svc") {
		t.Errorf("old key: services = %d %s, want 200 with task_svc", w.Code, w.Body.String())
	}
	if w, _ := workerDo(t, srv, "secretG1", inc, "PUT", "/api/v1/workers/"+oldID+"/heartbeat", `{"running_tasks":["task_svc"]}`); w.Code != http.StatusOK {
		t.Errorf("old key: heartbeat = %d %s, want 200", w.Code, w.Body.String())
	}
	if w, env := workerDo(t, srv, "secretG1b", inc, "GET", "/api/v1/workers/"+oldID+"/services", ""); w.Code != http.StatusForbidden ||
		strings.Contains(w.Body.String(), "task_svc") {
		t.Errorf("second key: services = %d %+v, want 403", w.Code, env.Error)
	}
}

// Every failing condition registers a new worker exactly as without
// worker_id (201 with a new id and no "resumed" field, or the 403 a
// service-mode registration gets without a key naming the group) and leaves
// the old row and its service untouched.
func TestRegisterWorker_ResumeRefused(t *testing.T) {
	oldID := "wrk_" + uuid.New().String()
	tests := []struct {
		name     string
		authOff  bool
		secret   string
		old      func(w *model.Worker)
		extra    map[string]any
		workerID string // "" = oldID
		want     int
		reason   string // a part of the logged reason ("" = not checked)
	}{
		{name: "registration not in service mode", secret: "secretG1", extra: map[string]any{"service_mode": false}, want: http.StatusCreated, reason: "not in service mode"},
		{name: "registration without resumable", secret: "secretG1", extra: map[string]any{"resumable": nil}, want: http.StatusCreated, reason: "does not carry"},
		{name: "registration with resumable false", secret: "secretG1", extra: map[string]any{"resumable": false}, want: http.StatusCreated, reason: "does not carry"},
		{name: "stored row not in service mode", secret: "secretG1", old: func(w *model.Worker) { w.ServiceMode = false }, want: http.StatusCreated, reason: "not a service-mode worker"},
		{name: "other name", secret: "secretG1", old: func(w *model.Worker) { w.Name = "other" }, want: http.StatusCreated},
		{name: "other group", secret: "secretG1", old: func(w *model.Worker) { w.Group = "g2" }, want: http.StatusCreated},
		{name: "other host id", secret: "secretG1", old: func(w *model.Worker) { w.HostID = "host-2" }, want: http.StatusCreated},
		{name: "empty host id", secret: "secretG1", old: func(w *model.Worker) { w.HostID = "" }, want: http.StatusCreated},
		{name: "row bound to another key that is still valid", secret: "secretG1", old: func(w *model.Worker) { w.KeyID = "keyG1b" }, want: http.StatusCreated, reason: "still valid"},
		{name: "GPU inventory disjoint, same size", secret: "secretG1", extra: map[string]any{"gpus": []map[string]any{{"index": 0, "uuid": "GPU-9", "name": "H200", "mem_total_mb": 1000}}}, want: http.StatusCreated, reason: "GPU inventory does not contain"},
		{name: "no GPU inventory", secret: "secretG1", extra: map[string]any{"gpus": nil, "gpu_enabled": false}, want: http.StatusCreated, reason: "GPU inventory does not contain"},
		{name: "unknown id", secret: "secretG1", workerID: "wrk_" + uuid.New().String(), want: http.StatusCreated},
		{name: "malformed id: not a uuid", secret: "secretG1", workerID: "wrk_not-a-uuid", want: http.StatusCreated},
		{name: "malformed id: upper case", secret: "secretG1", workerID: "wrk_" + strings.ToUpper(strings.TrimPrefix(oldID, "wrk_")), want: http.StatusCreated},
		{name: "malformed id: no prefix", secret: "secretG1", workerID: strings.TrimPrefix(oldID, "wrk_"), want: http.StatusCreated},
		{name: "malformed id: braces", secret: "secretG1", workerID: "wrk_{" + strings.TrimPrefix(oldID, "wrk_") + "}", want: http.StatusCreated},
		{name: "malformed id: no hyphens", secret: "secretG1", workerID: "wrk_" + strings.ReplaceAll(strings.TrimPrefix(oldID, "wrk_"), "-", ""), want: http.StatusCreated},
		{name: "key does not name the group, service mode: 403", secret: "secretA", want: http.StatusForbidden},
		// A batch registration never resumes: the first condition checked
		// is service mode, whatever the key.
		{name: "batch registration with a key not naming the group: new row", secret: "secretA", extra: map[string]any{"service_mode": false}, want: http.StatusCreated, reason: "not in service mode"},
		{name: "worker auth off, service mode: 403", authOff: true, want: http.StatusForbidden},
		{name: "batch registration with worker auth off: new row", authOff: true, extra: map[string]any{"service_mode": false}, want: http.StatusCreated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, st, logs := newResumeServer(t, nil)
			keyID := "keyG1"
			if tt.authOff {
				srv, st = testServerWithStore()
				keyID = ""
			}
			before, taskBefore := seedResumableRow(t, st, oldID, keyID, tt.old)

			workerID := tt.workerID
			if workerID == "" {
				workerID = oldID
			}
			extra := withFields(resumableField, map[string]any{"worker_id": workerID, "hostname": "h2"})
			code, data, env := registerWith(t, srv, tt.secret, resumeBody(withFields(extra, tt.extra)))
			if code != tt.want {
				t.Fatalf("register = %d %+v, want %d", code, env.Error, tt.want)
			}
			wantRows := 1
			if code == http.StatusCreated {
				wantRows = 2
				checkNewRow(t, data, oldID)
			}
			if n := countWorkers(t, st); n != wantRows {
				t.Errorf("workers = %d, want %d", n, wantRows)
			}
			checkRowUntouched(t, st, oldID, before, taskBefore)
			if tt.reason != "" && !strings.Contains(logs.String(), tt.reason) {
				t.Errorf("logs lack the reason %q:\n%s", tt.reason, logs)
			}
		})
	}
}

// raceStore runs before ahead of every ResumeServiceWorker: the row changes
// between the handler's check and the store's write.
type raceStore struct {
	store.Store
	before func()
}

func (r *raceStore) ResumeServiceWorker(ctx context.Context, w *model.Worker, expectedKeyID string) (*store.ServiceWorkerResume, error) {
	r.before()
	return r.Store.ResumeServiceWorker(ctx, w, expectedKeyID)
}

// A row that changes between the check and the write (bound to a key, or
// renamed) is not resumed: the registration gets a new row, the old row
// keeps the change and nothing else.
func TestRegisterWorker_ResumeRowChangedMeanwhile(t *testing.T) {
	tests := []struct {
		name   string
		rowKey string
		change func(t *testing.T, st store.Store, id string, w *model.Worker) // also applies the change to w
	}{
		{"keyless row bound to a key", "", func(t *testing.T, st store.Store, id string, w *model.Worker) {
			if ok, err := st.AdoptWorkerKey(context.Background(), id, "keyG1b"); err != nil || !ok {
				t.Fatalf("AdoptWorkerKey = %v, %v", ok, err)
			}
			w.KeyID = "keyG1b"
		}},
		{"row renamed", "keyG1", func(t *testing.T, st store.Store, id string, w *model.Worker) {
			cur, err := st.GetWorker(context.Background(), id)
			if err != nil || cur == nil {
				t.Fatalf("GetWorker = (%v, %v)", cur, err)
			}
			cur.Name = "renamed"
			if err := st.UpdateWorker(context.Background(), cur); err != nil {
				t.Fatal(err)
			}
			w.Name = "renamed"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldID := "wrk_" + uuid.New().String()
			var expected *model.Worker
			var inner store.Store
			srv, st, logs := newResumeServer(t, func(s store.Store) store.Store {
				inner = s
				return &raceStore{Store: s, before: func() { tt.change(t, inner, oldID, expected) }}
			})
			before, taskBefore := seedResumableRow(t, st, oldID, tt.rowKey, nil)
			cp := *before
			expected = &cp

			code, data, env := registerWith(t, srv, "secretG1", resumeBody(withFields(resumableField, map[string]any{"worker_id": oldID})))
			if code != http.StatusCreated {
				t.Fatalf("register = %d %+v, want 201", code, env.Error)
			}
			checkNewRow(t, data, oldID)
			checkRowUntouched(t, st, oldID, expected, taskBefore)
			if !strings.Contains(logs.String(), "the worker row was removed or changed meanwhile") {
				t.Errorf("logs lack the reason:\n%s", logs)
			}
		})
	}
}

// worker_id "" is treated like an absent worker_id: both registrations get a
// new row each and the same answer (but for id and times), without
// "resumed" or "incarnation". (It compares the two requests with each
// other, not with the answers of an earlier server version.)
func TestRegisterWorker_EmptyWorkerIDLikeAbsent(t *testing.T) {
	tests := []struct {
		name   string
		keyed  bool
		secret string
		extra  map[string]any
	}{
		{"service mode", true, "secretG1", nil},
		{"batch, worker auth off", false, "", map[string]any{"service_mode": false, "host_id": nil}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, st := testServerWithStore()
			if tt.keyed {
				srv, st = keyedServer(t)
			}
			code1, absent, env1 := registerWith(t, srv, tt.secret, resumeBody(tt.extra))
			code2, empty, env2 := registerWith(t, srv, tt.secret, resumeBody(withFields(tt.extra, map[string]any{"worker_id": ""})))
			if code1 != http.StatusCreated || code2 != http.StatusCreated {
				t.Fatalf("register = %d %+v / %d %+v, want 201 twice", code1, env1.Error, code2, env2.Error)
			}
			if absent["id"] == empty["id"] {
				t.Errorf("both registrations got id %v, want two rows", absent["id"])
			}
			for _, m := range []map[string]any{absent, empty} {
				for _, f := range []string{"resumed", "incarnation"} {
					if _, ok := m[f]; ok {
						t.Errorf("answer has %s: %v", f, m)
					}
				}
				delete(m, "id")
				delete(m, "last_seen")
				delete(m, "registered_at")
			}
			if !reflect.DeepEqual(absent, empty) {
				t.Errorf("answers differ:\nabsent %v\nempty  %v", absent, empty)
			}
			if n := countWorkers(t, st); n != 2 {
				t.Errorf("workers = %d, want 2", n)
			}
		})
	}
}

// A service-mode worker that stops heartbeating without deregistering: the
// reaper marks it offline and its service lost but RUNNING and charged; its
// row is not removed while it holds the service (409); registering again
// under its id resumes it and the service is no longer lost.
func TestServiceWorker_ReapThenResume(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newResumeServer(t, nil)
	id, inc := mustRegister(t, srv, "secretG1", resumeBody(resumableField))
	seedChargedService(t, st, "sub_resume", "task_svc", id)

	makeWorkerSilent(t, st, id)
	if w, err := st.GetWorker(ctx, id); err != nil || w == nil || w.State != model.WorkerStateOffline {
		t.Fatalf("after reap: worker = %+v, %v; want offline", w, err)
	}
	if tk := mustTask(t, st, "task_svc"); tk.State != model.TaskStateRunning || tk.ExternalID != id ||
		tk.ChargedGPUs == nil || *tk.ChargedGPUs != 1 || tk.ServiceLostAt == nil {
		t.Fatalf("after reap: service = %s on %q (gpus %v, lost %v), want RUNNING, charged, lost", tk.State, tk.ExternalID, tk.ChargedGPUs, tk.ServiceLostAt)
	}

	if w, env := workerDo(t, srv, "secretG1", inc, "DELETE", "/api/v1/workers/"+id, ""); w.Code != http.StatusConflict ||
		env.Error == nil || env.Error.Message == WorkerRowTakenOver {
		t.Fatalf("deregister = %d %+v, want 409 (worker holds services)", w.Code, env.Error)
	}
	if w, err := st.GetWorker(ctx, id); err != nil || w == nil {
		t.Fatalf("worker after refused deregister = (%v, %v), want kept", w, err)
	}

	code, data, env := registerWith(t, srv, "secretG1", resumeBody(withFields(resumableField, map[string]any{"worker_id": id})))
	if code != http.StatusCreated || data["id"] != id || data["resumed"] != true {
		t.Fatalf("resume = %d %v %+v, want 201 resumed under %s", code, data, env.Error, id)
	}
	if tk := mustTask(t, st, "task_svc"); tk.State != model.TaskStateRunning || tk.ServiceLostAt != nil {
		t.Errorf("after resume: service = %s (lost %v), want RUNNING, not lost", tk.State, tk.ServiceLostAt)
	}
}

// An incarnation is issued only to a service-mode registration with
// "resumable": true, returned once in the answer and stored on the row.
func TestRegisterWorker_IncarnationIssued(t *testing.T) {
	tests := []struct {
		name    string
		authOff bool
		extra   map[string]any
		issued  bool
	}{
		{"service mode, resumable", false, resumableField, true},
		{"service mode, no resumable", false, nil, false},
		{"service mode, resumable false", false, map[string]any{"resumable": false}, false},
		{"batch, resumable", false, map[string]any{"resumable": true, "service_mode": false}, false},
		{"batch, worker auth off, resumable", true, map[string]any{"resumable": true, "service_mode": false}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, st, logs := newResumeServer(t, nil)
			secret := "secretG1"
			if tt.authOff {
				srv, st = testServerWithStore()
				secret = ""
			}
			id, inc := mustRegister(t, srv, secret, resumeBody(tt.extra))
			w, err := st.GetWorker(context.Background(), id)
			if err != nil || w == nil {
				t.Fatalf("GetWorker = (%v, %v)", w, err)
			}
			if !tt.issued {
				if inc != "" || w.Incarnation != "" {
					t.Errorf("incarnation answered %q, stored %q; want none", inc, w.Incarnation)
				}
				return
			}
			if _, err := uuid.Parse(inc); err != nil || w.Incarnation != inc {
				t.Errorf("incarnation answered %q, stored %q; want the same uuid", inc, w.Incarnation)
			}
			if strings.Contains(logs.String(), inc) {
				t.Errorf("logs contain the incarnation:\n%s", logs)
			}
		})
	}
}

// workerRoute is one worker route of a row and a request that succeeds
// (want) once authorized.
type workerRoute struct {
	name, method, path, body string
	want                     int
}

// workerRoutes are every /workers/{id}/* route of row id: svc is a RUNNING
// service of the row and queued a QUEUED batch task it owns. Sent in this
// order, each succeeds and the last (deregister) removes the row.
func workerRoutes(id, svc, queued string) []workerRoute {
	base := "/api/v1/workers/" + id
	return []workerRoute{
		{"heartbeat", "PUT", base + "/heartbeat", `{"running_tasks":["` + svc + `"]}`, http.StatusOK},
		{"checkout", "GET", base + "/work", "", http.StatusNoContent},
		{"services", "GET", base + "/services", "", http.StatusOK},
		{"status", "PUT", base + "/tasks/" + queued + "/status", `{"state":"RUNNING"}`, http.StatusOK},
		{"complete", "PUT", base + "/tasks/" + svc + "/complete", `{"state":"FAILED","exit_code":1}`, http.StatusOK},
		{"deregister", "DELETE", base, "", http.StatusOK},
	}
}

// checkTakenOver fails unless the request is answered 409 WorkerRowTakenOver
// without any of the secrets in the body.
func checkTakenOver(t *testing.T, w *httptest.ResponseRecorder, env envelope, secrets ...string) {
	t.Helper()
	if w.Code != http.StatusConflict || env.Error == nil || env.Error.Message != WorkerRowTakenOver {
		t.Errorf("answer = %d %s, want 409 %q", w.Code, w.Body.String(), WorkerRowTakenOver)
	}
	for _, s := range secrets {
		if s != "" && strings.Contains(w.Body.String(), s) {
			t.Errorf("answer contains an incarnation: %s", w.Body.String())
		}
	}
}

// Every worker route of a row with an incarnation answers 409 without the
// header or with another value, and works with the row's value.
func TestWorkerRoutes_Incarnation(t *testing.T) {
	srv, st, logs := newResumeServer(t, nil)
	id, inc := mustRegister(t, srv, "secretG1", resumeBody(resumableField))
	seedChargedService(t, st, "sub_inc", "svc", id)
	seedOwnedTask(t, st, "batch_q", id, false, model.TaskStateQueued)

	for _, rt := range workerRoutes(id, "svc", "batch_q") {
		t.Run(rt.name, func(t *testing.T) {
			for _, bad := range []string{"", "not-the-incarnation", strings.ToUpper(inc), inc + "x"} {
				w, env := workerDo(t, srv, "secretG1", bad, rt.method, rt.path, rt.body)
				checkTakenOver(t, w, env, inc)
			}
			if w, env := workerDo(t, srv, "secretG1", inc, rt.method, rt.path, rt.body); w.Code != rt.want {
				t.Errorf("with the incarnation: %d %+v, want %d", w.Code, env.Error, rt.want)
			}
		})
	}
	if strings.Contains(logs.String(), inc) {
		t.Errorf("logs contain the incarnation:\n%s", logs)
	}
}

// After two resumes only the latest incarnation works: the first and the
// second get 409 on every route. No incarnation is shown in GET /workers or
// logged.
func TestWorkerRoutes_IncarnationAfterResumes(t *testing.T) {
	srv, st, logs := newResumeServer(t, nil)
	id, inc1 := mustRegister(t, srv, "secretG1", resumeBody(resumableField))
	seedChargedService(t, st, "sub_inc", "svc", id)
	seedOwnedTask(t, st, "batch_q", id, false, model.TaskStateQueued)
	incs := []string{inc1}
	for i := 0; i < 2; i++ {
		code, data, env := registerWith(t, srv, "secretG1", resumeBody(withFields(resumableField, map[string]any{"worker_id": id})))
		inc, _ := data["incarnation"].(string)
		if code != http.StatusCreated || data["id"] != id || data["resumed"] != true || inc == "" {
			t.Fatalf("resume %d = %d %v %+v, want resumed with an incarnation", i+1, code, data, env.Error)
		}
		incs = append(incs, inc)
	}
	latest := incs[2]

	w, _ := workerDo(t, srv, "secretG1", "", "GET", "/api/v1/workers/", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), id) || strings.Contains(w.Body.String(), "incarnation") {
		t.Errorf("GET /workers = %d %s, want 200 listing %s without an incarnation", w.Code, w.Body.String(), id)
	}
	for _, inc := range incs {
		if strings.Contains(w.Body.String(), inc) {
			t.Errorf("GET /workers shows an incarnation: %s", w.Body.String())
		}
	}

	for _, rt := range workerRoutes(id, "svc", "batch_q") {
		t.Run(rt.name, func(t *testing.T) {
			for _, old := range incs[:2] {
				w, env := workerDo(t, srv, "secretG1", old, rt.method, rt.path, rt.body)
				checkTakenOver(t, w, env, incs...)
			}
			if w, env := workerDo(t, srv, "secretG1", latest, rt.method, rt.path, rt.body); w.Code != rt.want {
				t.Errorf("with the latest incarnation: %d %+v, want %d", w.Code, env.Error, rt.want)
			}
		})
	}
	for _, inc := range incs {
		if strings.Contains(logs.String(), inc) {
			t.Errorf("logs contain an incarnation:\n%s", logs)
		}
	}
}

// A row without an incarnation (a worker that does not send "resumable")
// needs no header on any route.
func TestWorkerRoutes_NoIncarnation(t *testing.T) {
	srv, st, _ := newResumeServer(t, nil)
	id, inc := mustRegister(t, srv, "secretG1", resumeBody(nil))
	if inc != "" {
		t.Fatalf("incarnation %q issued without resumable", inc)
	}
	seedChargedService(t, st, "sub_inc", "svc", id)
	seedOwnedTask(t, st, "batch_q", id, false, model.TaskStateQueued)
	for _, rt := range workerRoutes(id, "svc", "batch_q") {
		if w, env := workerDo(t, srv, "secretG1", "", rt.method, rt.path, rt.body); w.Code != rt.want {
			t.Errorf("%s: %d %+v, want %d", rt.name, w.Code, env.Error, rt.want)
		}
	}
}

func TestWorkerServices(t *testing.T) {
	ctx := context.Background()
	srv, st := keyedServer(t)
	code, data, env := registerWith(t, srv, "secretG1", resumeBody(nil))
	if code != http.StatusCreated {
		t.Fatalf("register = %d %+v", code, env.Error)
	}
	id := data["id"].(string)
	code, data, env = registerWith(t, srv, "secretA", resumeBody(map[string]any{"name": "batch", "service_mode": false}))
	if code != http.StatusCreated {
		t.Fatalf("register batch = %d %+v", code, env.Error)
	}
	batchID := data["id"].(string)
	code, data, env = registerWith(t, srv, "secretG1", resumeBody(map[string]any{"name": "idle"}))
	if code != http.StatusCreated {
		t.Fatalf("register idle = %d %+v", code, env.Error)
	}
	idleID := data["id"].(string)

	// svc_live: live submission, a credential, HTTP headers and secrets, no
	// stop request.
	ensureLiveSubmission(t, st, "sub_live")
	live := serviceTask("sub_live", "svc_live")
	started := time.Now().UTC().Add(-2 * time.Hour)
	one := 1
	live.State, live.ExternalID, live.StartedAt, live.ChargedGPUs = model.TaskStateRunning, id, &started, &one
	live.Job = map[string]any{"port": 0, "model": "m"}
	live.RuntimeHints.StagerOverrides = &model.StagerOverrides{
		HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: "tok-secret-123"},
		HTTPHeaders:    map[string]string{"Authorization": "Bearer hdr-secret-789", "X-Api-Key": "hdr-key-012"},
	}
	live.RuntimeHints.Secrets = map[string]string{"API_KEY": "sec-value-456"}
	if err := st.CreateTask(ctx, live); err != nil {
		t.Fatal(err)
	}
	if tk := mustTask(t, st, "svc_live"); tk.RuntimeHints.StagerOverrides == nil || len(tk.RuntimeHints.StagerOverrides.HTTPHeaders) != 2 {
		t.Fatalf("setup: stored headers = %+v, want 2", tk.RuntimeHints.StagerOverrides)
	}
	// svc_stop: a stop request (cancel of its tasks); svc_done: submission
	// COMPLETED.
	seedChargedService(t, st, "sub_stop", "svc_stop", id)
	if _, err := st.CancelNonTerminalTasks(ctx, "sub_stop", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	seedChargedService(t, st, "sub_done", "svc_done", id)
	sub, err := st.GetSubmission(ctx, "sub_done")
	if err != nil || sub == nil {
		t.Fatalf("GetSubmission = (%v, %v)", sub, err)
	}
	done := time.Now().UTC()
	sub.State, sub.CompletedAt = model.SubmissionStateCompleted, &done
	if err := st.UpdateSubmission(ctx, sub); err != nil {
		t.Fatal(err)
	}
	// Not listed: a service of another worker, an ended service.
	seedChargedService(t, st, "sub_live", "svc_other", "wrk_other")
	seedOwnedTask(t, st, "svc_failed", id, true, model.TaskStateFailed)

	t.Run("owner", func(t *testing.T) {
		w, env := keyedDo(t, srv, "secretG1", "GET", "/api/v1/workers/"+id+"/services", "")
		if w.Code != http.StatusOK {
			t.Fatalf("services = %d %+v", w.Code, env.Error)
		}
		for _, secret := range []string{"tok-secret-123", "sec-value-456", "hdr-secret-789", "hdr-key-012", "http_headers", "http_credential"} {
			if strings.Contains(w.Body.String(), secret) {
				t.Errorf("answer contains %q: %s", secret, w.Body.String())
			}
		}
		var got []model.AssignedService
		if err := json.Unmarshal(env.Data, &got); err != nil {
			t.Fatal(err)
		}
		want := map[string][2]bool{ // id -> stop_requested, submission_live
			"svc_live": {false, true},
			"svc_stop": {true, true},
			"svc_done": {false, false},
		}
		if len(got) != len(want) {
			t.Fatalf("services = %d entries, want %d: %s", len(got), len(want), env.Data)
		}
		for _, e := range got {
			wf, ok := want[e.Task.ID]
			if !ok {
				t.Errorf("unexpected task %s", e.Task.ID)
				continue
			}
			if e.StopRequested != wf[0] || e.SubmissionLive != wf[1] {
				t.Errorf("%s: stop_requested %v, submission_live %v; want %v, %v", e.Task.ID, e.StopRequested, e.SubmissionLive, wf[0], wf[1])
			}
			if e.Task.State != model.TaskStateRunning || e.Task.ExternalID != id || e.Task.RuntimeHints == nil || e.Task.RuntimeHints.Service == nil {
				t.Errorf("%s: task %+v, want RUNNING on %s with the service spec", e.Task.ID, e.Task, id)
			}
		}
		if got[0].Task.ID != "svc_live" || got[0].Task.Job["model"] != "m" {
			t.Errorf("first entry = %s (job %v), want svc_live with its job", got[0].Task.ID, got[0].Task.Job)
		}
	})
	t.Run("no services: empty list", func(t *testing.T) {
		w, env := keyedDo(t, srv, "secretG1", "GET", "/api/v1/workers/"+idleID+"/services", "")
		if w.Code != http.StatusOK || strings.TrimSpace(string(env.Data)) != "[]" {
			t.Errorf("services = %d %s, want 200 []", w.Code, env.Data)
		}
	})

	for _, c := range []struct {
		name, secret, workerID string
		want                   int
		msg                    string
	}{
		{"another key", "secretB", id, http.StatusForbidden, "not authorized for worker"},
		{"unknown worker", "secretG1", "wrk_" + uuid.New().String(), http.StatusNotFound, ""},
		{"batch worker", "secretA", batchID, http.StatusForbidden, ServicesNeedServiceMode},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, env := keyedDo(t, srv, c.secret, "GET", "/api/v1/workers/"+c.workerID+"/services", "")
			if w.Code != c.want {
				t.Fatalf("services = %d %s, want %d", w.Code, w.Body.String(), c.want)
			}
			if c.msg != "" && (env.Error == nil || !strings.Contains(env.Error.Message, c.msg)) {
				t.Errorf("error = %+v, want a message containing %q", env.Error, c.msg)
			}
		})
	}
}

// A key whose groups were narrowed after registration so that it no longer
// joins the worker's group gets 403 on /services, as on checkout.
func TestWorkerServices_NarrowedKey(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newResumeServer(t, nil)
	raw, key := createDBKey(t, st, "wk_narrow", "g1")
	id, _ := mustRegister(t, srv, raw, resumeBody(nil))
	seedChargedService(t, st, "sub_narrow", "svc", id)
	if w, _ := workerDo(t, srv, raw, "", "GET", "/api/v1/workers/"+id+"/services", ""); w.Code != http.StatusOK {
		t.Fatalf("services before narrowing = %d %s, want 200", w.Code, w.Body.String())
	}

	key.Groups = []string{"g2"}
	if err := st.UpdateWorkerKey(ctx, key); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/services", "/work"} {
		w, env := workerDo(t, srv, raw, "", "GET", "/api/v1/workers/"+id+path, "")
		if w.Code != http.StatusForbidden || env.Error == nil || !strings.Contains(env.Error.Message, "worker key does not allow group: g1") ||
			strings.Contains(w.Body.String(), `"svc"`) {
			t.Errorf("%s after narrowing = %d %s, want 403 (key does not allow group g1)", path, w.Code, w.Body.String())
		}
	}
}

// noGraceStore makes one heartbeat reconcile judge a missing mark as older
// than the grace window (grace 0), without adding a second pass.
type noGraceStore struct{ store.Store }

func (s noGraceStore) ReconcileWorkerTasks(ctx context.Context, workerID string, running []string, _ time.Duration) ([]string, error) {
	return s.Store.ReconcileWorkerTasks(ctx, workerID, running, 0)
}

// A resume does not restart the two-strike rule: a service already marked
// missing before the restart is failed by the resumed worker's first
// heartbeat that omits it once the grace window has passed. (Had the resume
// cleared the mark, this one heartbeat would only set it again and the
// service would stay RUNNING.)
func TestRegisterWorker_ResumeKeepsTwoStrikeClock(t *testing.T) {
	srv, st, _ := newResumeServer(t, func(s store.Store) store.Store { return noGraceStore{s} })
	id, _ := mustRegister(t, srv, "secretG1", resumeBody(resumableField))
	seedChargedService(t, st, "sub_resume", "task_svc", id)
	makeServicesLost(t, st, id)
	if tk := mustTask(t, st, "task_svc"); tk.State != model.TaskStateRunning || tk.ServiceMissingAt == nil {
		t.Fatalf("setup: service %s, missing %v; want RUNNING and marked missing", tk.State, tk.ServiceMissingAt)
	}

	code, data, env := registerWith(t, srv, "secretG1", resumeBody(withFields(resumableField, map[string]any{"worker_id": id})))
	if code != http.StatusCreated || data["resumed"] != true {
		t.Fatalf("resume = %d %v %+v, want 201 resumed", code, data, env.Error)
	}
	inc, _ := data["incarnation"].(string)
	if tk := mustTask(t, st, "task_svc"); tk.State != model.TaskStateRunning {
		t.Fatalf("service = %s right after the resume, want RUNNING", tk.State)
	}

	if w, env := workerDo(t, srv, "secretG1", inc, "PUT", "/api/v1/workers/"+id+"/heartbeat", `{"running_tasks":[]}`); w.Code != http.StatusOK {
		t.Fatalf("heartbeat = %d %+v", w.Code, env.Error)
	}
	if tk := mustTask(t, st, "task_svc"); tk.State != model.TaskStateFailed {
		t.Errorf("service = %s after a heartbeat omitting it past the grace window, want FAILED", tk.State)
	}
}

// gpu_share is applied on the resume path too: a resume rewrites it with the
// registration's checked value (accepted, refused, or not sent).
func TestRegisterWorker_ResumeAppliesGPUShare(t *testing.T) {
	ctx := context.Background()
	srv, st, logs := newResumeServer(t, nil)
	id, _ := mustRegister(t, srv, "secretG1", resumeBody(resumableField))
	seedChargedService(t, st, "sub_resume", "task_svc", id)
	steps := []struct {
		name  string
		extra map[string]any
		want  bool
	}{
		{"accepted", map[string]any{"gpu_share": true}, true},
		{"refused: a device without total memory", map[string]any{"gpu_share": true,
			"gpus": []map[string]any{{"index": 0, "uuid": "GPU-0", "name": "H200", "mem_total_mb": 0}}}, false},
		{"accepted again", map[string]any{"gpu_share": true}, true},
		{"not sent", nil, false},
	}
	for _, s := range steps {
		extra := withFields(resumableField, withFields(map[string]any{"worker_id": id}, s.extra))
		code, data, env := registerWith(t, srv, "secretG1", resumeBody(extra))
		if code != http.StatusCreated || data["id"] != id || data["resumed"] != true {
			t.Fatalf("%s: resume = %d %v %+v, want 201 resumed under %s", s.name, code, data, env.Error, id)
		}
		if echoed, _ := data["gpu_share"].(bool); echoed != s.want {
			t.Errorf("%s: echoed gpu_share %v, want %v", s.name, data["gpu_share"], s.want)
		}
		if w, err := st.GetWorker(ctx, id); err != nil || w == nil || w.GPUShare != s.want {
			t.Errorf("%s: stored worker %+v (%v), want gpu_share %v", s.name, w, err, s.want)
		}
	}
	if !strings.Contains(logs.String(), "reports no total memory") {
		t.Errorf("no WARN for the refused gpu_share:\n%s", logs.String())
	}
}

// A service-mode heartbeat with "gpu_share": false clears a stored
// gpu_share; an absent field keeps it; true never sets it.
func TestWorkerHeartbeat_GPUShare(t *testing.T) {
	tests := []struct {
		name      string
		stored    bool
		body      string
		want      bool
		wantWarns int
	}{
		{"present false clears", true, `{"running_tasks":[],"gpu_share":false}`, false, 1},
		{"absent keeps", true, `{"running_tasks":[]}`, true, 0},
		{"present true keeps", true, `{"running_tasks":[],"gpu_share":true}`, true, 0},
		{"present true does not set", false, `{"running_tasks":[],"gpu_share":true}`, false, 0},
		{"present false on a 0 row", false, `{"running_tasks":[],"gpu_share":false}`, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, st, logs := newResumeServer(t, nil)
			extra := map[string]any{}
			if tt.stored {
				extra["gpu_share"] = true
			}
			id, _ := mustRegister(t, srv, "secretG1", resumeBody(extra))
			if w, env := workerDo(t, srv, "secretG1", "", "PUT", "/api/v1/workers/"+id+"/heartbeat", tt.body); w.Code != http.StatusOK {
				t.Fatalf("heartbeat = %d %+v", w.Code, env.Error)
			}
			if w, err := st.GetWorker(context.Background(), id); err != nil || w == nil || w.GPUShare != tt.want {
				t.Errorf("worker after heartbeat = %+v (%v), want gpu_share %v", w, err, tt.want)
			}
			if n := strings.Count(logs.String(), "gpu_share cleared"); n != tt.wantWarns {
				t.Errorf("%d clear WARN(s), want %d:\n%s", n, tt.wantWarns, logs.String())
			}
		})
	}
}

// A service checked out by a gpu_share row carries its gpu_assignment in the
// checkout answer and in GET /workers/{id}/services.
func TestWorkerServices_CarriesGPUAssignment(t *testing.T) {
	srv, st, _ := newResumeServer(t, nil)
	id, _ := mustRegister(t, srv, "secretG1", resumeBody(map[string]any{
		"gpu_share": true,
		"gpus":      []map[string]any{{"index": 0, "uuid": "GPU-0", "name": "H200", "mem_total_mb": 98304}},
	}))
	ensureLiveSubmission(t, st, "sub_share")
	tk := serviceTask("sub_share", "svc_share")
	tk.RuntimeHints.WorkerGroup = "g1"
	tk.RuntimeHints.GPUMemoryMB = 24576
	if err := st.CreateTask(context.Background(), tk); err != nil {
		t.Fatal(err)
	}
	want := []model.GPUAssignment{{UUID: "GPU-0", MemMB: 24576}}

	w, env := keyedDo(t, srv, "secretG1", "GET", "/api/v1/workers/"+id+"/work", "")
	if w.Code != http.StatusOK {
		t.Fatalf("checkout = %d %s", w.Code, w.Body.String())
	}
	var got model.Task
	if err := json.Unmarshal(env.Data, &got); err != nil || got.ID != "svc_share" || !reflect.DeepEqual(got.GPUAssignment, want) {
		t.Fatalf("checkout answer = %s (%v), want svc_share with assignment %+v", env.Data, err, want)
	}

	w, env = keyedDo(t, srv, "secretG1", "GET", "/api/v1/workers/"+id+"/services", "")
	if w.Code != http.StatusOK {
		t.Fatalf("services = %d %s", w.Code, w.Body.String())
	}
	var services []model.AssignedService
	if err := json.Unmarshal(env.Data, &services); err != nil || len(services) != 1 {
		t.Fatalf("services = %s (%v), want one entry", env.Data, err)
	}
	if !reflect.DeepEqual(services[0].Task.GPUAssignment, want) {
		t.Errorf("services entry assignment = %+v, want %+v", services[0].Task.GPUAssignment, want)
	}
}
