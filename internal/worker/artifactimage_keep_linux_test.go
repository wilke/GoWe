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
	u, err := w.artifacts.use(context.Background(), spec, artifactSourceFor(host))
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
