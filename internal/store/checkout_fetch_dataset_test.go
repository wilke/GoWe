package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// fetchDatasetTask is a QUEUED worker task with a fetch dataset on host (as
// the scheduler stores it); host "" is a plain container task.
func fetchDatasetTask(id, host string, age time.Duration) *model.Task {
	tk := hostToolsTask(id, "python.sif", age)
	if host != "" {
		tk.RuntimeHints.RequiredDatasets = []model.DatasetRequirement{{ID: "weights", Mode: model.DatasetModeFetch,
			Source: "shock://" + host + "/node/3c1c6f0e-8a52-4c1e-9f0a-3d5e7b9c1a20", Host: host,
			NodeID: "3c1c6f0e-8a52-4c1e-9f0a-3d5e7b9c1a20", SHA256: "a528d9390e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f80910000",
			SizeBytes: 1024, Format: model.ArtifactFormatSquashFS, Path: "/models/hub", ImageSrc: "/"}}
		tk.RuntimeHints.ArtifactHost, tk.RuntimeHints.NeedsSquashFS = host, true
	}
	return tk
}

// withoutFlag drops needs_squashfs and artifact_host: checkEligible still
// sees the fetch dataset (RuntimeHints.SquashFSHost).
func withoutFlag(tk *model.Task) *model.Task {
	tk.RuntimeHints.ArtifactHost, tk.RuntimeHints.NeedsSquashFS = "", false
	return tk
}

func formatsWorker(fetch *bool, hosts, formats []string) *model.Worker {
	w := fetchWorker(fetch, hosts)
	w.ArtifactFormats = formats
	return w
}

var sifSquashFS = []string{"sif", "squashfs"}

// workers.artifact_formats exists; CreateWorker stores nil as NULL and
// every read returns what was stored.
func TestWorkerArtifactFormats_RoundTrip(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if !hasColumn(t, st, "workers", "artifact_formats") {
		t.Fatal("column workers.artifact_formats missing")
	}
	for _, tt := range []struct {
		id      string
		formats []string
	}{
		{"wrk_old", nil},
		{"wrk_none", []string{}},
		{"wrk_sq", sifSquashFS},
	} {
		w := formatsWorker(boolP(true), []string{testImageHost}, tt.formats)
		w.ID = tt.id
		mustCreateWorker(t, st, w)
		var null bool
		if err := st.db.QueryRowContext(ctx, `SELECT artifact_formats IS NULL FROM workers WHERE id = ?`, tt.id).Scan(&null); err != nil {
			t.Fatal(err)
		}
		if null != (tt.formats == nil) {
			t.Errorf("%s: artifact_formats NULL = %v", tt.id, null)
		}
		got, err := st.GetWorker(ctx, tt.id)
		if err != nil || got == nil {
			t.Fatalf("GetWorker(%s) = %v, %v", tt.id, got, err)
		}
		if !reflect.DeepEqual(got.ArtifactFormats, tt.formats) {
			t.Errorf("%s: read %#v, want %#v", tt.id, got.ArtifactFormats, tt.formats)
		}
	}
}

// A task with a fetch dataset goes only to a worker with artifact_fetch
// whose shock_hosts list its host and whose formats include squashfs; an
// older fetching worker (formats not reported: sif only) never gets it.
// The image rule follows the effective formats too.
func TestCheckoutTask_FetchDataset(t *testing.T) {
	tests := []struct {
		name    string
		fetch   *bool
		hosts   []string
		formats []string
		task    *model.Task
		want    bool
	}{
		{"squashfs worker of the host", boolP(true), []string{"other.example.org", testImageHost}, sifSquashFS, fetchDatasetTask("t1", testImageHost, time.Minute), true},
		{"squashfs only", boolP(true), []string{testImageHost}, []string{"squashfs"}, fetchDatasetTask("t1", testImageHost, time.Minute), true},
		{"older fetching worker (formats not reported)", boolP(true), []string{testImageHost}, nil, fetchDatasetTask("t1", testImageHost, time.Minute), false},
		{"sif only", boolP(true), []string{testImageHost}, []string{"sif"}, fetchDatasetTask("t1", testImageHost, time.Minute), false},
		{"no formats", boolP(true), []string{testImageHost}, []string{}, fetchDatasetTask("t1", testImageHost, time.Minute), false},
		{"squashfs worker of another host", boolP(true), []string{"other.example.org"}, sifSquashFS, fetchDatasetTask("t1", testImageHost, time.Minute), false},
		{"artifact_fetch false", boolP(false), []string{testImageHost}, sifSquashFS, fetchDatasetTask("t1", testImageHost, time.Minute), false},
		{"not reported", nil, nil, nil, fetchDatasetTask("t1", testImageHost, time.Minute), false},
		{"no dataset, older worker", nil, nil, nil, fetchDatasetTask("t1", "", time.Minute), true},
		{"no dataset, squashfs worker", boolP(true), []string{testImageHost}, sifSquashFS, fetchDatasetTask("t1", "", time.Minute), true},
		{"fetch dataset without the flag, older worker", boolP(true), []string{testImageHost}, nil, withoutFlag(fetchDatasetTask("t1", testImageHost, time.Minute)), false},
		{"fetch dataset without the flag, squashfs worker", boolP(true), []string{testImageHost}, sifSquashFS, withoutFlag(fetchDatasetTask("t1", testImageHost, time.Minute)), true},
		{"Shock image, squashfs-only worker", boolP(true), []string{testImageHost}, []string{"squashfs"}, shockImageTask("t1", testImageHost, time.Minute), false},
		{"Shock image, older fetching worker", boolP(true), []string{testImageHost}, nil, shockImageTask("t1", testImageHost, time.Minute), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			mustCreateWorker(t, st, formatsWorker(tt.fetch, tt.hosts, tt.formats))
			mustCreateTask(t, st, tt.task)
			got, err := st.CheckoutTask(context.Background(), "wrk_test-1", "", model.RuntimeApptainer)
			if err != nil {
				t.Fatal(err)
			}
			if (got != nil) != tt.want {
				t.Errorf("checked out = %v, want %v", got != nil, tt.want)
			}
		})
	}
}

// A JSON null artifact_formats is read as not reported by both GetWorker and
// CheckoutTask: [sif] with artifact_fetch (a Shock image, no fetch dataset).
func TestCheckoutTask_ArtifactFormatsJSONNull(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	mustCreateWorker(t, st, formatsWorker(boolP(true), []string{testImageHost}, sifSquashFS))
	if _, err := st.db.ExecContext(ctx, `UPDATE workers SET artifact_formats = 'null' WHERE id = ?`, "wrk_test-1"); err != nil {
		t.Fatal(err)
	}
	w, err := st.GetWorker(ctx, "wrk_test-1")
	if err != nil || w == nil || w.ArtifactFormats != nil {
		t.Fatalf("GetWorker = %+v, %v; want artifact_formats nil", w, err)
	}
	mustCreateTask(t, st, fetchDatasetTask("ds", testImageHost, time.Hour))
	mustCreateTask(t, st, shockImageTask("img", testImageHost, time.Minute))
	got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer)
	if err != nil || got == nil || got.ID != "img" {
		t.Fatalf("checked out %v, %v; want img", got, err)
	}
	if got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer); err != nil || got != nil {
		t.Fatalf("second checkout = %v, %v; want nothing", got, err)
	}
}

// Fetch dataset tasks a worker cannot take at the head of the queue do not
// hide a task behind them (the rule is in the candidate query, LIMIT 10),
// for a squashfs worker of another host and for a worker that cannot fetch
// squashfs; a host string is bound, never inlined.
func TestCheckoutTask_FetchDatasetHeadDoesNotStarve(t *testing.T) {
	t.Run("squashfs worker", func(t *testing.T) {
		st := testStore(t)
		ctx := context.Background()
		mustCreateWorker(t, st, formatsWorker(boolP(true), []string{testImageHost, "x' OR '1'='1"}, sifSquashFS))
		for i := 0; i < 12; i++ {
			mustCreateTask(t, st, fetchDatasetTask(fmt.Sprintf("other_%02d", i), "other.example.org", time.Hour+time.Duration(12-i)*time.Minute))
		}
		mustCreateTask(t, st, fetchDatasetTask("mine", testImageHost, time.Minute))
		got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer)
		if err != nil || got == nil || got.ID != "mine" {
			t.Fatalf("checked out %v, %v; want mine", got, err)
		}
		if got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer); err != nil || got != nil {
			t.Fatalf("second checkout = %v, %v; want nothing", got, err)
		}
	})
	for _, tt := range []struct {
		name    string
		fetch   *bool
		formats []string
	}{
		{"older fetching worker", boolP(true), nil},
		{"not reported", nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			mustCreateWorker(t, st, formatsWorker(tt.fetch, []string{testImageHost}, tt.formats))
			for i := 0; i < 12; i++ {
				mustCreateTask(t, st, fetchDatasetTask(fmt.Sprintf("ds_%02d", i), testImageHost, time.Hour+time.Duration(12-i)*time.Minute))
			}
			mustCreateTask(t, st, fetchDatasetTask("plain", "", time.Minute))
			got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer)
			if err != nil || got == nil || got.ID != "plain" {
				t.Fatalf("checked out %v, %v; want plain", got, err)
			}
			if got, err := st.CheckoutTask(ctx, "wrk_test-1", "", model.RuntimeApptainer); err != nil || got != nil {
				t.Fatalf("second checkout = %v, %v; want nothing", got, err)
			}
		})
	}
}

// The store guard refuses a service task carrying a storage credential and
// a fetch dataset, even with its Shock image on the credential's host (a
// service identity's service fetches only its image for now).
func TestStorageCredential_ServiceFetchDatasetGuard(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	st.ConfigureTokenEncryption(testTokenCipher(t), true)
	if err := st.CreateSubmission(ctx, storageSubmission("sub_si", storageService, storageSecretA)); err != nil {
		t.Fatalf("create submission: %v", err)
	}
	task := svcImageTask("svc_g", "sub_si", storageHost, storageSecretA)
	task.RuntimeHints.RequiredDatasets = []model.DatasetRequirement{{ID: "w", Mode: model.DatasetModeFetch,
		Source: "shock://" + storageHost + "/node/" + svcImageNode, Host: storageHost, NodeID: svcImageNode,
		SHA256: "b528d9390e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f80910000", SizeBytes: 1,
		Format: model.ArtifactFormatSquashFS, Path: "/models/w", ImageSrc: "/"}}
	task.RuntimeHints.ArtifactHost, task.RuntimeHints.NeedsSquashFS = storageHost, true
	if err := st.CreateTask(ctx, task); !errors.Is(err, ErrStorageCredentialNotServiceImage) {
		t.Fatalf("CreateTask err = %v, want %v", err, ErrStorageCredentialNotServiceImage)
	}
}

// A resume writes artifact_formats from the registration, in both
// directions (set, then cleared to not reported).
func TestResumeServiceWorker_ArtifactFormats(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	mustCreateWorker(t, st, resumableWorker(nil))
	key := "key-1"
	for i, formats := range [][]string{sifSquashFS, {}, nil} {
		next := fmt.Sprintf("key-%d", i+2)
		reg := registration(func(w *model.Worker) {
			w.KeyID = next
			w.ArtifactFetch, w.ShockHosts, w.ArtifactFormats = boolP(true), []string{testImageHost}, formats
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
		if !reflect.DeepEqual(w.ArtifactFormats, formats) {
			t.Errorf("step %d: artifact_formats %#v, want %#v", i, w.ArtifactFormats, formats)
		}
	}
}
