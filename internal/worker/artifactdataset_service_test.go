package worker

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// A user's service with a Shock image and a fetch dataset: both fetched
// before the launch, the state file records the dataset's cached file
// (artifact_paths) next to image_path, a pin per sha keeps both while the
// process lives; when the service ends the pins are removed and the uses
// released.
func TestService_FetchDataset(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	shrinkServiceTimers(t)
	installCachedImageApptainer(t)
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte(strings.Repeat("model", 1000)))
	ds := shock.addDataset(host, 2, "weights", "/models/hub", squashContent("W", 1000))

	task := serviceTask("svc_ds", "healthy", nil)
	task.Tool["requirements"] = map[string]any{"DockerRequirement": map[string]any{"dockerPull": "shock://" + host + "/node/" + spec.NodeID}}
	task.Tool["hints"] = map[string]any{"gowe:Image": map[string]any{"sha256": spec.SHA256, "size_bytes": float64(spec.SizeBytes)}}
	img := *spec
	task.RuntimeHints.Image = &img
	task.RuntimeHints.StagerOverrides = &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}}
	withFetchDatasets(t, task, ds)

	fs := newFakeServer(t, regRespService, task)
	w := serviceTestWorker(t, fs, 1, &syncBuffer{})
	w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true})
	w.artifacts = newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
	w.inputRoots = toolexec.DenyRoots(w.artifacts.dir)
	run := startWorker(t, w)

	waitLong(t, "ready", func() bool { s, _ := registryState(w, "svc_ds"); return s == model.ServiceStateReady })
	if r, d := shock.counts(); r != 4 || d != 2 {
		t.Errorf("node reads %d, downloads %d; want 4 (phase 1 and each use), 2", r, d)
	}
	st, err := readServiceState(filepath.Join(w.workDir, ".gowe-services", "svc_ds.json"))
	wantImage := filepath.Join(w.artifacts.dir, spec.SHA256, artifactImageName)
	wantData := filepath.Join(w.artifacts.dir, ds.SHA256, artifactImageName)
	if err != nil || st.ImagePath != wantImage || !slices.Equal(st.ArtifactPaths, []string{wantData}) {
		t.Fatalf("state file: %+v, %v", st, err)
	}
	var pins []string
	for _, sha := range []string{spec.SHA256, ds.SHA256} {
		pin := filepath.Join(w.artifacts.dir, artifactPinsDir, sha, "svc_ds")
		pins = append(pins, pin)
		if pid, start, err := readPin(pin); err != nil || pid != st.PID || start != st.StartTime {
			t.Errorf("pin of %s: %d %d %v", sha, pid, start, err)
		}
		if useFree(t, w.artifacts, sha) {
			t.Errorf("use of %s not held while the service runs", sha)
		}
	}

	fs.setCancelTasks("svc_ds")
	waitLong(t, "report", func() bool { _, ok := fs.result("svc_ds"); return ok })
	waitFor(t, "task goroutine done", func() bool { return !w.active.has("svc_ds") })
	for i, sha := range []string{spec.SHA256, ds.SHA256} {
		if _, err := os.Lstat(pins[i]); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("pin of %s after the service ended: %v", sha, err)
		}
		if !useFree(t, w.artifacts, sha) {
			t.Errorf("use of %s still held after the service ended", sha)
		}
	}
	_ = run.stop()
}

// The storage credential is scrubbed right after the whole artifact step,
// also for a service with a local image and a fetch dataset, whatever the
// outcome: neither the stage-in nor the launch sees it. (Until a storage
// credential may fetch a service's datasets, serviceRefusal refuses such a
// task first; the hook puts the credential on after that check.)
func TestService_ArtifactStepScrubsStorageCredential(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	for i, refuse := range []bool{false, true} {
		name := "fetched"
		if refuse {
			name = "download refused"
		}
		t.Run(name, func(t *testing.T) {
			shrinkServiceTimers(t)
			installFakeModelApptainer(t)
			probe := probeImageStep(t)
			shock, _, host := newArtifactShock(t)
			ds := shock.addDataset(host, 1, "weights", "/models/hub", squashContent("W", 1000))
			if refuse {
				shock.mu.Lock()
				shock.refuseDownload = map[string]int{ds.NodeID: 403}
				shock.echoAuth = true
				shock.mu.Unlock()
			}
			id := "svc_scrub_" + string(rune('a'+i))
			task := withFetchDatasets(t, serviceTask(id, "healthy", nil), ds)
			task.RuntimeHints.StagerOverrides = &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}}
			setHook(t, &testHookBeforeServiceArtifacts, func(tk *model.Task) {
				tk.RuntimeHints.StagerOverrides.StorageCredential = storageTestCred
				tk.RuntimeHints.StagerOverrides.StorageCredentialHost = host
			})
			fs := newFakeServer(t, regRespService, task)
			w := serviceTestWorker(t, fs, 1, &syncBuffer{})
			w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true})
			w.artifacts = newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
			w.inputRoots = toolexec.DenyRoots(w.artifacts.dir)
			run := startWorker(t, w)
			if refuse {
				waitLong(t, "report", func() bool { _, ok := fs.result(id); return ok })
				res, _ := fs.result(id)
				if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "HTTP 403") || strings.Contains(res.Stderr, storageTestCred) {
					t.Errorf("result %s %q", res.State, res.Stderr)
				}
				if probe.failed.Load() != 1 || probe.prepared.Load() != 0 || probe.launched.Load() != 0 {
					t.Errorf("failed %d, prepared %d, launched %d", probe.failed.Load(), probe.prepared.Load(), probe.launched.Load())
				}
			} else {
				waitLong(t, "ready", func() bool { s, _ := registryState(w, id); return s == model.ServiceStateReady })
				shock.mu.Lock()
				for j, au := range shock.auth {
					if au != "OAuth "+storageTestCred {
						t.Errorf("request %d: Authorization %q", j, au)
					}
				}
				shock.mu.Unlock()
				fs.setCancelTasks(id)
				waitLong(t, "report", func() bool { _, ok := fs.result(id); return ok })
			}
			if probe.stepped.Load() != 1 || probe.leaked.Load() {
				t.Errorf("artifact steps %d, credential left %v", probe.stepped.Load(), probe.leaked.Load())
			}
			_ = run.stop()
		})
	}
}
