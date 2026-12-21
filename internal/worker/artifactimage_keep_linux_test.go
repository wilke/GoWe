//go:build linux

package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A kept service running a cached Shock image is taken up again with its
// image's use (no Shock request, no fetch); its pin and use end with it.
func TestKeepServices_AdoptShockImage(t *testing.T) {
	shrinkServiceTimers(t)
	setHook(t, &adoptedPollInterval, 20*time.Millisecond)
	fs := newFakeServer(t, regRespResumed)
	lo, _ := freePortRange(t, 3)
	w := keepTestWorker(t, fs, 2, &syncBuffer{})
	w.artifacts = newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})

	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte(strings.Repeat("kept", 500)))
	u, err := w.artifacts.use(context.Background(), imageArtifact(spec), artifactSourceFor(host))
	if err != nil {
		t.Fatal(err)
	}
	u.release()
	reads, downloads := shock.counts()

	cmd, exited := startGroupLeader(t)
	st := keptState(t, w, "svc_kimg", cmd.Process.Pid, lo)
	st.ImagePath = u.path
	if err := writeServiceState(serviceStateDir(w.workDir), st); err != nil {
		t.Fatal(err)
	}
	if err := w.artifacts.pin(spec.SHA256, "svc_kimg", st.PID, st.StartTime); err != nil {
		t.Fatal(err)
	}
	fs.assigned = append(fs.assigned, assignedService("svc_kimg"))
	run := startWorker(t, w)
	waitLong(t, "taken up", func() bool { return w.active.has("svc_kimg") })
	waitFor(t, "use lock held", func() bool {
		l, err := w.artifacts.tryLock(w.artifacts.lockPath(spec.SHA256+".use"), syscall.LOCK_EX)
		if err == nil {
			_ = unlockFile(l)
		}
		return err != nil
	})
	if r, d := shock.counts(); r != reads || d != downloads {
		t.Errorf("adoption talked to Shock: reads %d->%d, downloads %d->%d", reads, r, downloads, d)
	}

	fs.setCancelTasks("svc_kimg")
	if !stoppedWithin(exited, 10*time.Second) {
		t.Fatal("service not stopped")
	}
	waitLong(t, "report", func() bool { _, ok := fs.result("svc_kimg"); return ok })
	waitFor(t, "task done", func() bool { return !w.active.has("svc_kimg") })
	pin := filepath.Join(w.artifacts.dir, artifactPinsDir, spec.SHA256, "svc_kimg")
	waitFor(t, "pin removed", func() bool { _, err := os.Lstat(pin); return errors.Is(err, os.ErrNotExist) })
	waitFor(t, "use lock released", func() bool {
		l, err := w.artifacts.tryLock(w.artifacts.lockPath(spec.SHA256+".use"), syscall.LOCK_EX)
		if err == nil {
			_ = unlockFile(l)
		}
		return err == nil
	})
	_ = run.stop()
}

// A kept service with a fetch dataset (artifact_paths) is taken up again
// with the use of its image and of its dataset; both pins and uses end with
// it.
func TestKeepServices_AdoptFetchDataset(t *testing.T) {
	shrinkServiceTimers(t)
	setHook(t, &adoptedPollInterval, 20*time.Millisecond)
	fs := newFakeServer(t, regRespResumed)
	lo, _ := freePortRange(t, 3)
	w := keepTestWorker(t, fs, 2, &syncBuffer{})
	w.artifacts = newTestArtifactCache(t, filepath.Join(t.TempDir(), "cache"), artifactCacheConfig{})

	shock, _, host := newArtifactShock(t)
	spec := shock.addImage(host, 1, []byte(strings.Repeat("kept", 500)))
	ds := shock.addDataset(host, 2, "weights", "/models/hub", squashContent("K", 500))
	var paths []string
	for _, s := range []artifactSpec{imageArtifact(spec), datasetArtifact(ds)} {
		u, err := w.artifacts.use(context.Background(), s, artifactSourceFor(host))
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, u.path)
		u.release()
	}
	reads, downloads := shock.counts()

	cmd, exited := startGroupLeader(t)
	st := keptState(t, w, "svc_kds", cmd.Process.Pid, lo)
	st.ImagePath, st.ArtifactPaths = paths[0], paths[1:]
	if err := writeServiceState(serviceStateDir(w.workDir), st); err != nil {
		t.Fatal(err)
	}
	for _, sha := range []string{spec.SHA256, ds.SHA256} {
		if err := w.artifacts.pin(sha, "svc_kds", st.PID, st.StartTime); err != nil {
			t.Fatal(err)
		}
	}
	fs.assigned = append(fs.assigned, assignedService("svc_kds"))
	run := startWorker(t, w)
	waitLong(t, "taken up", func() bool { return w.active.has("svc_kds") })
	for _, sha := range []string{spec.SHA256, ds.SHA256} {
		waitFor(t, "use lock held", func() bool { return !useFree(t, w.artifacts, sha) })
	}
	if r, d := shock.counts(); r != reads || d != downloads {
		t.Errorf("adoption talked to Shock: reads %d->%d, downloads %d->%d", reads, r, downloads, d)
	}

	fs.setCancelTasks("svc_kds")
	if !stoppedWithin(exited, 10*time.Second) {
		t.Fatal("service not stopped")
	}
	waitLong(t, "report", func() bool { _, ok := fs.result("svc_kds"); return ok })
	waitFor(t, "task done", func() bool { return !w.active.has("svc_kds") })
	for _, sha := range []string{spec.SHA256, ds.SHA256} {
		pin := filepath.Join(w.artifacts.dir, artifactPinsDir, sha, "svc_kds")
		waitFor(t, "pin removed", func() bool { _, err := os.Lstat(pin); return errors.Is(err, os.ErrNotExist) })
		waitFor(t, "use lock released", func() bool { return useFree(t, w.artifacts, sha) })
	}
	_ = run.stop()
}
