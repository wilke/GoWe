package store

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// A service-mode worker restarted while its services kept running takes its
// row up again (ResumeServiceWorker) and reads which services it holds
// (RunningServicesForWorker).

// resumableWorker returns a service-mode worker wrk_s of group svcGroup on
// host-1 with one GPU, bound to key-1, last seen an hour ago, modified by
// mod.
func resumableWorker(mod func(w *model.Worker)) *model.Worker {
	return svcWorker("wrk_s", true, func(w *model.Worker) {
		oneGPU(w)
		w.HostID, w.KeyID = "host-1", "key-1"
		w.LastSeen = time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
		w.RegisteredAt = w.LastSeen
		w.CurrentTask = "svc"
		if mod != nil {
			mod(w)
		}
	})
}

// seedLostService stores a RUNNING service svc of wrk_s charged one GPU,
// marks it missing (a heartbeat omitted it) and then lost (the reaper found
// wrk_s silent: offline). wrk_s must exist and be stale.
func seedLostService(t *testing.T, st *SQLStore) {
	t.Helper()
	seedRunningOn(t, st, "svc", "wrk_s", true, 4, 1)
	setServiceMissingAt(t, st, "svc", time.Now().UTC().Add(-10*time.Minute))
	if _, _, err := st.ReapStaleWorkers(context.Background(), time.Minute); err != nil {
		t.Fatal(err)
	}
	tk := mustGetTask(t, st, "svc")
	if tk.ServiceLostAt == nil || tk.ServiceMissingAt == nil {
		t.Fatalf("setup: lost %v, missing %v; want both set", tk.ServiceLostAt, tk.ServiceMissingAt)
	}
}

// registration returns what a new registration of the service-mode worker
// wrk_s would store: same identity (name, group, host id), new values.
func registration(mod func(w *model.Worker)) *model.Worker {
	now := time.Now().UTC().Truncate(time.Millisecond)
	w := &model.Worker{
		ID: "wrk_s", Name: "wrk_s", Hostname: "new-host.example", Group: svcGroup, State: model.WorkerStateOnline,
		Runtime: model.RuntimeApptainer, Version: "v2", Labels: map[string]string{"restarted": "yes"},
		Datasets: map[string]string{"ds": "/data"}, LastSeen: now, RegisteredAt: now, KeyID: "key-2",
		HostID: "host-1", ServiceMode: true, PeerAddr: "192.0.2.7", GPUShare: true,
		GPUEnabled: true, GPUs: []model.GPUInfo{
			{Index: 0, UUID: "GPU-0", Name: "H200", MemTotalMB: 141000},
			{Index: 1, UUID: "GPU-1", Name: "H200", MemTotalMB: 141000},
		},
		Slots: intP(2), MaxCPUs: intP(32), MaxMemMB: int64P(128000), DefaultTaskCores: intP(2),
	}
	if mod != nil {
		mod(w)
	}
	return w
}

// checkUnchanged fails unless the worker row wrk_s equals before (gpu_share
// included: registration sets it, resumableWorker does not) and its service
// svc is still RUNNING, charged one GPU, lost and missing.
func checkUnchanged(t *testing.T, st *SQLStore, before *model.Worker) {
	t.Helper()
	after, err := st.GetWorker(context.Background(), "wrk_s")
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Errorf("worker changed:\nbefore %+v\nafter  %+v (%v)", before, after, err)
	}
	if after != nil && after.GPUShare != before.GPUShare {
		t.Errorf("gpu_share changed from %v to %v", before.GPUShare, after.GPUShare)
	}
	if tk := checkServiceRunning(t, st, "svc", "wrk_s", 1); tk.ServiceLostAt == nil || tk.ServiceMissingAt == nil {
		t.Errorf("service lost %v, missing %v; want both kept", tk.ServiceLostAt, tk.ServiceMissingAt)
	}
}

func TestResumeServiceWorker_KeepsServices(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	old := resumableWorker(nil)
	mustCreateWorker(t, st, old)
	seedLostService(t, st)
	missingBefore := mustGetTask(t, st, "svc").ServiceMissingAt

	reg := registration(func(w *model.Worker) { w.Incarnation = "inc-1" })
	got, err := st.ResumeServiceWorker(ctx, reg, "key-1")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Outcome != ResumeOutcomeResumed || got.RunningServices != 1 || got.ChargedGPUs != 1 || got.WasOnline {
		t.Fatalf("ResumeServiceWorker = %+v, want resumed, was offline, 1 running service charged 1 GPU", got)
	}

	w, err := st.GetWorker(ctx, "wrk_s")
	if err != nil || w == nil {
		t.Fatalf("GetWorker = (%v, %v)", w, err)
	}
	if w.State != model.WorkerStateOnline || w.Hostname != reg.Hostname || w.Version != "v2" || w.KeyID != "key-2" ||
		w.Runtime != model.RuntimeApptainer || w.PeerAddr != "192.0.2.7" || len(w.GPUs) != 2 ||
		w.Slots == nil || *w.Slots != 2 || w.DefaultTaskCores == nil || *w.DefaultTaskCores != 2 ||
		w.Labels["restarted"] != "yes" || w.Datasets["ds"] != "/data" || !w.LastSeen.Equal(reg.LastSeen) ||
		w.Incarnation != "inc-1" {
		t.Errorf("worker after resume = %+v, want the registration's values", w)
	}
	if w.Name != old.Name || w.Group != old.Group || w.HostID != "host-1" || !w.ServiceMode ||
		!w.RegisteredAt.Equal(old.RegisteredAt) || w.CurrentTask != "svc" {
		t.Errorf("worker identity after resume = %+v, want name/group/host/service mode/registered_at/current_task kept", w)
	}

	// service_lost_at is cleared (a sign of life); service_missing_at stays,
	// for the worker's heartbeat to clear or the grace window to fail.
	tk := checkServiceRunning(t, st, "svc", "wrk_s", 1)
	if tk.ServiceLostAt != nil {
		t.Errorf("service lost %v after resume; want cleared", tk.ServiceLostAt)
	}
	if tk.ServiceMissingAt == nil || !tk.ServiceMissingAt.Equal(*missingBefore) {
		t.Errorf("service missing %v after resume; want kept at %v", tk.ServiceMissingAt, missingBefore)
	}

	// A resume without an incarnation stores none (NULL).
	got, err = st.ResumeServiceWorker(ctx, registration(func(w *model.Worker) { w.KeyID = "key-1" }), "key-2")
	if err != nil || got == nil || got.Outcome != ResumeOutcomeResumed || !got.WasOnline {
		t.Fatalf("second ResumeServiceWorker = (%+v, %v), want resumed, was online", got, err)
	}
	var isNull bool
	if err := st.db.QueryRowContext(ctx, `SELECT incarnation IS NULL FROM workers WHERE id = ?`, "wrk_s").Scan(&isNull); err != nil || !isNull {
		t.Errorf("incarnation IS NULL = %v (%v), want true", isNull, err)
	}
}

// workers.incarnation exists, CreateWorker stores an empty incarnation as
// NULL and any other verbatim, and every worker read returns it.
func TestWorkerIncarnation_RoundTrip(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if !hasColumn(t, st, "workers", "incarnation") {
		t.Fatal("column workers.incarnation missing")
	}
	mustCreateWorker(t, st, svcWorker("wrk_none", true, nil))
	mustCreateWorker(t, st, svcWorker("wrk_inc", true, func(w *model.Worker) { w.Incarnation = "inc-7" }))
	for id, want := range map[string]string{"wrk_none": "", "wrk_inc": "inc-7"} {
		var isNull bool
		if err := st.db.QueryRowContext(ctx, `SELECT incarnation IS NULL FROM workers WHERE id = ?`, id).Scan(&isNull); err != nil || isNull != (want == "") {
			t.Errorf("%s: incarnation IS NULL = %v (%v), want %v", id, isNull, err, want == "")
		}
		if w, err := st.GetWorker(ctx, id); err != nil || w == nil || w.Incarnation != want {
			t.Errorf("GetWorker(%s) = %+v, %v; want incarnation %q", id, w, err, want)
		}
	}
	all, err := st.ListWorkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range all {
		if w.ID == "wrk_inc" && w.Incarnation != "inc-7" {
			t.Errorf("ListWorkers: wrk_inc incarnation %q, want inc-7", w.Incarnation)
		}
	}
}

// A keyless row (key_id ”) is resumed with expected key ”.
func TestResumeServiceWorker_KeylessRow(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	mustCreateWorker(t, st, resumableWorker(func(w *model.Worker) { w.KeyID = "" }))
	seedLostService(t, st)

	if got, err := st.ResumeServiceWorker(ctx, registration(nil), "key-1"); err != nil || got == nil || got.Outcome != ResumeOutcomeNoMatch {
		t.Fatalf("ResumeServiceWorker(expected key-1) = (%+v, %v), want no match", got, err)
	}
	got, err := st.ResumeServiceWorker(ctx, registration(nil), "")
	if err != nil || got == nil || got.Outcome != ResumeOutcomeResumed {
		t.Fatalf("ResumeServiceWorker(expected '') = (%+v, %v), want resumed", got, err)
	}
	if w, err := st.GetWorker(ctx, "wrk_s"); err != nil || w == nil || w.KeyID != "key-2" {
		t.Errorf("worker = %+v, %v; want key-2", w, err)
	}
}

// Any identity mismatch, a stored key other than the expected one, or a row
// that is gone resumes nothing and changes neither the row nor its services.
func TestResumeServiceWorker_IdentityMismatch(t *testing.T) {
	tests := []struct {
		name     string
		old      func(w *model.Worker) // the stored row
		reg      func(w *model.Worker) // the registration
		expected string                // expected stored key id; "" = key-1
	}{
		{"batch row", func(w *model.Worker) { w.ServiceMode = false }, nil, ""},
		{"other name", nil, func(w *model.Worker) { w.Name = "other" }, ""},
		{"other group", nil, func(w *model.Worker) { w.Group = "other" }, ""},
		{"other host id", nil, func(w *model.Worker) { w.HostID = "host-2" }, ""},
		{"stored host id empty", func(w *model.Worker) { w.HostID = "" }, nil, ""},
		{"both host ids empty", func(w *model.Worker) { w.HostID = "" }, func(w *model.Worker) { w.HostID = "" }, ""},
		{"registration host id empty", nil, func(w *model.Worker) { w.HostID = "" }, ""},
		{"unknown id", nil, func(w *model.Worker) { w.ID = "wrk_gone" }, ""},
		{"stored key changed", nil, nil, "key-other"},
		{"keyless expected, row bound to a key", func(w *model.Worker) { w.KeyID = "key-new" }, nil, "-"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			mustCreateWorker(t, st, resumableWorker(tt.old))
			seedLostService(t, st)
			before, err := st.GetWorker(ctx, "wrk_s")
			if err != nil || before == nil {
				t.Fatalf("GetWorker = (%v, %v)", before, err)
			}

			expected := tt.expected
			switch expected {
			case "":
				expected = "key-1"
			case "-":
				expected = ""
			}
			got, err := st.ResumeServiceWorker(ctx, registration(tt.reg), expected)
			if err != nil || got == nil || got.Outcome != ResumeOutcomeNoMatch {
				t.Fatalf("ResumeServiceWorker = (%+v, %v), want no match", got, err)
			}
			checkUnchanged(t, st, before)
		})
	}
}

// While the row holds a RUNNING service charged GPUs, the registration's GPU
// inventory must contain every GPU UUID of the stored one (it may hold
// more); otherwise nothing changes, the stored inventory included.
func TestResumeServiceWorker_GPUInventory(t *testing.T) {
	gpu := func(i int, uuid string) model.GPUInfo {
		return model.GPUInfo{Index: i, UUID: uuid, Name: "H200", MemTotalMB: 141000}
	}
	tests := []struct {
		name string
		gpus []model.GPUInfo
		want ServiceWorkerResumeOutcome
	}{
		{"superset", []model.GPUInfo{gpu(0, "GPU-0"), gpu(1, "GPU-1")}, ResumeOutcomeResumed},
		{"same", []model.GPUInfo{gpu(3, "GPU-0")}, ResumeOutcomeResumed},
		{"disjoint, same size", []model.GPUInfo{gpu(0, "GPU-9")}, ResumeOutcomeRefusedGPUs},
		{"no inventory", nil, ResumeOutcomeRefusedGPUs},
		{"empty inventory", []model.GPUInfo{}, ResumeOutcomeRefusedGPUs},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			mustCreateWorker(t, st, resumableWorker(nil))
			seedLostService(t, st)
			before, err := st.GetWorker(ctx, "wrk_s")
			if err != nil || before == nil {
				t.Fatalf("GetWorker = (%v, %v)", before, err)
			}

			got, err := st.ResumeServiceWorker(ctx, registration(func(w *model.Worker) {
				w.GPUs, w.GPUEnabled = tt.gpus, tt.gpus != nil
			}), "key-1")
			if err != nil || got == nil || got.Outcome != tt.want {
				t.Fatalf("ResumeServiceWorker = (%+v, %v), want outcome %d", got, err, tt.want)
			}
			if tt.want != ResumeOutcomeResumed {
				checkUnchanged(t, st, before)
				return
			}
			if w, err := st.GetWorker(ctx, "wrk_s"); err != nil || w == nil || !reflect.DeepEqual(w.GPUs, tt.gpus) {
				t.Errorf("gpus after resume = %+v (%v), want %+v", w, err, tt.gpus)
			}
		})
	}

	// A row whose RUNNING services are charged no GPU (or that has none)
	// may resume with any inventory.
	for _, c := range []struct {
		name string
		seed func(t *testing.T, st *SQLStore)
	}{
		{"service charged no GPU", func(t *testing.T, st *SQLStore) { seedRunningOn(t, st, "svc0", "wrk_s", true, 4, 0) }},
		{"no service", func(*testing.T, *SQLStore) {}},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			mustCreateWorker(t, st, resumableWorker(nil))
			c.seed(t, st)
			got, err := st.ResumeServiceWorker(ctx, registration(func(w *model.Worker) {
				w.GPUs, w.GPUEnabled = nil, false
			}), "key-1")
			if err != nil || got == nil || got.Outcome != ResumeOutcomeResumed {
				t.Fatalf("ResumeServiceWorker = (%+v, %v), want resumed", got, err)
			}
			if w, err := st.GetWorker(ctx, "wrk_s"); err != nil || w == nil || w.GPUs != nil || w.GPUEnabled {
				t.Errorf("worker = %+v, %v; want no GPU inventory", w, err)
			}
		})
	}
}

// A resume writes the registration's gpu_share, both ways, and keeps the
// running service's gpu_assignment.
func TestResume_WritesGPUShare(t *testing.T) {
	for _, tt := range []struct {
		name          string
		stored, offer bool
	}{
		{"0 to 1", false, true},
		{"1 to 0", true, false},
		{"1 stays 1", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			mustCreateWorker(t, st, resumableWorker(func(w *model.Worker) { w.GPUShare = tt.stored }))
			seedRunningService(t, st, "svc", "wrk_s", 1, []model.GPUAssignment{{UUID: "GPU-0", MemMB: 4096}})
			got, err := st.ResumeServiceWorker(ctx, registration(func(w *model.Worker) { w.GPUShare = tt.offer }), "key-1")
			if err != nil || got == nil || got.Outcome != ResumeOutcomeResumed {
				t.Fatalf("ResumeServiceWorker = (%+v, %v), want resumed", got, err)
			}
			if w, err := st.GetWorker(ctx, "wrk_s"); err != nil || w == nil || w.GPUShare != tt.offer {
				t.Errorf("gpu_share after resume = %+v (%v), want %v", w, err, tt.offer)
			}
			if tk := mustGetTask(t, st, "svc"); !reflect.DeepEqual(tk.GPUAssignment, []model.GPUAssignment{{UUID: "GPU-0", MemMB: 4096}}) {
				t.Errorf("service assignment after resume = %+v, want kept", tk.GPUAssignment)
			}
		})
	}
}

// A service-mode worker that stops heartbeating without deregistering: the
// reaper marks it offline and its service lost, RUNNING and charged; a
// later resume under its id brings it back online and the service is no
// longer lost; it is never requeued or archived.
func TestReapThenResume(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	mustCreateWorker(t, st, resumableWorker(nil))
	seedRunningOn(t, st, "svc", "wrk_s", true, 4, 1)

	if _, _, err := st.ReapStaleWorkers(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	if w, err := st.GetWorker(ctx, "wrk_s"); err != nil || w == nil || w.State != model.WorkerStateOffline {
		t.Fatalf("after reap: worker = %+v, %v; want offline", w, err)
	}
	if tk := checkServiceRunning(t, st, "svc", "wrk_s", 1); tk.ServiceLostAt == nil {
		t.Fatal("after reap: service not marked lost")
	}

	if got, err := st.ResumeServiceWorker(ctx, registration(nil), "key-1"); err != nil || got == nil ||
		got.Outcome != ResumeOutcomeResumed || got.RunningServices != 1 {
		t.Fatalf("ResumeServiceWorker = (%+v, %v), want resumed with 1 running service", got, err)
	}
	if w, err := st.GetWorker(ctx, "wrk_s"); err != nil || w == nil || w.State != model.WorkerStateOnline {
		t.Errorf("after resume: worker = %+v, %v; want online", w, err)
	}
	if tk := checkServiceRunning(t, st, "svc", "wrk_s", 1); tk.ServiceLostAt != nil {
		t.Errorf("after resume: service_lost_at = %v, want cleared", tk.ServiceLostAt)
	}
}

func TestRunningServicesForWorker(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	mustCreateWorker(t, st, svcWorker("wrk_s", true, nil))
	mustCreateWorker(t, st, svcWorker("wrk_o", true, nil))

	// svc_live: live submission, a credential, secrets and headers, a stop
	// request.
	live := svcQueued("svc_live", true, 0, 1, 3*time.Hour)
	live.State, live.ExternalID = model.TaskStateRunning, "wrk_s"
	started := time.Now().UTC().Add(-2 * time.Hour)
	live.StartedAt, live.ChargedGPUs = &started, intP(1)
	live.Job = map[string]any{"port": 0, "model": "m"}
	live.RuntimeHints.StagerOverrides = &model.StagerOverrides{
		HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: "tok-secret"},
		HTTPHeaders:    map[string]string{"Authorization": "Bearer tok-secret"},
	}
	live.RuntimeHints.Secrets = map[string]string{"API_KEY": "sec-value"}
	mustCreateTask(t, st, live)
	setStopRequested(t, st, "svc_live", time.Now().UTC())
	// svc_done: submission COMPLETED; svc_gone: submission row missing.
	for _, c := range []struct{ id, sub string }{{"svc_done", "sub_done"}, {"svc_gone", "sub_gone"}} {
		tk := inSubmission(svcQueued(c.id, true, 0, 0, time.Hour), c.sub)
		later := time.Now().UTC().Add(-time.Hour)
		tk.State, tk.ExternalID, tk.StartedAt = model.TaskStateRunning, "wrk_s", &later
		mustCreateTask(t, st, tk)
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE submissions SET state = 'COMPLETED' WHERE id = ?`, "sub_done"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `DELETE FROM submissions WHERE id = ?`, "sub_gone"); err != nil {
		t.Fatal(err)
	}
	// Not listed: a batch task of wrk_s, an ended service of wrk_s, a
	// service of another worker.
	seedRunningOn(t, st, "batch", "wrk_s", false, 0, 0)
	failed := svcQueued("svc_failed", true, 0, 0, time.Hour)
	failed.State, failed.ExternalID = model.TaskStateFailed, "wrk_s"
	mustCreateTask(t, st, failed)
	seedRunningOn(t, st, "svc_other", "wrk_o", true, 0, 0)

	got, err := st.RunningServicesForWorker(ctx, "wrk_s", model.MaxHeartbeatServices)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][2]bool{ // id -> stop requested, submission live
		"svc_live": {true, true},
		"svc_done": {false, false},
		"svc_gone": {false, false},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d services, want %d: %+v", len(got), len(want), got)
	}
	for _, e := range got {
		w, ok := want[e.Task.ID]
		if !ok {
			t.Errorf("unexpected task %s", e.Task.ID)
			continue
		}
		if e.StopRequested != w[0] || e.SubmissionLive != w[1] {
			t.Errorf("%s: stop_requested %v, submission_live %v; want %v, %v", e.Task.ID, e.StopRequested, e.SubmissionLive, w[0], w[1])
		}
		h := e.Task.RuntimeHints
		if h == nil || h.Service == nil {
			t.Errorf("%s: runtime hints %+v, want the service spec", e.Task.ID, h)
			continue
		}
		if len(h.Secrets) != 0 || (h.StagerOverrides != nil && (h.StagerOverrides.HTTPCredential != nil || len(h.StagerOverrides.HTTPHeaders) != 0)) {
			t.Errorf("%s: credentials not scrubbed: secrets %v, overrides %+v", e.Task.ID, h.Secrets, h.StagerOverrides)
		}
	}
	if got[0].Task.ID != "svc_live" || got[0].Task.Job["model"] != "m" {
		t.Errorf("first entry = %s (job %v), want svc_live (oldest start) with its job", got[0].Task.ID, got[0].Task.Job)
	}
	// The stored task keeps its credential (only the answer is scrubbed).
	if tk := mustGetTask(t, st, "svc_live"); tk.RuntimeHints.StagerOverrides == nil || tk.RuntimeHints.StagerOverrides.HTTPCredential == nil {
		t.Error("stored task lost its credential")
	}

	if got, err := st.RunningServicesForWorker(ctx, "wrk_s", 2); err != nil || len(got) != 2 {
		t.Errorf("limit 2: %d services, %v; want 2", len(got), err)
	}
	if got, err := st.RunningServicesForWorker(ctx, "wrk_none", 10); err != nil || len(got) != 0 {
		t.Errorf("unknown worker: %+v, %v; want none", got, err)
	}
}
