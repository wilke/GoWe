package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// squashContent is a fake SquashFS image: the magic, then n copies of tag.
func squashContent(tag string, n int) []byte {
	return []byte(squashFSMagic + strings.Repeat(tag, n))
}

// addDataset stores content under a new node id (n as for addImage) and
// returns the fetch dataset id mounted at path.
func (f *artifactShock) addDataset(host string, n int, id, path string, content []byte) model.DatasetRequirement {
	spec := f.addImage(host, n, content)
	return model.DatasetRequirement{
		ID: id, Mode: model.DatasetModeFetch, Source: "shock://" + host + "/node/" + spec.NodeID,
		Host: host, NodeID: spec.NodeID, SHA256: spec.SHA256, SizeBytes: spec.SizeBytes,
		Format: model.ArtifactFormatSquashFS, Path: path, ImageSrc: "/",
	}
}

// fetchEntry is ds as a gowe:ResourceData datasets entry.
func fetchEntry(ds model.DatasetRequirement) map[string]any {
	return map[string]any{
		"id": ds.ID, "mode": "fetch", "source": ds.Source, "sha256": ds.SHA256,
		"size_bytes": float64(ds.SizeBytes), "format": "squashfs", "path": ds.Path,
	}
}

// withFetchDatasets declares ds in the task's tool (gowe:ResourceData under
// hints) and routes them as the scheduler does (RequiredDatasets,
// ArtifactHost, NeedsSquashFS).
func withFetchDatasets(t *testing.T, task *model.Task, ds ...model.DatasetRequirement) *model.Task {
	t.Helper()
	hints, _ := task.Tool["hints"].(map[string]any)
	if hints == nil {
		hints = map[string]any{}
		task.Tool["hints"] = hints
	}
	var entries []any
	for _, d := range ds {
		entries = append(entries, fetchEntry(d))
	}
	hints["gowe:ResourceData"] = map[string]any{"datasets": entries}
	fetch, err := parser.FetchDatasetsFromTool(task.Tool)
	if err != nil {
		t.Fatalf("fetch datasets: %v", err)
	}
	task.RuntimeHints.RequiredDatasets = fetch
	task.RuntimeHints.ArtifactHost = fetch[0].Host
	task.RuntimeHints.NeedsSquashFS = true
	return task
}

// datasetBatchTask is a batch task running the local image img.sif with the
// submitter's token.
func datasetBatchTask(id string) *model.Task {
	return &model.Task{
		ID: id, Job: map[string]any{}, Tool: dockerTool("img.sif"),
		RuntimeHints: &model.RuntimeHints{
			StagerOverrides: &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}},
		},
	}
}

// newDatasetWorker is newImageWorker with an image dir holding img.sif, a
// cache configured by cfg and the cache denied to jobs, as New sets it up.
func newDatasetWorker(t *testing.T, cfg artifactCacheConfig, hosts ...string) *Worker {
	t.Helper()
	w := newImageWorker(t, hosts...)
	w.artifacts = newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), cfg)
	w.imageDir = t.TempDir()
	writeSIF(t, w.imageDir, "img.sif", "image bytes")
	w.inputRoots = toolexec.DenyRoots(w.artifacts.dir)
	return w
}

// datasetMountArg is the --mount value of ds's cached file.
func datasetMountArg(w *Worker, ds model.DatasetRequirement) string {
	return "type=bind,source=" + filepath.Join(w.artifacts.dir, ds.SHA256, artifactImageName) + ",destination=" + ds.Path + ",image-src=" + ds.ImageSrc + ",ro"
}

// useFree reports whether no task holds the entry sha's use lock.
func useFree(t *testing.T, c *artifactCache, sha string) bool {
	t.Helper()
	l, err := c.tryLock(c.lockPath(sha+".use"), syscall.LOCK_EX)
	if err != nil {
		return false
	}
	_ = unlockFile(l)
	return true
}

// A batch task with a Shock image and two fetch datasets: all fetched with
// the task's token, the image launched from the cache, each dataset mounted
// read-only; the next task authorises each again (one node read each) and
// downloads nothing.
func TestExecuteTask_FetchDatasets(t *testing.T) {
	appt := installRecordingApptainer(t)
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte(strings.Repeat("SIF", 2000)))
	a := shock.addDataset(host, 2, "weights-a", "/models/a", squashContent("A", 3000))
	b := shock.addDataset(host, 3, "weights-b", "/models/b/hub", squashContent("B", 3000))
	w := newDatasetWorker(t, artifactCacheConfig{}, host)

	res := runCWLTask(t, w, withFetchDatasets(t, shockImageTask("task_ds_1", spec), a, b))
	if res.State != model.TaskStateSuccess {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	raw, err := os.ReadFile(filepath.Join(appt, "args"))
	if err != nil {
		t.Fatalf("apptainer not run: %v", err)
	}
	args := strings.Split(strings.TrimSpace(string(raw)), "\n")
	for _, ds := range []model.DatasetRequirement{a, b} {
		i := slices.Index(args, datasetMountArg(w, ds))
		if i < 1 || args[i-1] != "--mount" {
			t.Errorf("no --mount %s in\n%s", datasetMountArg(w, ds), raw)
		}
	}
	if !slices.Contains(args, filepath.Join(w.artifacts.dir, spec.SHA256, artifactImageName)) {
		t.Errorf("the cached image is not launched:\n%s", raw)
	}
	// Each artifact's node is read in phase 1 and again under its use lock.
	if r, d := shock.counts(); r != 6 || d != 3 {
		t.Errorf("node reads %d, downloads %d; want 6, 3", r, d)
	}

	res = runCWLTask(t, w, withFetchDatasets(t, shockImageTask("task_ds_2", spec), a, b))
	if res.State != model.TaskStateSuccess {
		t.Fatalf("second task: state = %s, stderr = %q", res.State, res.Stderr)
	}
	if r, d := shock.counts(); r != 12 || d != 3 {
		t.Errorf("after the second task: node reads %d, downloads %d; want 12, 3", r, d)
	}
	shock.mu.Lock()
	for i, au := range shock.auth {
		if au != "OAuth "+testToken || shock.hosts[i] != host {
			t.Errorf("request %d: Authorization %q to %s", i, au, shock.hosts[i])
		}
	}
	shock.mu.Unlock()
	for _, sha := range []string{spec.SHA256, a.SHA256, b.SHA256} {
		if !useFree(t, w.artifacts, sha) {
			t.Errorf("use of %s still held after the task", sha)
		}
	}
}

// Shock refuses one artifact: on its node read, nothing is downloaded; on
// its download, the artifacts taken before it are released. Either way
// nothing is launched and the error is masked.
func TestExecuteTask_FetchDatasetRefused(t *testing.T) {
	for _, onDownload := range []bool{false, true} {
		name := "node read"
		if onDownload {
			name = "download"
		}
		t.Run(name, func(t *testing.T) {
			appt := installRecordingApptainer(t)
			shock, _, host := newArtifactShock(t)
			a := shock.addDataset(host, 1, "a", "/models/a", squashContent("A", 500))
			b := shock.addDataset(host, 2, "b", "/models/b", squashContent("B", 500))
			first, second := a, b
			if second.SHA256 < first.SHA256 {
				first, second = second, first
			}
			shock.mu.Lock()
			shock.echoAuth = true
			if onDownload {
				shock.refuseDownload = map[string]int{second.NodeID: 403}
			} else {
				shock.refuse = map[string]int{second.NodeID: 403}
			}
			shock.mu.Unlock()
			w := newDatasetWorker(t, artifactCacheConfig{}, host)
			res := runCWLTask(t, w, withFetchDatasets(t, datasetBatchTask("task_ds_403"), a, b))
			if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "HTTP 403") || !strings.Contains(res.Stderr, `dataset "`+second.ID+`"`) {
				t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
			}
			if strings.Contains(res.Stderr, testToken) {
				t.Errorf("stderr carries the token: %q", res.Stderr)
			}
			if _, err := os.Stat(filepath.Join(appt, "args")); !os.IsNotExist(err) {
				t.Error("apptainer ran")
			}
			_, d := shock.counts()
			if !onDownload && d != 0 {
				t.Errorf("downloads = %d, want none", d)
			}
			if onDownload && !cachedEntry(w.artifacts, first.SHA256) {
				t.Error("the first artifact was not fetched")
			}
			if !useFree(t, w.artifacts, first.SHA256) || !useFree(t, w.artifacts, second.SHA256) {
				t.Error("a use is still held after the refusal")
			}
		})
	}
}

// cachedEntry reports whether the cache holds a regular file for sha.
func cachedEntry(c *artifactCache, sha string) bool {
	fi, err := os.Lstat(c.imagePath(sha))
	return err == nil && fi.Mode().IsRegular()
}

// The task's artifacts must fit within --artifact-cache-size together:
// refused before any download.
func TestExecuteTask_FetchDatasetsAboveLimit(t *testing.T) {
	appt := installRecordingApptainer(t)
	shock, _, host := newArtifactShock(t)
	a := shock.addDataset(host, 1, "a", "/models/a", squashContent("A", 2000))
	b := shock.addDataset(host, 2, "b", "/models/b", squashContent("B", 2000))
	w := newDatasetWorker(t, artifactCacheConfig{MaxBytes: 3000}, host)
	res := runCWLTask(t, w, withFetchDatasets(t, datasetBatchTask("task_ds_big"), a, b))
	if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "--artifact-cache-size") || !strings.Contains(res.Stderr, "4008 bytes") {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	if r, d := shock.counts(); r != 2 || d != 0 {
		t.Errorf("node reads %d, downloads %d; want 2, 0", r, d)
	}
	if _, err := os.Stat(filepath.Join(appt, "args")); !os.IsNotExist(err) {
		t.Error("apptainer ran")
	}
}

// The sum counts every artifact of the task, cached or not: with the larger
// sha cached and the smaller missing, the task is refused before any
// download (fetching the first would evict its own later artifact).
func TestExecuteTask_FetchDatasetsSumAboveLimit(t *testing.T) {
	appt := installRecordingApptainer(t)
	shock, _, host := newArtifactShock(t)
	a := shock.addDataset(host, 1, "a", "/models/a", squashContent("A", 1000))
	b := shock.addDataset(host, 2, "b", "/models/b", squashContent("B", 1000))
	if b.SHA256 < a.SHA256 {
		a, b = b, a // a is taken first
	}
	w := newDatasetWorker(t, artifactCacheConfig{MaxBytes: 1500}, host)
	u, err := w.artifacts.use(context.Background(), datasetArtifact(b), artifactSourceFor(host))
	if err != nil {
		t.Fatal(err)
	}
	u.release()
	_, before := shock.counts()
	res := runCWLTask(t, w, withFetchDatasets(t, datasetBatchTask("task_ds_sum"), a, b))
	if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "--artifact-cache-size") || !strings.Contains(res.Stderr, "2008 bytes") {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	if _, d := shock.counts(); d != before {
		t.Errorf("downloads %d -> %d, want none", before, d)
	}
	if !cachedEntry(w.artifacts, b.SHA256) {
		t.Error("the cached artifact was evicted")
	}
	if _, err := os.Stat(filepath.Join(appt, "args")); !os.IsNotExist(err) {
		t.Error("apptainer ran")
	}
}

// A task's own earlier artifact (held) is never evicted to make room for
// its next one: the task fails, the entry stays. The task's artifacts fit
// the limit together; another task's entry in use takes the rest.
func TestExecuteTask_FetchDatasetsKeepOwnEarlier(t *testing.T) {
	installRecordingApptainer(t)
	shock, _, host := newArtifactShock(t)
	a := shock.addDataset(host, 1, "a", "/models/a", squashContent("A", 1000))
	b := shock.addDataset(host, 2, "b", "/models/b", squashContent("B", 1000))
	other := shock.addDataset(host, 3, "other", "/models/other", squashContent("O", 1000))
	if b.SHA256 < a.SHA256 {
		a, b = b, a // a is taken first
	}
	w := newDatasetWorker(t, artifactCacheConfig{MaxBytes: 2500}, host)
	u, err := w.artifacts.use(context.Background(), datasetArtifact(a), artifactSourceFor(host))
	if err != nil {
		t.Fatal(err)
	}
	u.release()
	held, err := w.artifacts.use(context.Background(), datasetArtifact(other), artifactSourceFor(host))
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()
	res := runCWLTask(t, w, withFetchDatasets(t, datasetBatchTask("task_ds_own"), a, b))
	if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "cannot make room") {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	if !cachedEntry(w.artifacts, a.SHA256) {
		t.Error("the task's own earlier artifact was evicted")
	}
}

// Phase 2 authorises each artifact again under its use lock: a node that
// turns 403 after phase 1 fails the task, nothing launched, uses released.
func TestExecuteTask_FetchDatasetReauthorised(t *testing.T) {
	appt := installRecordingApptainer(t)
	shock, _, host := newArtifactShock(t)
	a := shock.addDataset(host, 1, "a", "/models/a", squashContent("A", 500))
	b := shock.addDataset(host, 2, "b", "/models/b", squashContent("B", 500))
	first, second := a, b
	if second.SHA256 < first.SHA256 {
		first, second = second, first
	}
	shock.mu.Lock()
	shock.refuseFromRead = map[string]int{second.NodeID: 2} // phase 1 passes
	shock.mu.Unlock()
	w := newDatasetWorker(t, artifactCacheConfig{}, host)
	res := runCWLTask(t, w, withFetchDatasets(t, datasetBatchTask("task_ds_reauth"), a, b))
	if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "HTTP 403") || !strings.Contains(res.Stderr, `dataset "`+second.ID+`"`) {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	if _, err := os.Stat(filepath.Join(appt, "args")); !os.IsNotExist(err) {
		t.Error("apptainer ran")
	}
	shock.mu.Lock()
	reads := shock.readsOf[second.NodeID]
	shock.mu.Unlock()
	if reads != 2 {
		t.Errorf("node reads of the second artifact = %d, want 2 (phase 1 and its use)", reads)
	}
	if !useFree(t, w.artifacts, first.SHA256) || !useFree(t, w.artifacts, second.SHA256) {
		t.Error("a use is still held after the refusal")
	}
}

// A dataset whose file is not a SquashFS image fails the task before
// launch; the cache entry stays (it is what the node holds).
func TestExecuteTask_FetchDatasetNotSquashFS(t *testing.T) {
	appt := installRecordingApptainer(t)
	shock, _, host := newArtifactShock(t)
	a := shock.addDataset(host, 1, "a", "/models/a", []byte(strings.Repeat("not squashfs", 100)))
	w := newDatasetWorker(t, artifactCacheConfig{}, host)
	res := runCWLTask(t, w, withFetchDatasets(t, datasetBatchTask("task_ds_magic"), a))
	if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "not a SquashFS image") {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	if _, err := os.Stat(filepath.Join(appt, "args")); !os.IsNotExist(err) {
		t.Error("apptainer ran")
	}
	if !cachedEntry(w.artifacts, a.SHA256) {
		t.Error("the entry was removed")
	}
	if !useFree(t, w.artifacts, a.SHA256) {
		t.Error("use still held")
	}
}

// A service identity's batch task: its storage credential fetches the
// datasets, sent only to the host it is bound to.
func TestExecuteTask_FetchDatasetsStorageCredential(t *testing.T) {
	installRecordingApptainer(t)
	shock, _, host := newArtifactShock(t)
	a := shock.addDataset(host, 1, "a", "/models/a", squashContent("A", 500))
	w := newDatasetWorker(t, artifactCacheConfig{}, host, "other.example.org")
	task := withFetchDatasets(t, datasetBatchTask("task_ds_cred"), a)
	task.RuntimeHints.StagerOverrides = &model.StagerOverrides{StorageCredential: storageTestCred, StorageCredentialHost: host}
	res := runCWLTask(t, w, task)
	if res.State != model.TaskStateSuccess {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	shock.mu.Lock()
	defer shock.mu.Unlock()
	if len(shock.auth) != 2 {
		t.Errorf("requests %d, want 2", len(shock.auth))
	}
	for i, au := range shock.auth {
		if au != "OAuth "+storageTestCred || shock.hosts[i] != host {
			t.Errorf("request %d: Authorization %q to %s", i, au, shock.hosts[i])
		}
	}
}

// The storage credential is bound to its host: an artifact on another host
// is refused by the fetch itself (no request), and by shockRefusal before.
func TestFetchTaskArtifacts_StorageCredentialOtherHost(t *testing.T) {
	shock, _, host := newArtifactShock(t)
	a := shock.addDataset(host, 1, "a", "/models/a", squashContent("A", 500))
	w := newDatasetWorker(t, artifactCacheConfig{}, host, "other.example.org")
	task := withFetchDatasets(t, datasetBatchTask("task_ds_other"), a)
	task.RuntimeHints.StagerOverrides = &model.StagerOverrides{StorageCredential: storageTestCred, StorageCredentialHost: "other.example.org"}
	set, err := w.fetchTaskArtifacts(context.Background(), task)
	if err == nil || !strings.Contains(err.Error(), "the task's storage credential is bound to") {
		set.release()
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), storageTestCred) {
		t.Errorf("error names the credential: %v", err)
	}
	if r, d := shock.counts(); r != 0 || d != 0 {
		t.Errorf("node reads %d, downloads %d; want none", r, d)
	}
	if err := w.shockRefusal(task); err == nil || !strings.Contains(err.Error(), `fetch dataset "a"`) {
		t.Errorf("shockRefusal = %v", err)
	}
}

func TestShockRefusal_FetchDataset(t *testing.T) {
	const host = "shock.example.org"
	ds := model.DatasetRequirement{ID: "w", Mode: model.DatasetModeFetch, Host: host, NodeID: artifactTestNode, SHA256: strings.Repeat("a", 64)}
	task := func(mod func(*model.Task)) *model.Task {
		tk := &model.Task{Tool: map[string]any{"class": "CommandLineTool"}, RuntimeHints: &model.RuntimeHints{
			RequiredDatasets: []model.DatasetRequirement{ds},
			StagerOverrides:  &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}},
		}}
		if mod != nil {
			mod(tk)
		}
		return tk
	}
	w := &Worker{shock: staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host, "other.example.org"}})}
	if err := w.shockRefusal(task(nil)); err != nil {
		t.Errorf("allowed: %v", err)
	}
	if err := w.shockRefusal(noCred(task(nil))); err == nil || !strings.Contains(err.Error(), "no credential") {
		t.Errorf("no credential: %v", err)
	}
	if err := (&Worker{}).shockRefusal(task(nil)); err == nil || !strings.Contains(err.Error(), "--shock-host") {
		t.Errorf("no Shock staging: %v", err)
	}
	off := &Worker{shock: staging.NewShockStager(staging.ShockConfig{DefaultHost: "other.example.org"})}
	if err := off.shockRefusal(task(nil)); err == nil || !strings.Contains(err.Error(), "--shock-host list") {
		t.Errorf("host off the list: %v", err)
	}
	bound := task(func(tk *model.Task) {
		tk.RuntimeHints.StagerOverrides = &model.StagerOverrides{StorageCredential: storageTestCred, StorageCredentialHost: "other.example.org"}
	})
	if err := w.shockRefusal(bound); err == nil || !strings.Contains(err.Error(), "storage credential is bound to") {
		t.Errorf("storage credential on another host: %v", err)
	}
}

func TestShockArtifactRefusal_FetchDataset(t *testing.T) {
	shock, _, host := newArtifactShock(t)
	a := shock.addDataset(host, 1, "a", "/models/a", squashContent("A", 10))
	b := shock.addDataset(host, 2, "b", "/models/b", squashContent("B", 10))
	worker := func(mod func(w *Worker)) *Worker {
		w := newDatasetWorker(t, artifactCacheConfig{}, host)
		if mod != nil {
			mod(w)
		}
		return w
	}
	routed := func(mod func(tk *model.Task)) func() *model.Task {
		return func() *model.Task {
			tk := withFetchDatasets(t, datasetBatchTask("t"), a, b)
			if mod != nil {
				mod(tk)
			}
			return tk
		}
	}
	tests := []struct {
		name    string
		w       *Worker
		task    func() *model.Task
		wantErr string
	}{
		{"routed as declared", worker(nil), routed(nil), ""},
		{"routed in another order", worker(nil), routed(func(tk *model.Task) { slices.Reverse(tk.RuntimeHints.RequiredDatasets) }), ""},
		{"server did not route them", worker(nil), routed(func(tk *model.Task) { tk.RuntimeHints.RequiredDatasets = nil }), "did not route"},
		{"hints name another sha256", worker(nil), routed(func(tk *model.Task) { tk.RuntimeHints.RequiredDatasets[0].SHA256 = strings.Repeat("c", 64) }), "do not match"},
		{"hints name another path", worker(nil), routed(func(tk *model.Task) { tk.RuntimeHints.RequiredDatasets[0].Path = "/models/z" }), "do not match"},
		{"hints lack one", worker(nil), routed(func(tk *model.Task) { tk.RuntimeHints.RequiredDatasets = tk.RuntimeHints.RequiredDatasets[:1] }), "do not match"},
		{"tool lacks them", worker(nil), routed(func(tk *model.Task) { delete(tk.Tool["hints"].(map[string]any), "gowe:ResourceData") }), "do not match"},
		{"invalid path in the tool", worker(nil), routed(func(tk *model.Task) {
			tk.Tool["hints"].(map[string]any)["gowe:ResourceData"].(map[string]any)["datasets"].([]any)[0].(map[string]any)["path"] = "/etc/x"
		}), "fetch dataset:"},
		{"no artifact cache", worker(func(w *Worker) { w.artifacts = nil }), routed(nil), "--artifact-cache-dir"},
		{"docker runtime", worker(func(w *Worker) { w.containerRuntime = "docker" }), routed(nil), "Apptainer"},
		{"host not on --shock-host", worker(func(w *Worker) {
			w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: "other.example.org"})
		}), routed(nil), "--shock-host"},
		{"token injection", worker(nil), routed(func(tk *model.Task) { tk.RuntimeHints.InjectBVBRCToken = true }), "never receives"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.w.shockArtifactRefusal(tc.task())
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// A task whose tool declares fetch datasets the server did not route fails
// before anything is staged or fetched.
func TestExecuteTask_FetchDatasetNotRouted(t *testing.T) {
	appt := installRecordingApptainer(t)
	shock, _, host := newArtifactShock(t)
	a := shock.addDataset(host, 1, "a", "/models/a", squashContent("A", 10))
	w := newDatasetWorker(t, artifactCacheConfig{}, host)
	task := withFetchDatasets(t, datasetBatchTask("task_ds_old"), a)
	task.RuntimeHints.RequiredDatasets, task.RuntimeHints.ArtifactHost, task.RuntimeHints.NeedsSquashFS = nil, "", false
	res := runCWLTask(t, w, task)
	if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "did not route") {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	if r, d := shock.counts(); r != 0 || d != 0 {
		t.Errorf("Shock requests: %d, %d", r, d)
	}
	if _, err := os.Stat(filepath.Join(appt, "args")); !os.IsNotExist(err) {
		t.Error("apptainer ran")
	}
}

// A service carrying a storage credential with a fetch dataset is accepted
// when every Shock artifact (the dataset, and the image when it is a Shock
// node) is on the credential's host and nothing else stages through Shock;
// a user's service with a dataset is not looked at.
func TestServiceRefusal_StorageCredentialFetchDataset(t *testing.T) {
	const host = "shock.example.org"
	ds := func(h string) []model.DatasetRequirement {
		return []model.DatasetRequirement{{ID: "w", Mode: model.DatasetModeFetch, Host: h, NodeID: artifactTestNode, SHA256: strings.Repeat("a", 64)}}
	}
	image := func(h string) *model.ImageSpec {
		return &model.ImageSpec{Host: h, NodeID: artifactTestNode, SHA256: strings.Repeat("b", 64)}
	}
	storage := &model.StagerOverrides{StorageCredential: storageTestCred, StorageCredentialHost: host}
	user := &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}}
	shockFile := map[string]any{"class": "File", "path": "SHOCK://" + host + "/node/" + artifactTestNode}
	tests := []struct {
		name    string
		image   *model.ImageSpec
		ds      []model.DatasetRequirement
		job     map[string]any
		dest    string
		so      *model.StagerOverrides
		wantErr string
	}{
		{name: "local image, dataset on the credential's host", ds: ds(host), so: storage},
		{name: "Shock image and dataset on the credential's host", image: image(host), ds: ds(host), so: storage},
		{name: "dataset on another host", ds: ds("other.example.org"), so: storage, wantErr: `fetch dataset "w" is on Shock host "other.example.org"`},
		{name: "Shock image on the host, dataset on another", image: image(host), ds: ds("other.example.org"), so: storage, wantErr: `fetch dataset "w" is on Shock host "other.example.org"`},
		{name: "no Shock artifact", so: storage, wantErr: "has none"},
		{name: "dataset, shock:// path in the job", ds: ds(host), job: map[string]any{"d": shockFile}, so: storage, wantErr: "cannot stage through Shock"},
		{name: "dataset, Shock destination", ds: ds(host), dest: "Shock://" + host, so: storage, wantErr: "cannot stage through Shock"},
		{name: "user's service, dataset", ds: ds(host), so: user},
		{name: "user's service, dataset on another host", ds: ds("other.example.org"), so: user},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &model.Task{Job: tt.job, RuntimeHints: &model.RuntimeHints{
				Service:           &model.ServiceSpec{PortInput: "port"},
				Image:             tt.image,
				RequiredDatasets:  tt.ds,
				OutputDestination: tt.dest,
				StagerOverrides:   tt.so,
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

// A worker that fetches from Shock registers artifact_formats [sif,
// squashfs] with artifact_fetch; one that does not sends neither.
func TestRegister_ArtifactFormats(t *testing.T) {
	for _, fetch := range []bool{false, true} {
		fs := newFakeServer(t, regRespOld)
		w := newLoopTestWorker(t, fs.srv.URL, newBlockingRuntime(), 1, nil)
		w.artifactFetch, w.artifactHosts = fetch, []string{"shock.example.org"}
		run := startWorker(t, w)
		waitFor(t, "registration", func() bool { return fs.registration() != nil })
		_ = run.stop()
		body := fs.registration()
		got, present := body["artifact_formats"]
		if fetch && (body["artifact_fetch"] != true || !reflect.DeepEqual(got, []any{"sif", "squashfs"})) {
			t.Errorf("fetching worker: artifact_fetch %v, artifact_formats %v", body["artifact_fetch"], got)
		}
		if !fetch && (present || body["artifact_fetch"] != nil) {
			t.Errorf("worker without fetch: artifact_fetch %v, artifact_formats %v", body["artifact_fetch"], got)
		}
	}
}

// The state file records the datasets' cached files; an older file without
// the field reads as none.
func TestServiceState_ArtifactPaths(t *testing.T) {
	dir := t.TempDir()
	st := serviceState{TaskID: "svc_a", PID: 100, PGID: 100, StartTime: 5, WorkerPID: 200, WorkerStartTime: 6, ImagePath: "/c/i/image.sif", ArtifactPaths: []string{"/c/a/image.sif", "/c/b/image.sif"}}
	if err := writeServiceState(dir, st); err != nil {
		t.Fatal(err)
	}
	got, err := readServiceState(filepath.Join(dir, "svc_a.json"))
	if err != nil || got.ImagePath != st.ImagePath || !slices.Equal(got.ArtifactPaths, st.ArtifactPaths) {
		t.Fatalf("read %+v, %v", got, err)
	}
	var old serviceState
	if err := json.Unmarshal([]byte(`{"task_id":"svc_b","image_path":"/c/i/image.sif"}`), &old); err != nil || old.ArtifactPaths != nil {
		t.Errorf("older file: %+v, %v", old, err)
	}
}

// Adoption takes up the use of every cached file (no Shock request) and
// the end unpins each.
func TestAdoptServiceArtifacts(t *testing.T) {
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte("image"))
	a := shock.addDataset(host, 2, "a", "/models/a", squashContent("A", 10))
	w := newDatasetWorker(t, artifactCacheConfig{}, host)
	var paths []string
	for _, s := range []artifactSpec{imageArtifact(spec), datasetArtifact(a)} {
		u, err := w.artifacts.use(context.Background(), s, artifactSourceFor(host))
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, u.path)
		u.release()
		if err := w.artifacts.pin(s.SHA256, "svc_ad", os.Getpid(), 1); err != nil {
			t.Fatal(err)
		}
	}
	reads, _ := shock.counts()
	set := w.adoptServiceArtifacts(context.Background(), "svc_ad", paths[0], paths[1:])
	if set.image == nil || len(set.datasets) != 1 || set.datasets[0].use.sha != a.SHA256 {
		t.Fatalf("adopted %+v", set)
	}
	if useFree(t, w.artifacts, spec.SHA256) || useFree(t, w.artifacts, a.SHA256) {
		t.Error("a use is not held after the adoption")
	}
	if r, _ := shock.counts(); r != reads {
		t.Error("the adoption read a node")
	}
	set.release()
	w.unpinServiceArtifacts("svc_ad", paths...)
	for _, sha := range []string{spec.SHA256, a.SHA256} {
		if !useFree(t, w.artifacts, sha) {
			t.Errorf("use of %s held after release", sha)
		}
		if _, err := os.Lstat(filepath.Join(w.artifacts.dir, artifactPinsDir, sha, "svc_ad")); !os.IsNotExist(err) {
			t.Errorf("pin of %s left: %v", sha, err)
		}
	}
}
