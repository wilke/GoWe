package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

// svcDatasetNode and svcDatasetSHA are the Shock node and sha256 of the
// fetch dataset of svcDatasetTask.
const (
	svcDatasetNode = "3c1c6f0e-8a52-4c1e-9f0a-3d5e7b9c1a20"
	svcDatasetSHA  = "b528d9390e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f80910000"
)

// svcDatasetTask is svcImageTask (Shock image on imageHost, "" = a local
// image) with a fetch dataset on dataHost ("" = none), routed as the
// scheduler stores it.
func svcDatasetTask(id, subID, imageHost, dataHost, cred string) *model.Task {
	tk := svcImageTask(id, subID, imageHost, cred)
	if dataHost != "" {
		tk.RuntimeHints.RequiredDatasets = []model.DatasetRequirement{{ID: "weights", Mode: model.DatasetModeFetch,
			Source: "shock://" + dataHost + "/node/" + svcDatasetNode, Host: dataHost, NodeID: svcDatasetNode,
			SHA256: svcDatasetSHA, SizeBytes: 1024, Format: model.ArtifactFormatSquashFS, Path: "/models/hub", ImageSrc: "/"}}
		tk.RuntimeHints.ArtifactHost, tk.RuntimeHints.NeedsSquashFS = dataHost, true
	}
	return tk
}

// The store guard for a service with a fetch dataset: the storage
// credential is accepted when every Shock artifact (the dataset, and the
// image when it is a Shock node) is on the credential's host and nothing
// else stages through Shock. The image-on-host, dataset-elsewhere case is
// built directly (the parser refuses it at registration).
func TestStorageCredential_ServiceDatasetGuard(t *testing.T) {
	ctx := context.Background()
	shockFile := map[string]any{"class": "File", "path": "SHOCK://" + storageHost + "/node/" + svcImageNode}
	tests := []struct {
		name        string
		imageHost   string
		dataHost    string
		job         map[string]any
		dest        string
		submittedBy string
		wantErr     error
	}{
		{"local image, dataset on the credential's host", "", storageHost, nil, "", storageService, nil},
		{"Shock image and dataset on the credential's host", storageHost, storageHost, nil, "", storageService, nil},
		{"dataset on another host", "", "other.example.org", nil, "", storageService, ErrStorageCredentialNotServiceImage},
		{"Shock image on the host, dataset on another", storageHost, "other.example.org", nil, "", storageService, ErrStorageCredentialNotServiceImage},
		{"Shock image on another host, dataset on the host", "other.example.org", storageHost, nil, "", storageService, ErrStorageCredentialNotServiceImage},
		{"no Shock artifact", "", "", nil, "", storageService, ErrStorageCredentialNotServiceImage},
		{"dataset, shock:// path in the job", "", storageHost, map[string]any{"d": shockFile}, "", storageService, ErrStorageCredentialNotServiceImage},
		{"dataset, Shock destination", "", storageHost, nil, "Shock://" + storageHost, storageService, ErrStorageCredentialNotServiceImage},
		{"dataset, user submission", "", storageHost, nil, "", "alice@bvbrc", ErrStorageCredentialNotService},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			st.ConfigureTokenEncryption(testTokenCipher(t), true)
			if err := st.CreateSubmission(ctx, storageSubmission("sub_si", tt.submittedBy, storageSecretA)); err != nil {
				t.Fatalf("create submission: %v", err)
			}
			task := svcDatasetTask("svc_g", "sub_si", tt.imageHost, tt.dataHost, storageSecretA)
			task.Job = tt.job
			task.RuntimeHints.OutputDestination = tt.dest
			err := st.CreateTask(ctx, task)
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("CreateTask: %v", err)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("CreateTask err = %v, want %v", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), storageSecretA) {
				t.Errorf("error contains the credential: %v", err)
			}
		})
	}
}

// Checkout of a local-image service with a fetch dataset carrying the
// storage credential: the answer holds it, the task row loses it and the
// submission's storage token and host are cleared, as for a Shock image.
func TestCheckoutTask_ServiceDatasetDropsStorageCredential(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	st.ConfigureTokenEncryption(testTokenCipher(t), true)
	sub := storageSubmission("sub_svc", storageService, storageSecretA)
	sub.State = model.SubmissionStateRunning
	if err := st.CreateSubmission(ctx, sub); err != nil {
		t.Fatalf("create submission: %v", err)
	}
	mustCreateTask(t, st, svcDatasetTask("svc_ds", "sub_svc", "", storageHost, storageSecretA))
	w := fetchServiceWorker("wrk_svc")
	w.ArtifactFormats = sifSquashFS
	mustCreateWorker(t, st, w)

	got, err := st.CheckoutTask(ctx, "wrk_svc", svcGroup, model.RuntimeApptainer)
	if err != nil || got == nil {
		t.Fatalf("checkout = (%v, %v), want the service", got, err)
	}
	if so := got.RuntimeHints.StagerOverrides; so == nil || so.StorageCredential != storageSecretA || so.StorageCredentialHost != storageHost {
		t.Fatalf("checkout answer without the storage credential: %+v", got.RuntimeHints.StagerOverrides)
	}
	stored := mustGetTask(t, st, "svc_ds")
	if so := stored.RuntimeHints.StagerOverrides; so != nil && (so.StorageCredential != "" || so.StorageCredentialHost != "") {
		t.Errorf("task row keeps the storage credential: %+v", so)
	}
	if len(stored.RuntimeHints.FetchDatasets()) != 1 || stored.RuntimeHints.Image != nil {
		t.Errorf("task row lost its dataset or gained an image: %+v", stored.RuntimeHints)
	}
	if raw := rawTaskHints(t, st, "svc_ds"); strings.Contains(raw, "storage_credential") || strings.Contains(raw, storageSecretA) {
		t.Errorf("raw runtime_hints still hold the credential: %q", raw)
	}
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
}
