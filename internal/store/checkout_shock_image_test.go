package store

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

const testImageHost = "shock.example.org"

// shockImageTask is a QUEUED worker task whose tool runs a Shock image of
// host (as the scheduler stores it); host "" is a plain container task.
func shockImageTask(id, host string, age time.Duration) *model.Task {
	tk := hostToolsTask(id, "alpine:3", age)
	if host != "" {
		ref := "shock://" + host + "/node/0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f"
		tk.Tool["requirements"] = map[string]any{"DockerRequirement": map[string]any{"dockerPull": ref}}
		tk.RuntimeHints.DockerImage = ref
		tk.RuntimeHints.Image = &model.ImageSpec{Host: host, NodeID: "0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f",
			SHA256: "4c3f1d5e6a7b8c9d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f"}
	}
	return tk
}

func fetchWorker(fetch *bool, hosts []string) *model.Worker {
	w := hostToolsWorker(nil)
	w.ArtifactFetch = fetch
	w.ShockHosts = hosts
	return w
}

// workers.artifact_fetch and workers.shock_hosts exist; CreateWorker stores
// nil as NULL and every read returns what was stored.
func TestWorkerArtifactFetch_RoundTrip(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	for _, col := range []string{"artifact_fetch", "shock_hosts"} {
		if !hasColumn(t, st, "workers", col) {
			t.Fatalf("column workers.%s missing", col)
		}
	}
	tests := []struct {
		id    string
		fetch *bool
		hosts []string
	}{
		{"wrk_old", nil, nil},
		{"wrk_no", boolP(false), []string{}},
		{"wrk_yes", boolP(true), []string{testImageHost, "127.0.0.1:7445"}},
	}
	for _, tt := range tests {
		w := fetchWorker(tt.fetch, tt.hosts)
		w.ID = tt.id
		mustCreateWorker(t, st, w)
		var fetchNull, hostsNull bool
		if err := st.db.QueryRowContext(ctx, `SELECT artifact_fetch IS NULL, shock_hosts IS NULL FROM workers WHERE id = ?`, tt.id).
			Scan(&fetchNull, &hostsNull); err != nil {
			t.Fatal(err)
		}
		if fetchNull != (tt.fetch == nil) || hostsNull != (tt.hosts == nil) {
			t.Errorf("%s: artifact_fetch NULL %v, shock_hosts NULL %v", tt.id, fetchNull, hostsNull)
		}
		got, err := st.GetWorker(ctx, tt.id)
		if err != nil || got == nil {
			t.Fatalf("GetWorker(%s) = %v, %v", tt.id, got, err)
		}
		if !reflect.DeepEqual(got.ArtifactFetch, tt.fetch) || !reflect.DeepEqual(got.ShockHosts, tt.hosts) {
			t.Errorf("%s: read artifact_fetch %v hosts %#v, want %v %#v", tt.id, got.ArtifactFetch, got.ShockHosts, tt.fetch, tt.hosts)
		}
	}
}

// A task with a Shock image goes only to a worker with artifact_fetch whose
// shock_hosts list the image host; every other worker (an older one, one
// without artifact_fetch, one of another host) never gets it. A task
// without an image is unaffected.
func TestCheckoutTask_ShockImage(t *testing.T) {
	tests := []struct {
		name  string
		fetch *bool
		hosts []string
		host  string // image host of the task; "" = no Shock image
		want  bool
	}{
		{"fetching worker of the host", boolP(true), []string{"other.example.org", testImageHost}, testImageHost, true},
		{"older worker (not reported)", nil, nil, testImageHost, false},
		{"artifact_fetch false", boolP(false), []string{testImageHost}, testImageHost, false},
		{"fetching worker of another host", boolP(true), []string{"other.example.org"}, testImageHost, false},
		{"fetching worker without hosts", boolP(true), []string{}, testImageHost, false},
		{"hosts but artifact_fetch not reported", nil, []string{testImageHost}, testImageHost, false},
		{"no image, older worker", nil, nil, "", true},
		{"no image, fetching worker", boolP(true), []string{testImageHost}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			mustCreateWorker(t, st, fetchWorker(tt.fetch, tt.hosts))
			mustCreateTask(t, st, shockImageTask("t1", tt.host, time.Minute))
			got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer)
			if err != nil {
				t.Fatal(err)
			}
			if (got != nil) != tt.want {
				t.Errorf("checked out = %v, want %v", got != nil, tt.want)
			}
		})
	}
}

// Image tasks this worker cannot fetch at the head of the queue do not hide
// a task behind them (the rule is in the candidate query, not only in Go),
// and a host string is bound, never inlined: a host with a quote is only
// data.
func TestCheckoutTask_ShockImageHeadDoesNotStarve(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	mustCreateWorker(t, st, fetchWorker(boolP(true), []string{testImageHost, "x' OR '1'='1"}))
	for i := 0; i < 12; i++ {
		mustCreateTask(t, st, shockImageTask(fmt.Sprintf("other_%02d", i), "other.example.org", time.Hour+time.Duration(12-i)*time.Minute))
	}
	mustCreateTask(t, st, shockImageTask("mine", testImageHost, time.Minute))
	got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.ID != "mine" {
		t.Fatalf("checked out %v, want mine", got)
	}
	if got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer); err != nil || got != nil {
		t.Fatalf("second checkout = %v, %v; want nothing (no task of a fetchable host left)", got, err)
	}
}

// A worker that cannot fetch (not reported, false, or no hosts) is not
// starved by Shock image tasks ahead of a plain one: the SQL candidate
// query (LIMIT 10) leaves them out, so it gets the plain task, then nothing.
func TestCheckoutTask_ShockImageHeadDoesNotStarveNonFetcher(t *testing.T) {
	for _, tt := range []struct {
		name  string
		fetch *bool
		hosts []string
	}{
		{"not reported", nil, nil},
		{"false", boolP(false), []string{testImageHost}},
		{"no hosts", boolP(true), nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			mustCreateWorker(t, st, fetchWorker(tt.fetch, tt.hosts))
			for i := 0; i < 12; i++ {
				mustCreateTask(t, st, shockImageTask(fmt.Sprintf("img_%02d", i), testImageHost, time.Hour+time.Duration(12-i)*time.Minute))
			}
			mustCreateTask(t, st, shockImageTask("plain", "", time.Minute))
			got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer)
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || got.ID != "plain" {
				t.Fatalf("checked out %v, want plain", got)
			}
			if got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer); err != nil || got != nil {
				t.Fatalf("second checkout = %v, %v; want nothing (only Shock image tasks left)", got, err)
			}
		})
	}
}

// A resume writes host_tools, artifact_fetch and shock_hosts from the
// registration, in both directions (set, then cleared to not reported).
func TestResumeServiceWorker_CapabilityColumns(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	mustCreateWorker(t, st, resumableWorker(nil))

	steps := []struct {
		hostTools, fetch *bool
		hosts            []string
	}{
		{boolP(false), boolP(true), []string{testImageHost}},
		{boolP(true), boolP(false), []string{}},
		{nil, nil, nil},
	}
	key := "key-1"
	for i, s := range steps {
		next := fmt.Sprintf("key-%d", i+2)
		reg := registration(func(w *model.Worker) {
			w.KeyID = next
			w.HostTools, w.ArtifactFetch, w.ShockHosts = s.hostTools, s.fetch, s.hosts
		})
		got, err := st.ResumeServiceWorker(ctx, reg, key)
		if err != nil || got == nil || got.Outcome != ResumeOutcomeResumed {
			t.Fatalf("step %d: ResumeServiceWorker = (%+v, %v), want resumed", i, got, err)
		}
		key = next
		w, err := st.GetWorker(ctx, "wrk_s")
		if err != nil || w == nil {
			t.Fatalf("step %d: GetWorker = %v, %v", i, w, err)
		}
		if !reflect.DeepEqual(w.HostTools, s.hostTools) || !reflect.DeepEqual(w.ArtifactFetch, s.fetch) || !reflect.DeepEqual(w.ShockHosts, s.hosts) {
			t.Errorf("step %d: host_tools %v artifact_fetch %v shock_hosts %#v, want %v %v %#v",
				i, w.HostTools, w.ArtifactFetch, w.ShockHosts, s.hostTools, s.fetch, s.hosts)
		}
	}
}
