package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/model"
)

// cachedImageWorker is newImageWorker with an image of spec already in its
// cache (fetched by an earlier task) and the cache denied to jobs, as New
// sets it up.
func cachedImageWorker(t *testing.T) (*Worker, *model.ImageSpec, string) {
	t.Helper()
	installRecordingApptainer(t)
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte(strings.Repeat("private", 500)))
	w := newImageWorker(t, host)
	w.inputRoots = toolexec.DenyRoots(w.artifacts.dir)
	if res := runCWLTask(t, w, shockImageTask("task_owner", spec)); res.State != model.TaskStateSuccess {
		t.Fatalf("fetching task: %s %q", res.State, res.Stderr)
	}
	return w, spec, filepath.Join(w.artifacts.dir, spec.SHA256, artifactImageName)
}

// A tool cannot run a cached (private) image by naming its file: neither by
// its absolute path, nor through --image-dir (a link in it to the cached
// file or to the cache), nor on the token-image path; nothing is launched.
func TestExecuteTask_CachedImageByPathRefused(t *testing.T) {
	tests := []struct {
		name  string
		image func(t *testing.T, w *Worker, cached string) string
		hints func(spec *model.ImageSpec) *model.RuntimeHints
	}{
		{"absolute path", func(t *testing.T, w *Worker, cached string) string { return cached }, nil},
		{"link to the cached file in --image-dir", func(t *testing.T, w *Worker, cached string) string {
			w.imageDir = t.TempDir()
			if err := os.Symlink(cached, filepath.Join(w.imageDir, "mine.sif")); err != nil {
				t.Fatal(err)
			}
			return "mine.sif"
		}, nil},
		{"link to the cache in --image-dir", func(t *testing.T, w *Worker, cached string) string {
			w.imageDir = t.TempDir()
			if err := os.Symlink(w.artifacts.dir, filepath.Join(w.imageDir, "c")); err != nil {
				t.Fatal(err)
			}
			rel, _ := filepath.Rel(w.artifacts.dir, cached)
			return "c/" + rel
		}, nil},
		{"token-image path", func(t *testing.T, w *Worker, cached string) string { return cached },
			func(spec *model.ImageSpec) *model.RuntimeHints {
				return tokHints("tb_1", nil, []string{spec.SHA256})
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, spec, cached := cachedImageWorker(t)
			appt := filepath.Dir(firstOnPath(t, "apptainer"))
			_ = os.Remove(filepath.Join(appt, "args"))
			task := &model.Task{ID: "task_thief", Tool: dockerTool(tc.image(t, w, cached)), Job: map[string]any{}}
			if tc.hints != nil {
				task.RuntimeHints = tc.hints(spec)
			}
			res := runCWLTask(t, w, task)
			if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "artifact cache") {
				t.Fatalf("state = %s, stderr = %q; want FAILED naming the artifact cache", res.State, res.Stderr)
			}
			if _, err := os.Stat(filepath.Join(appt, "args")); !os.IsNotExist(err) {
				t.Error("apptainer ran")
			}
		})
	}
}

// The whole image step has one deadline: a download that does not finish
// in time fails the task before launch, with a message naming the limit.
func TestExecuteTask_ShockImageStepDeadline(t *testing.T) {
	appt := installRecordingApptainer(t)
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte("slow image"))
	shock.dlDelay = time.Second
	old := artifactImageStepTimeout
	artifactImageStepTimeout = 200 * time.Millisecond
	t.Cleanup(func() { artifactImageStepTimeout = old })
	w := newImageWorker(t, host)
	res := runCWLTask(t, w, shockImageTask("task_slow", spec))
	if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "did not finish within 200ms") {
		t.Fatalf("state = %s, stderr = %q", res.State, res.Stderr)
	}
	if _, err := os.Stat(filepath.Join(appt, "args")); !os.IsNotExist(err) {
		t.Error("apptainer ran")
	}
}

// firstOnPath returns the first name on PATH.
func firstOnPath(t *testing.T, name string) string {
	t.Helper()
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		p := filepath.Join(d, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	t.Fatalf("%s not on PATH", name)
	return ""
}

// The service path refuses a cached image named by path or through
// --image-dir before anything is staged or launched.
func TestServiceImage_CachedImageRefused(t *testing.T) {
	w, _, cached := cachedImageWorker(t)
	w.imageDir = t.TempDir()
	if err := os.Symlink(cached, filepath.Join(w.imageDir, "mine.sif")); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{cached, "mine.sif"} {
		tool, err := w.parser.ParseToolFromMap(dockerTool(ref))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := w.serviceImage("svc_thief", tool); err == nil || !strings.Contains(err.Error(), "artifact cache") {
			t.Errorf("%s: err = %v, want a refusal naming the artifact cache", ref, err)
		}
	}
}
