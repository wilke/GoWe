package scheduler

import (
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

// serviceDatasetCWL is serviceImageCWL with a fetch dataset (fetchDataset)
// on dataHost under the tool's hints.
func serviceDatasetCWL(image, dataHost string) string {
	entry := `      gowe:ResourceData:
        datasets:
          - id: weights
            mode: fetch
            source: "shock://` + dataHost + `/node/` + fetchDataNode + `"
            sha256: ` + fetchDataSHA + `
            size_bytes: 1024
            format: squashfs
            path: /models/hub
`
	return strings.Replace(serviceImageCWL(image), "        port_input: port\n", "        port_input: port\n"+entry, 1)
}

// A service identity's service with a fetch dataset gets the storage
// credential when every Shock artifact (the dataset, and the image when it
// is a Shock node) is on the storage host and nothing else stages through
// Shock; every neighbour fails before dispatch, and a user's service is
// unchanged.
func TestDispatch_ServiceDatasetCredential(t *testing.T) {
	onHost := "shock://" + storageTestHost + "/node/" + storageTestNode
	shockData := map[string]any{"class": "File", "location": onHost}
	tests := []struct {
		name     string
		image    string
		dataHost string
		data     any
		dest     string
		mods     []func(*model.Submission)
		wantErr  string // "" = QUEUED
		wantCred bool
		wantTok  bool
	}{
		{name: "local image, dataset on the storage host", image: "vllm.sif", dataHost: storageTestHost,
			mods: []func(*model.Submission){serviceSubmission(storageTestToken)}, wantCred: true},
		{name: "Shock image and dataset on the storage host", image: onHost, dataHost: storageTestHost,
			mods: []func(*model.Submission){serviceSubmission(storageTestToken)}, wantCred: true},
		{name: "dataset on another host", image: "vllm.sif", dataHost: "other.example.org",
			mods: []func(*model.Submission){serviceSubmission(storageTestToken)}, wantErr: `fetch dataset "weights" is on Shock host "other.example.org"`},
		{name: "dataset, no storage token", image: "vllm.sif", dataHost: storageTestHost,
			mods: []func(*model.Submission){serviceSubmission("")}, wantErr: model.ServiceShockImageRefused},
		{name: "dataset, shock:// input", image: "vllm.sif", dataHost: storageTestHost, data: shockData,
			mods: []func(*model.Submission){serviceSubmission(storageTestToken)}, wantErr: model.ServiceShockStagingRefused},
		{name: "dataset, shock:// destination", image: "vllm.sif", dataHost: storageTestHost, dest: shockDest,
			mods: []func(*model.Submission){serviceSubmission(storageTestToken)}, wantErr: model.ServiceShockStagingRefused},
		{name: "user's service, dataset", image: "vllm.sif", dataHost: storageTestHost, wantTok: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputs := map[string]any{"port": 8000}
			if tt.data != nil {
				inputs["data"] = tt.data
			}
			mods := append([]func(*model.Submission){func(s *model.Submission) { s.Inputs = inputs }}, tt.mods...)
			e := newCredEnv(t, serviceDatasetCWL(tt.image, tt.dataHost), nil, tt.dest, mods...)
			task := e.run(t)
			if !task.IsService {
				t.Fatalf("task is not a service: %+v", task)
			}
			if tt.wantErr != "" {
				if task.State != model.TaskStateFailed || !strings.Contains(task.Stderr, tt.wantErr) {
					t.Fatalf("state = %s, stderr = %q; want FAILED with %q", task.State, task.Stderr, tt.wantErr)
				}
				if storageCred(task) != "" || hasCredential(task) || strings.Contains(task.Stderr, storageTestToken) {
					t.Errorf("a refused service carries or names a credential: %+v", task.RuntimeHints)
				}
				return
			}
			if task.State != model.TaskStateQueued {
				t.Fatalf("state = %s, stderr = %q; want QUEUED", task.State, task.Stderr)
			}
			if len(task.RuntimeHints.FetchDatasets()) != 1 {
				t.Fatalf("fetch datasets = %+v", task.RuntimeHints.RequiredDatasets)
			}
			if got := storageCred(task) == storageTestToken && storageCredHost(task) == storageTestHost; got != tt.wantCred {
				t.Errorf("storage credential attached = %v, want %v (%+v)", got, tt.wantCred, task.RuntimeHints.StagerOverrides)
			}
			if !tt.wantCred && storageCred(task) != "" {
				t.Error("unexpected storage credential")
			}
			if got := hasCredential(task); got != tt.wantTok {
				t.Errorf("user token attached = %v, want %v", got, tt.wantTok)
			}
		})
	}
}

// The service rule on tasks built directly, also for a Shock image on the
// storage host with a dataset elsewhere (the parser's one-host rule refuses
// it at registration and dispatch): serviceStorageCredentialRefusal and
// serviceArtifactCredential agree.
func TestServiceStorageCredentialRefusal_Artifacts(t *testing.T) {
	image := func(host string) *model.ImageSpec {
		return &model.ImageSpec{Host: host, NodeID: storageTestNode, SHA256: shockImgSHA, SizeBytes: 1024}
	}
	tests := []struct {
		name    string
		img     *model.ImageSpec
		ds      []model.DatasetRequirement
		job     map[string]any
		dest    string
		token   string
		user    bool
		wantErr string // "" = allowed
		cred    bool   // serviceArtifactCredential
	}{
		{name: "local image, dataset on the host", ds: []model.DatasetRequirement{fetchDataset(storageTestHost)}, token: storageTestToken, cred: true},
		{name: "Shock image and dataset on the host", img: image(storageTestHost), ds: []model.DatasetRequirement{fetchDataset(storageTestHost)}, token: storageTestToken, cred: true},
		{name: "dataset on another host", ds: []model.DatasetRequirement{fetchDataset("other.example.org")}, token: storageTestToken,
			wantErr: `fetch dataset "weights" is on Shock host "other.example.org"`},
		{name: "Shock image on the host, dataset on another", img: image(storageTestHost), ds: []model.DatasetRequirement{fetchDataset("other.example.org")}, token: storageTestToken,
			wantErr: `fetch dataset "weights" is on Shock host "other.example.org"`},
		{name: "Shock image on another host, dataset on the host", img: image("other.example.org"), ds: []model.DatasetRequirement{fetchDataset(storageTestHost)}, token: storageTestToken,
			wantErr: `the image is on Shock host "other.example.org"`},
		{name: "storage token, no artifact", token: storageTestToken, wantErr: model.ServiceStorageCredentialRefused},
		{name: "dataset, no storage token", ds: []model.DatasetRequirement{fetchDataset(storageTestHost)}, wantErr: model.ServiceShockImageRefused},
		{name: "dataset, shock:// job location", ds: []model.DatasetRequirement{fetchDataset(storageTestHost)}, token: storageTestToken,
			job: map[string]any{"d": map[string]any{"class": "File", "path": "SHOCK://" + storageTestHost + "/node/" + storageTestNode}}, wantErr: model.ServiceShockStagingRefused},
		{name: "dataset, shock:// destination", ds: []model.DatasetRequirement{fetchDataset(storageTestHost)}, token: storageTestToken, dest: shockDest,
			wantErr: model.ServiceShockStagingRefused},
		{name: "user's service, dataset", ds: []model.DatasetRequirement{fetchDataset(storageTestHost)}, user: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &model.Task{ExecutorType: model.ExecutorTypeWorker, IsService: true, Job: tt.job, RuntimeHints: &model.RuntimeHints{
				Service: &model.ServiceSpec{PortInput: "port"}, Image: tt.img, RequiredDatasets: tt.ds}}
			sub := &model.Submission{SubmittedBy: storageTestService, StorageToken: tt.token, OutputDestination: tt.dest}
			if tt.token != "" {
				sub.StorageHost = storageTestHost
			}
			if tt.user {
				sub.SubmittedBy = "alice"
			}
			err := serviceStorageCredentialRefusal(task, sub)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("serviceStorageCredentialRefusal = %v, want %q", err, tt.wantErr)
			}
			if got := tt.token != "" && serviceArtifactCredential(task, sub); got != tt.cred {
				t.Errorf("serviceArtifactCredential = %v, want %v", got, tt.cred)
			}
			if got := taskNeedsStorageCredential(task, sub); got != tt.cred {
				t.Errorf("taskNeedsStorageCredential = %v, want %v", got, tt.cred)
			}
		})
	}
}
