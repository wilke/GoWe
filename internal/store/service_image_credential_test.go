package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// A service's storage credential (a service identity's storage_token) only
// fetches the service's Shock container image, once: the store accepts it
// on a service task only for an image on the credential's host with nothing
// else of Shock, and removes it from the task row and the submission at
// checkout. These tests run on both backends (testStore).

const svcImageNode = "0f6c8c1e-2d0a-4f3b-9c55-1a2b3c4d5e6f"

// svcImageTask is a QUEUED service task of subID (group svcGroup) whose
// image is a Shock node on imageHost ("" = no Shock image), carrying cred
// bound to storageHost ("" = none).
func svcImageTask(id, subID, imageHost, cred string) *model.Task {
	tk := svcQueued(id, true, 0, 0, time.Minute)
	tk.SubmissionID = subID
	if imageHost != "" {
		tk.RuntimeHints.Image = &model.ImageSpec{Host: imageHost, NodeID: svcImageNode, SHA256: strings.Repeat("a", 64)}
	}
	if cred != "" {
		tk.RuntimeHints.StagerOverrides = &model.StagerOverrides{StorageCredential: cred, StorageCredentialHost: storageHost}
	}
	return tk
}

// The store guard: a service task carries a storage credential only for a
// Shock image on the credential's host, without a shock:// location or
// output destination; the submission rules apply as for any task.
func TestStorageCredential_ServiceImageGuard(t *testing.T) {
	ctx := context.Background()
	shockFile := map[string]any{"class": "File", "path": "SHOCK://" + storageHost + "/node/" + svcImageNode}
	tests := []struct {
		name        string
		imageHost   string
		job         map[string]any
		dest        string
		submittedBy string
		wantErr     error
	}{
		{"image on the credential's host", storageHost, nil, "", storageService, nil},
		{"no image", "", nil, "", storageService, ErrStorageCredentialNotServiceImage},
		{"image on another host", "other.example.org", nil, "", storageService, ErrStorageCredentialNotServiceImage},
		{"shock:// path in the job", storageHost, map[string]any{"d": shockFile}, "", storageService, ErrStorageCredentialNotServiceImage},
		{"Shock destination", storageHost, nil, "Shock://" + storageHost, storageService, ErrStorageCredentialNotServiceImage},
		{"user submission", storageHost, nil, "", "alice@bvbrc", ErrStorageCredentialNotService},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			st.ConfigureTokenEncryption(testTokenCipher(t), true)
			if err := st.CreateSubmission(ctx, storageSubmission("sub_si", tt.submittedBy, storageSecretA)); err != nil {
				t.Fatalf("create submission: %v", err)
			}
			task := svcImageTask("svc_g", "sub_si", tt.imageHost, storageSecretA)
			task.Job = tt.job
			task.RuntimeHints.OutputDestination = tt.dest
			err := st.CreateTask(ctx, task)
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("CreateTask: %v", err)
				}
				if err := st.UpdateTask(ctx, task); err != nil {
					t.Fatalf("UpdateTask: %v", err)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("CreateTask err = %v, want %v", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), storageSecretA) {
				t.Errorf("error contains the credential: %v", err)
			}
			// Stored without it, it cannot get it by an update either.
			saved := task.RuntimeHints.StagerOverrides
			task.RuntimeHints.StagerOverrides = nil
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatalf("create task without the credential: %v", err)
			}
			task.RuntimeHints.StagerOverrides = saved
			if err := st.UpdateTask(ctx, task); !errors.Is(err, tt.wantErr) {
				t.Errorf("UpdateTask err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

// fetchServiceWorker is an online service-mode worker of group svcGroup that
// fetches Shock images from storageHost.
func fetchServiceWorker(id string) *model.Worker {
	return svcWorker(id, true, func(w *model.Worker) {
		w.Runtime = model.RuntimeApptainer
		w.ArtifactFetch = boolP(true)
		w.ShockHosts = []string{storageHost}
	})
}

// Checkout of a service carrying the storage credential: the answer holds
// it; in the same transaction it leaves the task row, and the submission's
// storage token and host are cleared (storage_token_purged_at recorded, the
// secrets kept), so no later read (task, submission, the worker's services
// list) carries it, a stale copy of the task cannot write it back, and the
// purge and retention paths find nothing left to clear.
func TestCheckoutTask_ServiceDropsStorageCredential(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	st.ConfigureTokenEncryption(testTokenCipher(t), true)
	sub := storageSubmission("sub_svc", storageService, storageSecretA)
	sub.State = model.SubmissionStateRunning
	sub.Secrets = map[string]string{"API_KEY": "secret-value-1234"}
	sub.SecretNames = []string{"API_KEY"}
	if err := st.CreateSubmission(ctx, sub); err != nil {
		t.Fatalf("create submission: %v", err)
	}
	queued := svcImageTask("svc_img", "sub_svc", storageHost, storageSecretA)
	mustCreateTask(t, st, queued)
	mustCreateWorker(t, st, fetchServiceWorker("wrk_svc"))

	got, err := st.CheckoutTask(ctx, "wrk_svc", svcGroup, model.RuntimeApptainer)
	if err != nil || got == nil {
		t.Fatalf("checkout = (%v, %v), want the service", got, err)
	}
	if so := got.RuntimeHints.StagerOverrides; so == nil || so.StorageCredential != storageSecretA || so.StorageCredentialHost != storageHost {
		t.Fatalf("checkout answer without the storage credential: %+v", got.RuntimeHints.StagerOverrides)
	}

	// The task row.
	stored := mustGetTask(t, st, "svc_img")
	if stored.State != model.TaskStateRunning || stored.ExternalID != "wrk_svc" {
		t.Fatalf("task = %s on %q, want RUNNING on wrk_svc", stored.State, stored.ExternalID)
	}
	if so := stored.RuntimeHints.StagerOverrides; so != nil && (so.StorageCredential != "" || so.StorageCredentialHost != "") {
		t.Errorf("task row keeps the storage credential: %+v", so)
	}
	if stored.RuntimeHints.Image == nil || stored.RuntimeHints.Service == nil {
		t.Errorf("task row lost its image or service spec: %+v", stored.RuntimeHints)
	}
	if raw := rawTaskHints(t, st, "svc_img"); strings.Contains(raw, "storage_credential") || strings.Contains(raw, storageSecretA) {
		t.Errorf("raw runtime_hints still hold the credential: %q", raw)
	}

	// The submission row.
	gotSub, err := st.GetSubmission(ctx, "sub_svc")
	if err != nil || gotSub == nil {
		t.Fatalf("GetSubmission: %v %v", gotSub, err)
	}
	if gotSub.StorageToken != "" || gotSub.StorageHost != "" || gotSub.StorageTokenPurgedAt == nil {
		t.Errorf("submission storage token %q host %q purged_at %v, want cleared with a time", gotSub.StorageToken, gotSub.StorageHost, gotSub.StorageTokenPurgedAt)
	}
	if raw := rawStorageToken(t, st, "sub_svc"); raw != "" {
		t.Errorf("raw storage_token = %q, want empty", raw)
	}
	if gotSub.SecretsPurgedAt != nil || gotSub.Secrets["API_KEY"] != "secret-value-1234" {
		t.Errorf("the submission's other secrets were touched: purged_at %v, secrets %v", gotSub.SecretsPurgedAt, gotSub.SecretNames)
	}

	// The worker's services list (resume / adoption).
	services, err := st.RunningServicesForWorker(ctx, "wrk_svc", 64)
	if err != nil || len(services) != 1 {
		t.Fatalf("RunningServicesForWorker = %v, %v", services, err)
	}
	if so := services[0].Task.RuntimeHints.StagerOverrides; so != nil && so.StorageCredential != "" {
		t.Errorf("services list carries the storage credential")
	}

	// A stale copy carrying the credential cannot write it back: the
	// scheduler's post-submit write from QUEUED is simply not applied, a
	// full write is refused.
	stale := *queued
	if applied, err := st.TerminalizeTaskFrom(ctx, &stale, model.TaskStateQueued); err != nil || applied {
		t.Errorf("TerminalizeTaskFrom(QUEUED) of a stale copy = (%v, %v), want (false, nil)", applied, err)
	}
	if err := st.UpdateTask(ctx, got); !errors.Is(err, ErrStorageCredentialNotSubmissions) {
		t.Errorf("UpdateTask with the credential after checkout: err = %v, want %v", err, ErrStorageCredentialNotSubmissions)
	}
	if raw := rawTaskHints(t, st, "svc_img"); strings.Contains(raw, "storage_credential") {
		t.Errorf("a refused write put the credential back: %q", raw)
	}

	// Purge and retention find nothing left to clear, without an error.
	if cleared, err := st.ClearSubmissionStorageToken(ctx, "sub_svc", time.Now().UTC()); err != nil || cleared {
		t.Errorf("ClearSubmissionStorageToken = (%v, %v), want (false, nil)", cleared, err)
	}
	if err := st.PurgeSubmissionSecrets(ctx, "sub_svc", time.Now().UTC()); err != nil {
		t.Errorf("PurgeSubmissionSecrets: %v", err)
	}
	if gotSub, err = st.GetSubmission(ctx, "sub_svc"); err != nil || gotSub.StorageTokenPurgedAt == nil {
		t.Errorf("after the purge: storage_token_purged_at %v, %v; want kept", gotSub.StorageTokenPurgedAt, err)
	}
}

// Checkout of a user's service carrying the submitter's token copy
// (HTTPCredential): the answer holds it, the task row no longer does (raw
// hints included), a stale scheduler copy cannot write it back, and the
// submission's own provider token is untouched.
func TestCheckoutTask_ServiceDropsUserTokenCopy(t *testing.T) {
	ctx := context.Background()
	const userToken = "un=alice@bvbrc|sig=user-token-SECRET-77"
	st := testStore(t)
	st.ConfigureTokenEncryption(testTokenCipher(t), true)
	sub := storageSubmission("sub_usr", "alice@bvbrc", "")
	sub.State = model.SubmissionStateRunning
	sub.UserToken = userToken
	if err := st.CreateSubmission(ctx, sub); err != nil {
		t.Fatalf("create submission: %v", err)
	}
	queued := svcImageTask("svc_usr", "sub_usr", storageHost, "")
	queued.RuntimeHints.StagerOverrides = &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: userToken}}
	mustCreateTask(t, st, queued)
	if raw := rawTaskHints(t, st, "svc_usr"); !strings.Contains(raw, "http_credential") {
		t.Fatalf("precondition: the queued row has no credential: %q", raw)
	}
	mustCreateWorker(t, st, fetchServiceWorker("wrk_svc"))

	got, err := st.CheckoutTask(ctx, "wrk_svc", svcGroup, model.RuntimeApptainer)
	if err != nil || got == nil {
		t.Fatalf("checkout = (%v, %v), want the service", got, err)
	}
	if so := got.RuntimeHints.StagerOverrides; so == nil || so.HTTPCredential == nil || so.HTTPCredential.Token != userToken {
		t.Fatalf("checkout answer without the user token copy: %+v", got.RuntimeHints.StagerOverrides)
	}
	stored := mustGetTask(t, st, "svc_usr")
	if so := stored.RuntimeHints.StagerOverrides; so != nil && so.HTTPCredential != nil {
		t.Errorf("task row keeps the user token copy: %+v", so.HTTPCredential)
	}
	if raw := rawTaskHints(t, st, "svc_usr"); strings.Contains(raw, "http_credential") || strings.Contains(raw, userToken) {
		t.Errorf("raw runtime_hints still hold the user token copy: %q", raw)
	}
	stale := *queued
	if applied, err := st.TerminalizeTaskFrom(ctx, &stale, model.TaskStateQueued); err != nil || applied {
		t.Errorf("TerminalizeTaskFrom(QUEUED) of a stale copy = (%v, %v), want (false, nil)", applied, err)
	}
	if raw := rawTaskHints(t, st, "svc_usr"); strings.Contains(raw, "http_credential") {
		t.Errorf("a stale write put the user token copy back: %q", raw)
	}
	gotSub, err := st.GetSubmission(ctx, "sub_usr")
	if err != nil || gotSub == nil || gotSub.UserToken != userToken || gotSub.StorageTokenPurgedAt != nil {
		t.Errorf("submission changed: token kept %v, storage purged_at %v, err %v", gotSub != nil && gotSub.UserToken == userToken, gotSub.StorageTokenPurgedAt, err)
	}
}

// Nothing changes for a checkout that hands out no service with a storage
// credential: a worker that cannot take it leaves task and submission
// alone, and a batch task's credential stays on its row (it may be
// requeued and stage again).
func TestCheckoutTask_StorageCredentialKeptOtherwise(t *testing.T) {
	ctx := context.Background()

	t.Run("service not handed out", func(t *testing.T) {
		st := testStore(t)
		st.ConfigureTokenEncryption(testTokenCipher(t), true)
		sub := storageSubmission("sub_svc", storageService, storageSecretA)
		if err := st.CreateSubmission(ctx, sub); err != nil {
			t.Fatal(err)
		}
		mustCreateTask(t, st, svcImageTask("svc_img", "sub_svc", storageHost, storageSecretA))
		w := fetchServiceWorker("wrk_other")
		w.ShockHosts = []string{"other.example.org"}
		mustCreateWorker(t, st, w)
		if got, err := st.CheckoutTask(ctx, "wrk_other", svcGroup, model.RuntimeApptainer); err != nil || got != nil {
			t.Fatalf("checkout = (%v, %v), want nothing", got, err)
		}
		if tk := mustGetTask(t, st, "svc_img"); tk.State != model.TaskStateQueued || tk.RuntimeHints.StagerOverrides.StorageCredential != storageSecretA {
			t.Errorf("task = %s %+v, want QUEUED with its credential", tk.State, tk.RuntimeHints.StagerOverrides)
		}
		if s, _ := st.GetSubmission(ctx, "sub_svc"); s.StorageToken != storageSecretA || s.StorageTokenPurgedAt != nil {
			t.Errorf("submission storage token changed: %q %v", s.StorageToken, s.StorageTokenPurgedAt)
		}
	})

	t.Run("batch task", func(t *testing.T) {
		st := testStore(t)
		st.ConfigureTokenEncryption(testTokenCipher(t), true)
		sub := storageSubmission("sub_b", storageService, storageSecretA)
		sub.State = model.SubmissionStateRunning
		if err := st.CreateSubmission(ctx, sub); err != nil {
			t.Fatal(err)
		}
		mustCreateTask(t, st, storageTask("task_b", "sub_b", storageSecretA))
		w := sampleWorker()
		w.ID = "wrk_b"
		mustCreateWorker(t, st, w)
		got, err := st.CheckoutTask(ctx, "wrk_b", "default", model.RuntimeNone)
		if err != nil || got == nil {
			t.Fatalf("checkout = (%v, %v), want the batch task", got, err)
		}
		if tk := mustGetTask(t, st, "task_b"); tk.RuntimeHints.StagerOverrides == nil || tk.RuntimeHints.StagerOverrides.StorageCredential != storageSecretA {
			t.Errorf("batch task row lost its credential: %+v", tk.RuntimeHints.StagerOverrides)
		}
		if s, _ := st.GetSubmission(ctx, "sub_b"); s.StorageToken != storageSecretA || s.StorageTokenPurgedAt != nil {
			t.Errorf("batch submission storage token changed: %q %v", s.StorageToken, s.StorageTokenPurgedAt)
		}
	})
}
