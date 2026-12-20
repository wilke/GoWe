package worker

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// installCachedImageApptainer is installFakeModelApptainer for a service
// launched from the artifact cache (the image argument ends in
// /image.sif): it runs the fake model with the arguments after the image.
func installCachedImageApptainer(t *testing.T) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > '" + dir + "/args'\n" +
		"while [ $# -gt 0 ]; do\n" +
		"  case \"$1\" in\n" +
		"    --home) GOWE_TEST_TASKDIR=\"${2%:/var/spool/cwl}\" ;;\n" +
		"    */" + artifactImageName + ") shift; break ;;\n" +
		"  esac\n" +
		"  shift\n" +
		"done\n" +
		"GOWE_TEST_FAKE_MODEL=1\n" +
		"export GOWE_TEST_FAKE_MODEL GOWE_TEST_TASKDIR\n" +
		"exec '" + exe + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "apptainer"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A user's service with a Shock image: fetched with the submitter's token
// before the credential scrub, launched from the cache, its state file
// records the image path, a pin keeps the entry while the process lives;
// when the service ends the pin is removed and the use released.
func TestService_ShockImage(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	shrinkServiceTimers(t)
	installCachedImageApptainer(t)
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte(strings.Repeat("model", 1000)))

	task := serviceTask("svc_img", "healthy", nil)
	task.Tool["requirements"] = map[string]any{"DockerRequirement": map[string]any{"dockerPull": "shock://" + host + "/node/" + spec.NodeID}}
	task.Tool["hints"] = map[string]any{"gowe:Image": map[string]any{"sha256": spec.SHA256, "size_bytes": float64(spec.SizeBytes)}}
	img := *spec
	task.RuntimeHints.Image = &img
	task.RuntimeHints.StagerOverrides = &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}}
	var seen atomic.Pointer[model.Task]
	setHook(t, &testHookAfterServiceLaunch, func(tk *model.Task) { seen.Store(tk) })

	fs := newFakeServer(t, regRespService, task)
	w := serviceTestWorker(t, fs, 1, &syncBuffer{})
	w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true})
	w.artifacts = newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
	run := startWorker(t, w)

	waitLong(t, "ready", func() bool { s, _ := registryState(w, "svc_img"); return s == model.ServiceStateReady })
	if r, d := shock.counts(); r != 1 || d != 1 {
		t.Errorf("node reads %d, downloads %d; want 1, 1", r, d)
	}
	if tk := seen.Load(); tk == nil || taskToken(tk.RuntimeHints) != "" {
		t.Error("the credential was not scrubbed before the launch")
	}
	want := filepath.Join(w.artifacts.dir, spec.SHA256, artifactImageName)
	st, err := readServiceState(filepath.Join(w.workDir, ".gowe-services", "svc_img.json"))
	if err != nil || st.ImagePath != want || st.ImageSHA256 != spec.SHA256 {
		t.Errorf("state file: %+v, %v; want image %s, sha256 %s", st, err, want, spec.SHA256)
	}
	pin := filepath.Join(w.artifacts.dir, artifactPinsDir, spec.SHA256, "svc_img")
	pid, start, err := readPin(pin)
	if err != nil || pid != st.PID || start != st.StartTime {
		t.Errorf("pin: %d %d %v; want the service's process %d %d", pid, start, err, st.PID, st.StartTime)
	}
	if _, err := w.artifacts.tryLock(w.artifacts.lockPath(spec.SHA256+".use"), syscall.LOCK_EX); err == nil {
		t.Error("the use lock is not held while the service runs")
	}

	fs.setCancelTasks("svc_img")
	waitLong(t, "report", func() bool { _, ok := fs.result("svc_img"); return ok })
	waitFor(t, "task goroutine done", func() bool { return !w.active.has("svc_img") })
	if _, err := os.Lstat(pin); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("pin after the service ended: %v", err)
	}
	l, err := w.artifacts.tryLock(w.artifacts.lockPath(spec.SHA256+".use"), syscall.LOCK_EX)
	if err != nil {
		t.Errorf("use lock still held after the service ended: %v", err)
	} else {
		_ = unlockFile(l)
	}
	_ = run.stop()
}

// A service whose image cannot be fetched fails before a port is reserved
// or anything is launched.
func TestService_ShockImageRefusedBeforeLaunch(t *testing.T) {
	shrinkServiceTimers(t)
	installCachedImageApptainer(t)
	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte("model"))
	shock.status = 404
	task := serviceTask("svc_img_404", "healthy", nil)
	task.Tool["requirements"] = map[string]any{"DockerRequirement": map[string]any{"dockerPull": "shock://" + host + "/node/" + spec.NodeID}}
	task.Tool["hints"] = map[string]any{"gowe:Image": map[string]any{"sha256": spec.SHA256, "size_bytes": float64(spec.SizeBytes)}}
	img := *spec
	task.RuntimeHints.Image = &img
	task.RuntimeHints.StagerOverrides = &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: testToken}}
	fs := newFakeServer(t, regRespService, task)
	w := serviceTestWorker(t, fs, 1, &syncBuffer{})
	w.shock = staging.NewShockStager(staging.ShockConfig{DefaultHost: host, Hosts: []string{host}, UseHTTP: true})
	w.artifacts = newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})
	run := startWorker(t, w)
	waitLong(t, "report", func() bool { _, ok := fs.result("svc_img_404"); return ok })
	res, _ := fs.result("svc_img_404")
	if res.State != model.TaskStateFailed || !strings.Contains(res.Stderr, "HTTP 404") {
		t.Errorf("result %s %q, want FAILED naming HTTP 404", res.State, res.Stderr)
	}
	if strings.Contains(res.Stderr, testToken) {
		t.Error("the token is in the report")
	}
	_ = run.stop()
}

// readPin reads a pin file (never through a link).
func readPin(p string) (int, uint64, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	return parsePin(f)
}
