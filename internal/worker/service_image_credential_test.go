package worker

import (
	iofs "io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// A service carrying a storage credential (a service identity's
// storage_token) is accepted only for Shock artifacts on the credential's
// host, staging nothing else through Shock (here: a Shock image; fetch
// datasets in TestServiceRefusal_StorageCredentialFetchDataset).
func TestServiceRefusal_ImageCredential(t *testing.T) {
	const host = "shock.example.org"
	image := &model.ImageSpec{Host: host, NodeID: artifactTestNode, SHA256: strings.Repeat("a", 64)}
	shockFile := map[string]any{"class": "File", "path": "SHOCK://" + host + "/node/" + artifactTestNode}
	tests := []struct {
		name    string
		image   *model.ImageSpec
		job     map[string]any
		dest    string
		credOK  bool // credential host = host
		wantErr string
	}{
		{name: "image on the credential's host", image: image, credOK: true},
		{name: "no image", wantErr: "has none", credOK: true},
		{name: "image on another host", image: &model.ImageSpec{Host: "other.example.org", NodeID: artifactTestNode}, credOK: true, wantErr: `"other.example.org"`},
		{name: "credential bound to another host", image: image, wantErr: "not \"other.example.org\""},
		{name: "shock:// path in the job", image: image, job: map[string]any{"d": shockFile}, credOK: true, wantErr: "cannot stage through Shock"},
		{name: "Shock destination", image: image, dest: "Shock://" + host, credOK: true, wantErr: "cannot stage through Shock"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			credHost := host
			if !tt.credOK {
				credHost = "other.example.org"
			}
			task := &model.Task{Job: tt.job, RuntimeHints: &model.RuntimeHints{
				Service:           &model.ServiceSpec{PortInput: "port"},
				Image:             tt.image,
				OutputDestination: tt.dest,
				StagerOverrides:   &model.StagerOverrides{StorageCredential: storageTestCred, StorageCredentialHost: credHost},
			}}
			err := serviceRefusal(task)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("serviceRefusal = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("serviceRefusal = %v, want %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), storageTestCred) {
				t.Errorf("refusal contains the credential: %v", err)
			}
		})
	}
}

// shockImageServiceTask is a service task running the Shock image spec,
// carrying the storage credential bound to spec's host.
func shockImageServiceTask(id string, spec *model.ImageSpec) *model.Task {
	task := serviceTask(id, "healthy", nil)
	task.Tool["requirements"] = map[string]any{"DockerRequirement": map[string]any{"dockerPull": "shock://" + spec.Host + "/node/" + spec.NodeID}}
	task.Tool["hints"] = map[string]any{"gowe:Image": map[string]any{"sha256": spec.SHA256, "size_bytes": float64(spec.SizeBytes)}}
	img := *spec
	task.RuntimeHints.Image = &img
	task.RuntimeHints.StagerOverrides = &model.StagerOverrides{StorageCredential: storageTestCred, StorageCredentialHost: spec.Host}
	return task
}

// A service identity's service: the storage credential fetches the Shock
// image (sent only to the image's host) and is gone before the stage-in and
// the launch; nothing the worker writes (task dir, state file) holds it.
func TestService_ShockImageStorageCredential(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	shrinkServiceTimers(t)
	installCachedImageApptainer(t)
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte(strings.Repeat("model", 1000)))
	task := shockImageServiceTask("svc_cred", spec)

	var beforePrepare, afterLaunch atomic.Pointer[model.StagerOverrides]
	var prepared, launched atomic.Bool
	setHook(t, &testHookBeforeServicePrepare, func(tk *model.Task) {
		if so := tk.RuntimeHints.StagerOverrides; so != nil {
			cp := *so
			beforePrepare.Store(&cp)
		}
		prepared.Store(true)
	})
	setHook(t, &testHookAfterServiceLaunch, func(tk *model.Task) {
		if so := tk.RuntimeHints.StagerOverrides; so != nil {
			cp := *so
			afterLaunch.Store(&cp)
		}
		launched.Store(true)
	})

	fs := newFakeServer(t, regRespService, task)
	w := serviceTestWorker(t, fs, 1, &syncBuffer{})
	w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true})
	w.artifacts = newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
	run := startWorker(t, w)

	waitLong(t, "ready", func() bool { s, _ := registryState(w, "svc_cred"); return s == model.ServiceStateReady })
	if r, d := shock.counts(); r != 1 || d != 1 {
		t.Errorf("node reads %d, downloads %d; want 1, 1", r, d)
	}
	shock.mu.Lock()
	auths, hosts := append([]string(nil), shock.auth...), append([]string(nil), shock.hosts...)
	shock.mu.Unlock()
	for i, a := range auths {
		if a != "OAuth "+storageTestCred || hosts[i] != host {
			t.Errorf("Shock request %d: auth %q to %q, want the storage credential to %s", i, a, hosts[i], host)
		}
	}
	if !prepared.Load() || !launched.Load() {
		t.Fatal("hooks did not run")
	}
	for what, so := range map[string]*model.StagerOverrides{"stage-in": beforePrepare.Load(), "launch": afterLaunch.Load()} {
		if so != nil && (so.StorageCredential != "" || so.StorageCredentialHost != "") {
			t.Errorf("the storage credential is still on the task at the %s: %+v", what, so)
		}
	}
	for _, dir := range []string{filepath.Join(w.workDir, "svc_cred"), filepath.Join(w.workDir, ".gowe-services")} {
		_ = filepath.WalkDir(dir, func(p string, d iofs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if b, rerr := os.ReadFile(p); rerr == nil && strings.Contains(string(b), storageTestCred) {
				t.Errorf("%s holds the storage credential", p)
			}
			return nil
		})
	}

	fs.setCancelTasks("svc_cred")
	waitLong(t, "report", func() bool { _, ok := fs.result("svc_cred"); return ok })
	if res, _ := fs.result("svc_cred"); strings.Contains(res.Stderr, storageTestCred) {
		t.Error("the report names the storage credential")
	}
	_ = run.stop()
}

// A service carrying a storage credential that may not use it fails before
// anything runs: no Shock request, nothing fetched or launched.
func TestService_StorageCredentialRefusedBeforeAnything(t *testing.T) {
	shrinkServiceTimers(t)
	installCachedImageApptainer(t)
	tests := []struct {
		name    string
		mutate  func(task *model.Task, host string)
		allowed bool // the image host is on --shock-host
		wantErr string
	}{
		{"image host not on --shock-host", nil, false, "not on this worker's --shock-host list"},
		{"shock:// input", func(task *model.Task, host string) {
			task.Job["data"] = map[string]any{"class": "File", "location": "shock://" + host + "/node/" + artifactTestNode}
		}, true, "cannot stage through Shock"},
		{"Shock destination", func(task *model.Task, host string) {
			task.RuntimeHints.OutputDestination = "shock://" + host
		}, true, "cannot stage through Shock"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shock, _, host := newArtifactShock(t)
			spec := shock.addImage(host, 1, []byte("model"))
			id := "svc_refused_" + string(rune('a'+i))
			task := shockImageServiceTask(id, spec)
			if tt.mutate != nil {
				tt.mutate(task, host)
			}
			fs := newFakeServer(t, regRespService, task)
			w := serviceTestWorker(t, fs, 1, &syncBuffer{})
			allowed := host
			if !tt.allowed {
				allowed = "127.0.0.1:1"
			}
			w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: allowed, Hosts: []string{allowed}, UseHTTP: true})
			w.artifacts = newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
			run := startWorker(t, w)
			waitLong(t, "report", func() bool { _, ok := fs.result(id); return ok })
			res, _ := fs.result(id)
			if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, tt.wantErr) {
				t.Errorf("result %s %q, want FAILED with %q", res.State, res.Stderr, tt.wantErr)
			}
			if strings.Contains(res.Stderr, storageTestCred) {
				t.Error("the report names the storage credential")
			}
			if r, d := shock.counts(); r != 0 || d != 0 {
				t.Errorf("Shock requests: node reads %d, downloads %d; want none", r, d)
			}
			_ = run.stop()
		})
	}
}

// imageStepProbe records, through the test hooks, what a service's image
// step left on the task and whether the stage-in or the launch was reached.
type imageStepProbe struct {
	stepped  atomic.Int32
	failed   atomic.Int32
	prepared atomic.Int32
	launched atomic.Int32
	leaked   atomic.Bool // a task still held the storage credential after the image step
}

func probeImageStep(t *testing.T) *imageStepProbe {
	p := &imageStepProbe{}
	setHook(t, &testHookAfterServiceArtifacts, func(tk *model.Task, err error) {
		p.stepped.Add(1)
		if err != nil {
			p.failed.Add(1)
		}
		if so := tk.RuntimeHints.StagerOverrides; so != nil && (so.StorageCredential != "" || so.StorageCredentialHost != "") {
			p.leaked.Store(true)
		}
	})
	setHook(t, &testHookBeforeServicePrepare, func(*model.Task) { p.prepared.Add(1) })
	setHook(t, &testHookAfterServiceLaunch, func(*model.Task) { p.launched.Add(1) })
	return p
}

// The image step fails (Shock answers 401, 404 or 500, quoting the
// Authorization header, or the service is cancelled during the download):
// the storage credential is gone from the task right after it, the report
// does not name it, and nothing is staged or launched.
func TestService_ImageStepFailureDropsStorageCredential(t *testing.T) {
	shrinkServiceTimers(t)
	installCachedImageApptainer(t)
	tests := []struct {
		name      string
		status    int
		cancel    bool // cancel the service from the server during a slow download
		wantState model.TaskState
	}{
		{"401", 401, false, model.TaskStateFailed},
		{"404", 404, false, model.TaskStateFailed},
		{"500", 500, false, model.TaskStateFailed},
		{"cancelled during the download", 0, true, model.TaskStateSkipped},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probe := probeImageStep(t)
			shock, _, host := newArtifactShock(t)
			spec := shock.addImage(host, 1, []byte(strings.Repeat("model", 1000)))
			shock.mu.Lock()
			shock.status, shock.echoAuth = tt.status, true
			if tt.cancel {
				shock.dlDelay = 3 * time.Second
			}
			shock.mu.Unlock()
			id := "svc_imgfail_" + string(rune('a'+i))
			task := shockImageServiceTask(id, spec)
			fs := newFakeServer(t, regRespService, task)
			w := serviceTestWorker(t, fs, 1, &syncBuffer{})
			w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true})
			w.artifacts = newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
			run := startWorker(t, w)
			if tt.cancel {
				waitLong(t, "download started", func() bool { _, d := shock.counts(); return d > 0 })
				fs.setCancelTasks(id)
			}
			waitLong(t, "report", func() bool { _, ok := fs.result(id); return ok })
			res, _ := fs.result(id)
			if res.State != tt.wantState {
				t.Errorf("result %s %q, want %s", res.State, res.Stderr, tt.wantState)
			}
			if strings.Contains(res.Stderr, storageTestCred) {
				t.Errorf("the report names the storage credential: %q", res.Stderr)
			}
			if probe.stepped.Load() != 1 || probe.failed.Load() != 1 {
				t.Errorf("image steps %d (failed %d), want 1 failed", probe.stepped.Load(), probe.failed.Load())
			}
			if probe.leaked.Load() {
				t.Error("the storage credential is still on the task after the image step")
			}
			if probe.prepared.Load() != 0 || probe.launched.Load() != 0 {
				t.Errorf("stage-in reached %d times, launch %d times; want neither", probe.prepared.Load(), probe.launched.Load())
			}
			if entries, err := os.ReadDir(filepath.Join(w.workDir, id+"_staging")); err == nil && len(entries) > 0 {
				t.Errorf("something was staged: %v", entries)
			}
			_ = run.stop()
		})
	}
}

// A second service of the same image is a cache hit: authorised with its
// own storage credential (one node read, no download), which is dropped
// afterwards like the first one's.
func TestService_ImageCacheHitStorageCredential(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	shrinkServiceTimers(t)
	installCachedImageApptainer(t)
	probe := probeImageStep(t)
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte(strings.Repeat("model", 1000)))
	first, second := shockImageServiceTask("svc_hit_a", spec), shockImageServiceTask("svc_hit_b", spec)
	fs := newFakeServer(t, regRespService, first, second)
	w := serviceTestWorker(t, fs, 2, &syncBuffer{})
	w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true})
	w.artifacts = newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
	run := startWorker(t, w)

	for _, id := range []string{"svc_hit_a", "svc_hit_b"} {
		waitLong(t, id+" ready", func() bool { s, _ := registryState(w, id); return s == model.ServiceStateReady })
	}
	if r, d := shock.counts(); r != 2 || d != 1 {
		t.Errorf("node reads %d, downloads %d; want 2 (one per service), 1 (the second is a hit)", r, d)
	}
	shock.mu.Lock()
	auths := append([]string(nil), shock.auth...)
	shock.mu.Unlock()
	for i, a := range auths {
		if a != "OAuth "+storageTestCred {
			t.Errorf("Shock request %d without the storage credential: %q", i, a)
		}
	}
	if probe.stepped.Load() != 2 || probe.failed.Load() != 0 || probe.leaked.Load() {
		t.Errorf("image steps %d (failed %d, credential left %v), want 2 clean", probe.stepped.Load(), probe.failed.Load(), probe.leaked.Load())
	}
	fs.setCancelTasks("svc_hit_a", "svc_hit_b")
	for _, id := range []string{"svc_hit_a", "svc_hit_b"} {
		waitLong(t, id+" report", func() bool { _, ok := fs.result(id); return ok })
		if res, _ := fs.result(id); strings.Contains(res.Stderr, storageTestCred) {
			t.Errorf("%s: the report names the storage credential", id)
		}
	}
	_ = run.stop()
}
