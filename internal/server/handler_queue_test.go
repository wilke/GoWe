package server

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/queuepause"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/internal/ui"
	"github.com/me/gowe/pkg/model"
)

const queuePath = "/api/v1/admin/queue"

// seedQueueWorker stores an online worker of group.
func seedQueueWorker(t *testing.T, st store.Store, id, group string, service bool) {
	t.Helper()
	now := time.Now().UTC()
	if err := st.CreateWorker(context.Background(), &model.Worker{
		ID: id, Name: "n-" + id, Group: group, State: model.WorkerStateOnline, Runtime: model.RuntimeApptainer,
		LastSeen: now, RegisteredAt: now, ServiceMode: service,
	}); err != nil {
		t.Fatal(err)
	}
}

// GET and PUT /api/v1/admin/queue: server admins only; every change is
// logged with the admin and shown with who made it.
func TestAdminQueue(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newManagedGroupServer(t) // g: manager mgr
	logs := captureLogs(srv)
	robotToken, _ := mintServiceToken(t, st, "robot", nil)
	seedQueueWorker(t, st, "wrk_g", "g", false)
	seedQueueWorker(t, st, "wrk_d", "default", false)
	seedQueueWorker(t, st, "wrk_s", "g", true)
	worker, running := model.ExecutorTypeWorker, model.TaskStateRunning
	seedActiveTask(t, st, "sub_1", "", "t_g1", "plain", "g", worker, running, "wrk_g", false)
	seedActiveTask(t, st, "sub_1", "", "t_g2", "plain", "g", worker, running, "wrk_g", false)
	seedActiveTask(t, st, "sub_1", "", "t_d", "plain", "", worker, running, "wrk_d", false)
	seedActiveTask(t, st, "sub_1", "", "t_svc", "plain", "g", worker, running, "wrk_s", true)
	seedActiveTask(t, st, "sub_1", "", "t_local", "plain", "", model.ExecutorTypeLocal, running, "", false)

	for name, token := range map[string]string{"anonymous": "", "user": plainToken, "group manager": mgrToken, "service identity": robotToken} {
		if w, _ := mgDo(t, srv, "GET", queuePath, "", token); w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized {
			t.Errorf("%s: GET = %d", name, w.Code)
		}
		if w, _ := mgDo(t, srv, "PUT", queuePath, `{"scope":"server","paused":true}`, token); w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized {
			t.Errorf("%s: PUT = %d", name, w.Code)
		}
	}
	for _, a := range []ui.GroupActor{{}, {Username: "mgr"}} {
		if _, err := srv.SetQueuePause(ctx, a, model.QueuePauseRequest{Scope: "server", Paused: true}); ui.AsGroupError(err) == nil || ui.AsGroupError(err).Kind != ui.GroupErrForbidden {
			t.Errorf("SetQueuePause by %+v: %v", a, err)
		}
		if _, err := srv.QueueStatus(ctx, a); ui.AsGroupError(err) == nil || ui.AsGroupError(err).Kind != ui.GroupErrForbidden {
			t.Errorf("QueueStatus by %+v: %v", a, err)
		}
	}
	for body, want := range map[string]int{
		`{"scope":"server"}`:                             http.StatusBadRequest,
		`{"scope":"server","paused":true,"x":1}`:         http.StatusBadRequest,
		`{"scope":"server","name":"g","paused":true}`:    http.StatusBadRequest,
		`{"scope":"cluster","paused":true}`:              http.StatusBadRequest,
		`{"scope":"group","paused":true}`:                http.StatusBadRequest,
		`{"scope":"group","name":"a b","paused":true}`:   http.StatusBadRequest,
		`{"scope":"worker","paused":true}`:               http.StatusBadRequest,
		`{"scope":"worker","name":"nope","paused":true}`: http.StatusNotFound,
	} {
		if w, _ := mgDo(t, srv, "PUT", queuePath, body, adminAuthToken); w.Code != want {
			t.Errorf("PUT %s = %d %s, want %d", body, w.Code, w.Body.String(), want)
		}
	}
	if pause, err := queuepause.Load(ctx, st); err != nil || pause.Server || len(pause.Groups) > 0 || pause.SubmissionsStopped {
		t.Fatalf("refused requests changed the state: %+v, %v", pause, err)
	}
	if strings.Contains(logs.String(), "queue pause changed") {
		t.Errorf("a refused change was logged: %s", logs)
	}

	put := func(body string) model.QueueStatus {
		t.Helper()
		w, env := mgDo(t, srv, "PUT", queuePath, body, adminAuthToken)
		if w.Code != http.StatusOK {
			t.Fatalf("PUT %s = %d %s", body, w.Code, w.Body.String())
		}
		return decode[model.QueueStatus](t, env)
	}
	got := put(`{"scope":"group","name":"g","paused":true}`)
	if len(got.Groups) != 1 || got.Groups[0].Group != "g" || got.Groups[0].Running != 2 || got.Groups[0].ChangedBy != "admin" || got.Groups[0].ChangedAt == nil {
		t.Errorf("groups = %+v", got.Groups)
	}
	if got.Running.Total != 3 || got.Running.Groups["g"] != 2 || got.Running.Groups["default"] != 1 || got.Running.OtherExecutors != 1 {
		t.Errorf("running = %+v", got.Running)
	}
	if got.OnlineBatchWorkers == nil || *got.OnlineBatchWorkers != 1 {
		t.Errorf("online batch workers of g = %v, want 1", got.OnlineBatchWorkers)
	}
	for _, want := range []string{`"queue pause changed"`, "admin=admin", "scope=group", "name=g", "paused=true"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %s: %s", want, logs)
		}
	}
	got = put(`{"scope":"worker","name":"wrk_g","paused":true}`)
	if len(got.Workers) != 1 || got.Workers[0].ID != "wrk_g" || got.Workers[0].Running != 2 || got.Workers[0].ChangedBy != "admin" || got.OnlineBatchWorkers != nil {
		t.Errorf("workers = %+v, online %v", got.Workers, got.OnlineBatchWorkers)
	}
	got = put(`{"scope":"group","name":"g","paused":false}`)
	if len(got.Groups) != 0 || got.OnlineBatchWorkers == nil || *got.OnlineBatchWorkers != 0 {
		t.Errorf("after the resume: groups %+v, online %v; want none and 0 (wrk_g is paused itself)", got.Groups, got.OnlineBatchWorkers)
	}
	put(`{"scope":"submissions","paused":true}`)
	got = put(`{"scope":"server","paused":true}`)
	if !got.Server.Paused || !got.Submissions.Paused || got.OnlineBatchWorkers == nil || *got.OnlineBatchWorkers != 1 {
		t.Errorf("status = %+v", got)
	}

	// Health: to authenticated callers only.
	w, env := mgDo(t, srv, "GET", "/api/v1/health", "", plainToken)
	if w.Code != http.StatusOK || !strings.Contains(string(env.Data), `"queue":{"paused":true,"paused_groups":[],"submissions_stopped":true}`) {
		t.Errorf("health = %d %s", w.Code, env.Data)
	}
	if w, _ := mgDo(t, srv, "GET", "/api/v1/health", "", ""); strings.Contains(w.Body.String(), `"queue"`) {
		t.Errorf("health without credentials names the queue: %s", w.Body.String())
	}

	put(`{"scope":"server","paused":false}`)
	w, env = mgDo(t, srv, "GET", queuePath, "", adminAuthToken)
	if st := decode[model.QueueStatus](t, env); w.Code != http.StatusOK || st.Server.Paused || st.Server.ChangedBy != "admin" || st.OnlineBatchWorkers != nil {
		t.Errorf("GET = %d %+v", w.Code, st)
	}
}

// A resume of the server or a group needs an online worker unless forced: a
// batch worker anywhere (as the scheduler counts them) and, for a group, any
// worker of the group. Paused workers count; what is not paused is never
// refused.
func TestAdminQueue_ResumeNeedsWorkers(t *testing.T) {
	online := model.WorkerStateOnline
	batch := &model.Worker{ID: "wrk_batch", Group: "g", State: online}
	other := &model.Worker{ID: "wrk_other", Group: "default", State: online}
	service := &model.Worker{ID: "wrk_svc", Group: "g", State: online, ServiceMode: true}
	exclusive := &model.Worker{ID: "wrk_excl", Group: "g", State: online, RouteLabels: []string{"a=b"}, ExclusiveLabels: []string{"a=b"}}
	offline := &model.Worker{ID: "wrk_off", Group: "g", State: model.WorkerStateOffline}
	const noBatch, noGroup = "no batch worker is online on this server", `no worker of group "g" is online`
	for _, c := range []struct {
		name          string
		workers       []*model.Worker
		pauseWorkers  bool
		server, group string // refusal of the scope ("" = allowed)
	}{
		{"no worker", nil, false, noBatch, noBatch},
		{"offline worker", []*model.Worker{offline}, false, noBatch, noBatch},
		{"only a service worker", []*model.Worker{service}, false, noBatch, noBatch},
		{"only an exclusive worker", []*model.Worker{exclusive}, false, noBatch, noBatch},
		{"batch worker of another group", []*model.Worker{other, offline}, false, "", noGroup},
		{"service-only group", []*model.Worker{other, service}, false, "", ""},
		{"exclusive-only group", []*model.Worker{other, exclusive}, false, "", ""},
		{"batch worker of the group", []*model.Worker{batch}, false, "", ""},
		{"paused batch worker of the group", []*model.Worker{batch}, true, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			srv, st, _ := newManagedGroupServer(t)
			logs := captureLogs(srv)
			for _, w := range c.workers {
				cp := *w
				cp.Name, cp.Runtime, cp.LastSeen, cp.RegisteredAt = w.ID, model.RuntimeApptainer, time.Now().UTC(), time.Now().UTC()
				if err := st.CreateWorker(ctx, &cp); err != nil {
					t.Fatal(err)
				}
				if _, err := st.SetWorkerPaused(ctx, w.ID, c.pauseWorkers, "root"); err != nil {
					t.Fatal(err)
				}
			}
			for _, scope := range []struct{ body, key, refusal string }{
				{`"scope":"server"`, queuepause.ServerKey, c.server},
				{`"scope":"group","name":"g"`, queuepause.GroupKey("g"), c.group},
			} {
				put := func(rest string) (int, envelope) {
					w, env := mgDo(t, srv, "PUT", queuePath, "{"+scope.body+","+rest+"}", adminAuthToken)
					return w.Code, env
				}
				value := func() string {
					v, _, err := st.GetServerSetting(ctx, scope.key)
					if err != nil {
						t.Fatal(err)
					}
					return v
				}
				// Not paused: a no-op, not refused, stored or logged.
				logs.Reset()
				if code, env := put(`"paused":false`); code != http.StatusOK || value() != "" || strings.Contains(logs.String(), "queue pause changed") {
					t.Errorf("%s: no-op resume = %d %+v, stored %q, log %s", scope.body, code, env.Error, value(), logs)
				}
				if code, _ := put(`"paused":true`); code != http.StatusOK || value() != "true" {
					t.Fatalf("%s: pause = %d", scope.body, code)
				}
				code, env := put(`"paused":false`)
				if scope.refusal == "" {
					if code != http.StatusOK || value() != "false" {
						t.Errorf("%s: resume = %d %+v, want 200", scope.body, code, env.Error)
					}
					continue
				}
				if code != http.StatusConflict || env.Error == nil || env.Error.Code != model.ErrConflict || value() != "true" ||
					!strings.Contains(env.Error.Message, scope.refusal) || !strings.Contains(env.Error.Message, "--force") {
					t.Errorf("%s: resume = %d %+v (stored %q), want 409 %q", scope.body, code, env.Error, value(), scope.refusal)
				}
				if code, env := put(`"paused":false,"force":true`); code != http.StatusOK || value() != "false" {
					t.Errorf("%s: forced resume = %d %+v", scope.body, code, env.Error)
				}
			}
			// The other scopes are never refused.
			for _, on := range []string{"true", "false"} {
				if w, _ := mgDo(t, srv, "PUT", queuePath, `{"scope":"submissions","paused":`+on+`}`, adminAuthToken); w.Code != http.StatusOK {
					t.Errorf("submissions paused=%s: %d", on, w.Code)
				}
			}
		})
	}
}

// The fleet page shows the refusal of a resume and offers the force box.
func TestUIQueueControls_ResumeWithoutWorkers(t *testing.T) {
	srv, st, _ := newManagedGroupServer(t)
	setUserRole(t, st, "admin", model.RoleAdmin)
	admin := uiCookie(t, st, "admin", true)
	const box = "resume without workers</label>"
	form := url.Values{"scope": {"group"}, "name": {"g"}, "paused": {"true"}}
	if strings.Contains(uiDo(t, srv, "GET", "/admin/fleet", nil, admin).Body.String(), box) {
		t.Error("force box without a pause")
	}
	wantRedirect(t, "pause", uiDo(t, srv, "POST", "/admin/queue", form, admin), "/admin/fleet")
	if !strings.Contains(uiDo(t, srv, "GET", "/admin/fleet", nil, admin).Body.String(), box) {
		t.Error("no force box on a paused group")
	}
	form.Set("paused", "false")
	w := uiDo(t, srv, "POST", "/admin/queue", form, admin)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "no batch worker is online") {
		t.Errorf("resume = %d %s", w.Code, w.Body.String())
	}
	form.Set("force", "true")
	wantRedirect(t, "forced resume", uiDo(t, srv, "POST", "/admin/queue", form, admin), "/admin/fleet")
}

// While submissions are stopped nothing creates or restarts a submission,
// not even an admin; a dry run and a recompute inside a running submission
// go on.
func TestSubmissionsStopped(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newManagedGroupServer(t)
	wfID := createTestWorkflow(t, srv)
	create := `{"workflow_id":"` + wfID + `","inputs":{"reads_r1":"a","reads_r2":"b","scientific_name":"E. coli","taxonomy_id":562}}`
	seed := func(sub string, state model.SubmissionState) {
		t.Helper()
		seedActiveTask(t, st, sub, "", "t_"+sub, "admin", "", model.ExecutorTypeWorker, model.TaskStateFailed, "", false)
		s, err := st.GetSubmission(ctx, sub)
		if err != nil {
			t.Fatal(err)
		}
		s.State = state
		if err := st.UpdateSubmission(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	seed("sub_failed", model.SubmissionStateFailed)
	seed("sub_running", model.SubmissionStateRunning)
	setUserRole(t, st, "admin", model.RoleAdmin)
	cookie := uiCookie(t, st, "admin", true)
	count := func() int {
		t.Helper()
		_, n, err := st.ListSubmissions(ctx, model.ListOptions{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if w, _ := mgDo(t, srv, "PUT", queuePath, `{"scope":"submissions","paused":true}`, adminAuthToken); w.Code != http.StatusOK {
		t.Fatalf("stop = %d %s", w.Code, w.Body.String())
	}
	before := count()

	for _, token := range []string{adminAuthToken, ""} {
		w, env := mgDo(t, srv, "POST", "/api/v1/submissions/", create, token)
		if w.Code != http.StatusServiceUnavailable || env.Error == nil || env.Error.Code != model.ErrUnavailable || env.Error.Message != queuepause.SubmissionsStopped {
			t.Errorf("create = %d %s", w.Code, w.Body.String())
		}
	}
	if w, _ := mgDo(t, srv, "POST", "/api/v1/submissions/?dry_run=true", create, adminAuthToken); w.Code != http.StatusOK {
		t.Errorf("dry run = %d %s", w.Code, w.Body.String())
	}
	if w, _ := mgDo(t, srv, "PUT", "/api/v1/submissions/sub_failed/retry", "", adminAuthToken); w.Code != http.StatusServiceUnavailable {
		t.Errorf("retry = %d %s", w.Code, w.Body.String())
	}
	w := uiDo(t, srv, "POST", "/submissions", url.Values{"workflow_id": {wfID}}, cookie)
	if loc := w.Header().Get("Location"); w.Code != http.StatusSeeOther || !strings.Contains(loc, "error=UNAVAILABLE") {
		t.Errorf("UI create = %d to %q", w.Code, loc)
	}
	for _, path := range []string{"/submissions/sub_failed/resume", "/submissions/sub_failed/recompute-failed", "/submissions/sub_failed/tasks/t_sub_failed/recompute"} {
		if w := uiDo(t, srv, "POST", path, url.Values{}, cookie); w.Code != http.StatusServiceUnavailable || w.Body.String() != queuepause.SubmissionsStopped {
			t.Errorf("%s = %d %q", path, w.Code, w.Body.String())
		}
	}
	if n := count(); n != before {
		t.Errorf("submissions %d -> %d", before, n)
	}
	if s, _ := st.GetSubmission(ctx, "sub_failed"); s.State != model.SubmissionStateFailed {
		t.Errorf("sub_failed is %s", s.State)
	}
	if tk, _ := st.GetTask(ctx, "t_sub_failed"); tk.State != model.TaskStateFailed {
		t.Errorf("t_sub_failed is %s", tk.State)
	}
	// A submission that is not FAILED keeps its own answer.
	if w, env := mgDo(t, srv, "PUT", "/api/v1/submissions/sub_running/retry", "", adminAuthToken); w.Code != http.StatusConflict || !strings.Contains(env.Error.Message, "only FAILED") {
		t.Errorf("retry of a running submission = %d %s, want 409", w.Code, w.Body.String())
	}
	if w := uiDo(t, srv, "POST", "/submissions/sub_running/tasks/t_sub_running/recompute", url.Values{}, cookie); w.Code != http.StatusOK {
		t.Errorf("recompute in a running submission = %d %q", w.Code, w.Body.String())
	}

	if w, _ := mgDo(t, srv, "PUT", queuePath, `{"scope":"submissions","paused":false}`, adminAuthToken); w.Code != http.StatusOK {
		t.Fatalf("accept = %d", w.Code)
	}
	if w := uiDo(t, srv, "POST", "/submissions/sub_failed/resume", url.Values{}, cookie); w.Code != http.StatusOK {
		t.Errorf("resume afterwards = %d %q", w.Code, w.Body.String())
	}
	if w, _ := mgDo(t, srv, "POST", "/api/v1/submissions/", create, adminAuthToken); w.Code != http.StatusCreated {
		t.Errorf("create afterwards = %d %s", w.Code, w.Body.String())
	}
}

// The fleet page's controls: an admin pauses a group and a worker, every
// page of a signed-in user shows the banner, a cross-site POST is refused.
func TestUIQueueControls(t *testing.T) {
	srv, st, _ := newManagedGroupServer(t)
	seedQueueWorker(t, st, "wrk_g", "g", false)
	setUserRole(t, st, "admin", model.RoleAdmin)
	admin, plain := uiCookie(t, st, "admin", true), uiCookie(t, st, "plain", false)
	form := func(scope, name, paused string) url.Values {
		return url.Values{"scope": {scope}, "name": {name}, "paused": {paused}}
	}
	const banner = "Paused worker groups: g."

	wantStatus(t, "plain user", uiDo(t, srv, "POST", "/admin/queue", form("server", "", "true"), plain), http.StatusForbidden)
	wantStatus(t, "no paused value", uiDo(t, srv, "POST", "/admin/queue", form("server", "", ""), admin), http.StatusBadRequest)
	page := uiDo(t, srv, "GET", "/admin/fleet", nil, admin)
	wantStatus(t, "fleet page", page, http.StatusOK)
	for _, want := range []string{"Whole server", "New submissions", "Group g", `name="name" value="wrk_g"`} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("fleet page lacks %q", want)
		}
	}
	if strings.Contains(page.Body.String(), "Paused worker groups") {
		t.Error("banner without a pause")
	}

	wantRedirect(t, "pause group", uiDo(t, srv, "POST", "/admin/queue", form("group", "g", "true"), admin), "/admin/fleet")
	wantRedirect(t, "pause worker", uiDo(t, srv, "POST", "/admin/queue", form("worker", "wrk_g", "true"), admin), "/admin/fleet")
	if w, _ := st.GetWorker(context.Background(), "wrk_g"); !w.Paused || w.PausedBy != "admin" {
		t.Errorf("worker = paused %v by %q", w.Paused, w.PausedBy)
	}
	for name, w := range map[string]string{
		"fleet page": uiDo(t, srv, "GET", "/admin/fleet", nil, admin).Body.String(),
		"dashboard":  uiDo(t, srv, "GET", "/", nil, plain).Body.String(),
	} {
		if !strings.Contains(w, banner) {
			t.Errorf("%s: no banner", name)
		}
	}
	if w := uiDo(t, srv, "GET", "/admin/fleet", nil, admin).Body.String(); !strings.Contains(w, "paused, 0 running") {
		t.Error("fleet page does not show the paused worker")
	}
	if w := uiDo(t, srv, "GET", "/login", nil, nil).Body.String(); strings.Contains(w, banner) {
		t.Error("the login page names the paused groups")
	}
	wantRedirect(t, "resume group", uiDo(t, srv, "POST", "/admin/queue", form("group", "g", "false"), admin), "/admin/fleet")
	if w := uiDo(t, srv, "GET", "/", nil, plain).Body.String(); strings.Contains(w, banner) {
		t.Error("banner after the resume")
	}
}

// A service worker that restarts while the queue and the worker itself are
// paused is told its running services, but gets no new one; its pause stays.
func TestServiceWorker_AdoptsDuringPause(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newResumeServer(t, nil)
	id, _ := mustRegister(t, srv, "secretG1", resumeBody(map[string]any{"resumable": true}))
	seedChargedService(t, st, "sub_1", "task_svc", id)
	ensureLiveSubmission(t, st, "sub_2")
	queued := serviceTask("sub_2", "task_new")
	queued.RuntimeHints.WorkerGroup, queued.RuntimeHints.RequiresGPU, queued.RuntimeHints.GPUs = "g1", false, 0
	if err := st.CreateTask(ctx, queued); err != nil {
		t.Fatal(err)
	}
	if err := st.SetServerSetting(ctx, queuepause.ServerKey, "true", "root"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetWorkerPaused(ctx, id, true, "root"); err != nil {
		t.Fatal(err)
	}

	again, inc := mustRegister(t, srv, "secretG1", resumeBody(map[string]any{"resumable": true, "worker_id": id}))
	if again != id {
		t.Fatalf("registered as %s, want the row %s resumed", again, id)
	}
	w, env := workerDo(t, srv, "secretG1", inc, "GET", "/api/v1/workers/"+id+"/services", "")
	services := decode[[]model.AssignedService](t, env)
	if w.Code != http.StatusOK || len(services) != 1 || services[0].Task.ID != "task_svc" {
		t.Errorf("services = %d %s, want task_svc", w.Code, env.Data)
	}
	checkout := func() int {
		w, _ := workerDo(t, srv, "secretG1", inc, "GET", "/api/v1/workers/"+id+"/work", "")
		return w.Code
	}
	if code := checkout(); code != http.StatusNoContent {
		t.Errorf("checkout during the pause = %d, want 204", code)
	}
	if err := st.SetServerSetting(ctx, queuepause.ServerKey, "false", "root"); err != nil {
		t.Fatal(err)
	}
	if code := checkout(); code != http.StatusNoContent {
		t.Errorf("checkout with only the worker paused = %d, want 204", code)
	}
	if _, err := st.SetWorkerPaused(ctx, id, false, "root"); err != nil {
		t.Fatal(err)
	}
	if code := checkout(); code != http.StatusOK {
		t.Errorf("checkout after the resume = %d, want 200", code)
	}
}
