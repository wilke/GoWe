package worker

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// shockImageTool is a tool that runs the Shock image spec: dockerPull
// shock://<host>/node/<id> with gowe:Image {sha256, size_bytes}.
func shockImageTool(spec *model.ImageSpec) map[string]any {
	return map[string]any{
		"class": "CommandLineTool", "cwlVersion": "v1.2",
		"baseCommand": []any{"true"},
		"inputs":      map[string]any{},
		"outputs":     map[string]any{},
		"requirements": map[string]any{
			"DockerRequirement": map[string]any{"dockerPull": "shock://" + spec.Host + "/node/" + spec.NodeID},
		},
		"hints": map[string]any{
			"gowe:Image": map[string]any{"sha256": spec.SHA256, "size_bytes": float64(spec.SizeBytes)},
		},
	}
}

// shockImageTask is a task running spec with the submitter's token.
func shockImageTask(id string, spec *model.ImageSpec) *model.Task {
	img := *spec
	return &model.Task{
		ID: id, Job: map[string]any{}, Tool: shockImageTool(spec),
		RuntimeHints: &model.RuntimeHints{
			Image:           &img,
			StagerOverrides: &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}},
		},
	}
}

// installRecordingApptainer puts an "apptainer" on PATH that records its
// arguments (one per line) in <dir>/args and exits 0.
func installRecordingApptainer(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + dir + "/args'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "apptainer"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// newImageWorker is a CWL test worker that can fetch images from host.
func newImageWorker(t *testing.T, hosts ...string) *Worker {
	t.Helper()
	w := newCWLTestWorker(t, "", io.Discard)
	w.allowHostTools = false
	w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: hosts[0], Hosts: hosts, UseHTTP: true})
	w.artifacts = newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
	return w
}

func TestShockImageRefusal(t *testing.T) {
	const host = "shock.example.org"
	spec := &model.ImageSpec{Host: host, NodeID: artifactTestNode, SHA256: strings.Repeat("a", 64), SizeBytes: 10}
	cache := newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
	stager := staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}})
	worker := func(mod func(w *Worker)) *Worker {
		w := &Worker{artifacts: cache, containerRuntime: "apptainer", shock: stager}
		if mod != nil {
			mod(w)
		}
		return w
	}
	tests := []struct {
		name    string
		w       *Worker
		task    func() *model.Task
		wantErr string
	}{
		{"no image at all", worker(nil), func() *model.Task {
			return &model.Task{Tool: map[string]any{"class": "CommandLineTool"}, RuntimeHints: &model.RuntimeHints{}}
		}, ""},
		{"image equal to the tool's", worker(nil), func() *model.Task { return shockImageTask("t", spec) }, ""},
		{"hints name another sha256", worker(nil), func() *model.Task {
			task := shockImageTask("t", spec)
			task.RuntimeHints.Image.SHA256 = strings.Repeat("b", 64)
			return task
		}, "does not match"},
		{"hints name another size", worker(nil), func() *model.Task {
			task := shockImageTask("t", spec)
			task.RuntimeHints.Image.SizeBytes = 11
			return task
		}, "does not match"},
		{"hints without an image in the tool", worker(nil), func() *model.Task {
			task := shockImageTask("t", spec)
			task.Tool = map[string]any{"class": "CommandLineTool"}
			return task
		}, "does not match"},
		{"tool image without hints", worker(nil), func() *model.Task {
			task := shockImageTask("t", spec)
			task.RuntimeHints.Image = nil
			return task
		}, "does not match"},
		{"tool image declared wrongly", worker(nil), func() *model.Task {
			task := shockImageTask("t", spec)
			delete(task.Tool["hints"].(map[string]any), "gowe:Image")
			return task
		}, "gowe:Image"},
		{"no artifact cache", worker(func(w *Worker) { w.artifacts = nil }), func() *model.Task { return shockImageTask("t", spec) }, "--artifact-cache-dir"},
		{"docker runtime", worker(func(w *Worker) { w.containerRuntime = "docker" }), func() *model.Task { return shockImageTask("t", spec) }, "Apptainer"},
		{"host not on --shock-host", worker(func(w *Worker) {
			w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: "other.example.org"})
		}), func() *model.Task { return shockImageTask("t", spec) }, "--shock-host"},
		{"token injection", worker(nil), func() *model.Task {
			task := shockImageTask("t", spec)
			task.RuntimeHints.InjectBVBRCToken = true
			return task
		}, "never receives"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.w.shockImageRefusal(tc.task())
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

func TestShockRefusal_Image(t *testing.T) {
	const host, other = "shock.example.org", "other.example.org"
	w := &Worker{shock: staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host, other}})}
	spec := &model.ImageSpec{Host: host, NodeID: artifactTestNode, SHA256: strings.Repeat("a", 64)}
	storage := func(bound string) *model.Task {
		task := shockImageTask("t", spec)
		task.RuntimeHints.StagerOverrides = &model.StagerOverrides{StorageCredential: "storage-secret-0123456789", StorageCredentialHost: bound}
		return task
	}
	if err := w.shockRefusal(shockImageTask("t", spec)); err != nil {
		t.Errorf("with the submitter's token: %v", err)
	}
	if err := w.shockRefusal(noCred(shockImageTask("t", spec))); err == nil || !strings.Contains(err.Error(), "no credential") {
		t.Errorf("no credential: err = %v", err)
	}
	if err := w.shockRefusal(storage(host)); err != nil {
		t.Errorf("storage credential bound to the image host: %v", err)
	}
	if err := w.shockRefusal(storage(other)); err == nil || !strings.Contains(err.Error(), "storage credential is bound to") {
		t.Errorf("storage credential bound to another host: err = %v", err)
	}
	offList := *spec
	offList.Host = "third.example.org"
	if err := w.shockRefusal(shockImageTask("t", &offList)); err == nil || !strings.Contains(err.Error(), "--shock-host") {
		t.Errorf("image host off the list: err = %v", err)
	}
	if err := (&Worker{}).shockRefusal(shockImageTask("t", spec)); err == nil || !strings.Contains(err.Error(), "--shock-host") {
		t.Errorf("no Shock staging: err = %v", err)
	}
}

// A batch task with a Shock image: fetched once with the task's token into
// the cache, launched from the cached file (never the shock:// reference),
// authorised again on the next task without a second download.
func TestExecuteTask_ShockImage(t *testing.T) {
	appt := installRecordingApptainer(t)
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte(strings.Repeat("SIF", 2000)))
	w := newImageWorker(t, host)

	res := runCWLTask(t, w, shockImageTask("task_img_1", spec))
	if res.State != model.TaskStateSuccess {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	args, err := os.ReadFile(filepath.Join(appt, "args"))
	if err != nil {
		t.Fatalf("apptainer not run: %v", err)
	}
	want := filepath.Join(w.artifacts.dir, spec.SHA256, artifactImageName)
	if !strings.Contains(string(args), "\n"+want+"\n") {
		t.Errorf("apptainer args do not name the cached image %s:\n%s", want, args)
	}
	if strings.Contains(string(args), "shock://") {
		t.Errorf("the shock:// reference reached the launcher:\n%s", args)
	}
	res = runCWLTask(t, w, shockImageTask("task_img_2", spec))
	if res.State != model.TaskStateSuccess {
		t.Fatalf("second task: state = %s, stderr = %q", res.State, res.Stderr)
	}
	if r, d := shock.counts(); r != 2 || d != 1 {
		t.Errorf("node reads %d, downloads %d; want 2, 1", r, d)
	}
	shock.mu.Lock()
	defer shock.mu.Unlock()
	for i, a := range shock.auth {
		if a != "OAuth "+testToken || shock.hosts[i] != host {
			t.Errorf("request %d: Authorization %q to %s", i, a, shock.hosts[i])
		}
	}
	// The task's use is released: the entry can be evicted.
	l, err := w.artifacts.tryLock(w.artifacts.lockPath(spec.SHA256+".use"), 2 /* LOCK_EX */)
	if err != nil {
		t.Errorf("use lock still held after the task: %v", err)
	} else {
		_ = unlockFile(l)
	}
}

// A refused fetch fails the task before anything is staged or run, and its
// error is masked with the task's credentials.
func TestExecuteTask_ShockImageFetchRefusedMasked(t *testing.T) {
	appt := installRecordingApptainer(t)
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte("bytes"))
	shock.status = 403
	shock.echoAuth = true // Shock echoes the credential in its error answer
	w := newImageWorker(t, host)
	task := shockImageTask("task_img_refused", spec)
	task.Job = map[string]any{"in": map[string]any{"class": "File", "location": "https://example.invalid/never-staged"}}
	res := runCWLTask(t, w, task)
	if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "HTTP 403") {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	if strings.Contains(res.Stderr, testToken) {
		t.Errorf("stderr carries the token: %q", res.Stderr)
	}
	if _, err := os.Stat(filepath.Join(appt, "args")); !os.IsNotExist(err) {
		t.Error("apptainer ran")
	}
	if _, d := shock.counts(); d != 0 {
		t.Errorf("downloads = %d", d)
	}
}
