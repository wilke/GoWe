package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// The persistent worker id of a --keep-services worker:
// <workdir>/.gowe-services/worker.json (mode 0600, written atomically like the
// state files) holds the id of the worker row the last registration got,
// with the name, group and host id it was registered with. The next start
// asks to resume that row (registration "worker_id") only when its name,
// group and host id are the same. It is written after every successful
// registration of a --keep-services worker (takeUpServices; not when the
// start is refused because the server did not take the row up) and removed
// after a clean deregistration.

// serviceWorkerFile is the content of worker.json.
type serviceWorkerFile struct {
	WorkerID string `json:"worker_id"`
	Name     string `json:"name"`
	Group    string `json:"group"`
	HostID   string `json:"host_id"`
}

// writeServiceWorkerFile writes f to <dir>/worker.json atomically.
func writeServiceWorkerFile(dir string, f serviceWorkerFile) error {
	data, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("worker id file: %w", err)
	}
	if err := writeFileAtomic(dir, serviceWorkerFileName, data); err != nil {
		return fmt.Errorf("worker id file: %w", err)
	}
	return nil
}

// readServiceWorkerFile reads <dir>/worker.json (a regular file only, at most
// serviceStateMaxBytes). The error wraps fs.ErrNotExist when there is none.
func readServiceWorkerFile(dir string) (serviceWorkerFile, error) {
	var f serviceWorkerFile
	data, err := readSmallRegularFile(filepath.Join(dir, serviceWorkerFileName), serviceStateMaxBytes)
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return f, err
	}
	return f, nil
}

// savedWorkerID returns the worker id of worker.json when it was written on
// this host (the same host id, and a non-empty id), else "" (logged when a
// file was there but is not used). An id saved under another worker name or
// group is returned too, with one WARN: the server does not resume such a
// row, and takeUpServices then decides by whether kept services still run
// (a renamed worker must not stop them).
func (w *Worker) savedWorkerID(name, group string) string {
	f, err := readServiceWorkerFile(w.svcStateDir)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	path := filepath.Join(w.svcStateDir, serviceWorkerFileName)
	if err != nil {
		w.logger.Warn("ignoring an unreadable worker id file: registering as a new worker", "path", path, "error", err)
		return ""
	}
	if f.WorkerID == "" || f.HostID != w.hostID {
		w.logger.Info("the worker id file is of another host or names no worker: registering as a new worker",
			"path", path, "file_name", f.Name, "file_group", f.Group, "file_host_id", f.HostID)
		return ""
	}
	if f.Name != name || f.Group != group {
		w.logger.Warn("the worker id file was written under another worker name or group: the server will not take that row up again",
			"path", path, "file_name", f.Name, "file_group", f.Group, "name", name, "group", group)
	}
	return f.WorkerID
}

// saveWorkerID writes worker.json for the registered worker id. When that
// fails (one WARN), this worker process keeps no service (keepsServices):
// its next start could not ask the server for this row, so a service left
// running would be stopped there while the server still holds it RUNNING.
// At shutdown it stops and reports its services and deregisters, as without
// --keep-services.
func (w *Worker) saveWorkerID(id, name, group string) {
	err := writeServiceWorkerFile(w.svcStateDir, serviceWorkerFile{WorkerID: id, Name: name, Group: group, HostID: w.hostID})
	if err != nil {
		w.workerIDUnsaved.Store(true)
		w.logger.Warn("worker id file not written: at shutdown this worker stops its services and deregisters as without --keep-services (its next start could not take them up)", "error", err)
	}
}

// removeServiceWorkerFile removes worker.json (after a clean
// deregistration: the row is gone).
func (w *Worker) removeServiceWorkerFile() {
	err := os.Remove(filepath.Join(w.svcStateDir, serviceWorkerFileName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.logger.Warn("worker id file not removed", "error", err)
	}
}
