package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/pkg/model"
)

// Container images stored as Shock nodes (RuntimeHints.Image, built by the
// scheduler at dispatch from the final merged tool): the worker fetches the
// image into its artifact cache (artifactcache.go) with the task's Shock
// credential and launches the cached file. The shock:// reference itself is
// never passed to a launcher.

// shockImageRefusal returns why a task with a Shock image (or whose tool
// names one) cannot run on this worker, before anything is fetched or
// staged: the image derived again from task.Tool (parser.ImageSpecFromTool,
// as the scheduler derives it) must equal RuntimeHints.Image; the worker
// needs an artifact cache, the Apptainer runtime and the image's host on
// --shock-host; and such a task never gets the token injected. nil for a
// task without a Shock image.
func (w *Worker) shockImageRefusal(task *model.Task) error {
	var hinted *model.ImageSpec
	if task.RuntimeHints != nil {
		hinted = task.RuntimeHints.Image
	}
	var derived *model.ImageSpec
	if task.HasTool() {
		var err error
		if derived, err = parser.ImageSpecFromTool(task.Tool); err != nil {
			return fmt.Errorf("container image: %w", err)
		}
	}
	if hinted == nil && derived == nil {
		return nil
	}
	if hinted == nil || derived == nil || *hinted != *derived {
		return errors.New("container image: the task's Shock image (runtime hints) does not match the image its tool declares; the task is not run")
	}
	if w.artifacts == nil {
		return fmt.Errorf("container image shock://%s/node/%s: this worker cannot fetch images from Shock (no --artifact-cache-dir)", hinted.Host, hinted.NodeID)
	}
	if w.containerRuntime != "apptainer" {
		return fmt.Errorf("container image shock://%s/node/%s: a Shock image runs only with the Apptainer runtime (this worker's runtime is %q)", hinted.Host, hinted.NodeID, w.containerRuntime)
	}
	if w.shock == nil || !w.shock.HostAllowed(hinted.Host) {
		return fmt.Errorf("container image shock://%s/node/%s: Shock host %q is not on this worker's --shock-host list", hinted.Host, hinted.NodeID, hinted.Host)
	}
	if task.RuntimeHints.InjectBVBRCToken {
		return errors.New("container image: a tool whose image is a Shock node never receives the submitter's token")
	}
	return nil
}

// unpinServiceImage removes the artifact-cache pin a service (taskID) holds
// on its image path (its state file's image_path), once its process has
// ended. A path outside this worker's cache is left alone.
func (w *Worker) unpinServiceImage(path, taskID string) {
	if w.artifacts == nil || path == "" {
		return
	}
	if sha, ok := w.artifacts.shaOfImage(path); ok {
		w.artifacts.unpin(sha, taskID)
	}
}

// adoptServiceImage takes up the use of the cached image an adopted service
// runs (its state file's image_path; "" = none): no Shock request and no
// fetch, the process is already running. A failure is logged (WARN) and
// changes nothing else: the service's pin keeps the entry while it runs.
func (w *Worker) adoptServiceImage(ctx context.Context, taskID, path string) *artifactUse {
	if path == "" {
		return nil
	}
	if w.artifacts == nil {
		w.logger.Warn("the adopted service runs an image of an artifact cache this worker does not use (no --artifact-cache-dir); its pin keeps it", "task_id", taskID, "image", path)
		return nil
	}
	use, err := w.artifacts.adoptUse(ctx, path)
	if err != nil {
		w.logger.Warn("the adopted service's cached image is not taken up again; its pin keeps it", "task_id", taskID, "image", path, "error", err)
		return nil
	}
	return use
}

// hasTaskShockImage reports whether the task runs a Shock image.
func hasTaskShockImage(task *model.Task) bool {
	return task.RuntimeHints != nil && task.RuntimeHints.Image != nil
}

// fetchTaskImage returns the task's Shock image from the artifact cache
// (fetched, verified and authorised with the task's credential, bound to the
// image's host: the storage credential when the task carries one, else the
// submitter's token), holding its use until release. shockRefusal and
// shockImageRefusal passed before. The whole step (waiting for another
// task's download included) has artifactImageStepTimeout. The error is
// masked with the task's credentials.
func (w *Worker) fetchTaskImage(ctx context.Context, task *model.Task) (*artifactUse, error) {
	hints := task.RuntimeHints
	spec := hints.Image
	cred := taskShockToken(hints)
	if cred == "" {
		return nil, errors.New("container image: the task carries no Shock credential: Shock is never used anonymously")
	}
	src := w.shock.WithTokenForHost(cred, spec.Host)
	stepCtx, cancel := context.WithTimeout(ctx, artifactImageStepTimeout)
	defer cancel()
	use, err := w.artifacts.use(stepCtx, spec, src)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if stepCtx.Err() != nil {
			err = fmt.Errorf("the image step did not finish within %s", artifactImageStepTimeout)
		}
		return nil, newRedactedError(fmt.Errorf("container image shock://%s/node/%s: %w", spec.Host, spec.NodeID, err), taskCredentialMask(hints))
	}
	return use, nil
}

// artifactImageStepTimeout bounds a task's whole image step (lock waits,
// node read, download); a variable so tests can shrink it.
var artifactImageStepTimeout = 2 * time.Hour
