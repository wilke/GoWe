package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/model"
)

// Shock artifacts: a container image stored as a Shock node
// (RuntimeHints.Image) and fetch datasets (SquashFS files, gowe:ResourceData
// mode: fetch, the fetch entries of RuntimeHints.RequiredDatasets), both
// built by the scheduler at dispatch from the final merged tool. The worker
// fetches them into its artifact cache (artifactcache.go) with the task's
// Shock credential, launches the cached image file and mounts each cached
// dataset read-only at its path. The shock:// reference itself is never
// passed to a launcher.

// shockArtifactRefusal returns why a task with a Shock image or a fetch
// dataset (or whose tool declares one) cannot run on this worker, before
// anything is fetched or staged: the image and the fetch datasets derived
// again from task.Tool (parser.ImageSpecFromTool,
// parser.FetchDatasetsFromTool, as the scheduler derives them, which also
// validates every path and image_src) must equal RuntimeHints.Image and the
// fetch entries of RuntimeHints.RequiredDatasets; the worker needs an
// artifact cache, the Apptainer runtime and the Shock host on --shock-host;
// and such a task never gets the token injected. nil for a task without
// either.
func (w *Worker) shockArtifactRefusal(task *model.Task) error {
	if err := w.shockImageRefusal(task); err != nil {
		return err
	}
	hinted := task.RuntimeHints.FetchDatasets()
	var derived []model.DatasetRequirement
	if task.HasTool() {
		var err error
		if derived, err = parser.FetchDatasetsFromTool(task.Tool); err != nil {
			return fmt.Errorf("fetch dataset: %w", err)
		}
	}
	if len(hinted) == 0 && len(derived) == 0 {
		return nil
	}
	if len(hinted) == 0 {
		return errors.New("fetch dataset: the server did not route this task's fetch dataset (gowe:ResourceData mode: fetch; a server older than this worker's release); the task is not run")
	}
	if !sameFetchDatasets(hinted, derived) {
		return errors.New("fetch dataset: the task's fetch datasets (runtime hints) do not match those its tool declares; the task is not run")
	}
	for _, ds := range hinted {
		where := fmt.Sprintf("fetch dataset %q (shock://%s/node/%s)", ds.ID, ds.Host, ds.NodeID)
		switch {
		case w.artifacts == nil:
			return fmt.Errorf("%s: this worker cannot fetch datasets from Shock (no --artifact-cache-dir)", where)
		case w.containerRuntime != "apptainer":
			return fmt.Errorf("%s: a fetched dataset is mounted only with the Apptainer runtime (this worker's runtime is %q)", where, w.containerRuntime)
		case w.shock == nil || !w.shock.HostAllowed(ds.Host):
			return fmt.Errorf("%s: Shock host %q is not on this worker's --shock-host list", where, ds.Host)
		}
	}
	if task.RuntimeHints.InjectBVBRCToken {
		return errors.New("fetch dataset: a tool with a fetch dataset never receives the submitter's token")
	}
	return nil
}

// sameFetchDatasets reports whether a and b hold the same fetch datasets,
// as sets ordered by sha256.
func sameFetchDatasets(a, b []model.DatasetRequirement) bool {
	bySHA := func(x, y model.DatasetRequirement) int { return strings.Compare(x.SHA256, y.SHA256) }
	a, b = slices.Clone(a), slices.Clone(b)
	slices.SortFunc(a, bySHA)
	slices.SortFunc(b, bySHA)
	return slices.Equal(a, b)
}

// shockImageRefusal is shockArtifactRefusal's check of the Shock image:
// the image derived again from task.Tool must equal RuntimeHints.Image; the
// worker needs an artifact cache, the Apptainer runtime and the image's host
// on --shock-host; and such a task never gets the token injected. nil for a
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

// artifactSet is what a task uses from the artifact cache: its Shock image
// (nil = none) and its fetch datasets, each holding its entry's use until
// release.
type artifactSet struct {
	image    *artifactUse
	datasets []datasetUse
}

// datasetUse is a fetch dataset and the use of its cached file. ds is empty
// for a dataset of an adopted service (only its path is known).
type datasetUse struct {
	ds  model.DatasetRequirement
	use *artifactUse
}

// release ends every use (idempotent; nil-safe).
func (s *artifactSet) release() {
	if s == nil {
		return
	}
	s.image.release()
	for _, d := range s.datasets {
		d.use.release()
	}
}

// uses returns the image's use (if any) and every dataset's.
func (s *artifactSet) uses() []*artifactUse {
	if s == nil {
		return nil
	}
	var out []*artifactUse
	if s.image != nil {
		out = append(out, s.image)
	}
	for _, d := range s.datasets {
		if d.use != nil {
			out = append(out, d.use)
		}
	}
	return out
}

// datasetPaths returns the cached files of the datasets (a state file's
// artifact_paths).
func (s *artifactSet) datasetPaths() []string {
	if s == nil {
		return nil
	}
	var out []string
	for _, d := range s.datasets {
		if d.use != nil {
			out = append(out, d.use.path)
		}
	}
	return out
}

// imageMounts returns the Apptainer mounts of the datasets.
func (s *artifactSet) imageMounts() []toolexec.ImageMount {
	if s == nil {
		return nil
	}
	var out []toolexec.ImageMount
	for _, d := range s.datasets {
		out = append(out, toolexec.ImageMount{Source: d.use.path, Destination: d.ds.Path, ImageSrc: d.ds.ImageSrc})
	}
	return out
}

// unpinServiceArtifacts removes the artifact-cache pins a service (taskID)
// holds on its cached files (its state file's image_path and
// artifact_paths), once its process has ended. A path outside this worker's
// cache is left alone.
func (w *Worker) unpinServiceArtifacts(taskID string, paths ...string) {
	if w.artifacts == nil {
		return
	}
	for _, path := range paths {
		if sha, ok := w.artifacts.shaOfImage(path); ok && path != "" {
			w.artifacts.unpin(sha, taskID)
		}
	}
}

// adoptServiceArtifacts takes up the use of the cached files an adopted
// service runs (its state file's image_path, "" = none, and artifact_paths):
// no Shock request and no fetch, the process is already running. A failure
// is logged (WARN) and changes nothing else: the service's pins keep the
// entries while it runs.
func (w *Worker) adoptServiceArtifacts(ctx context.Context, taskID, imagePath string, datasetPaths []string) *artifactSet {
	set := &artifactSet{image: w.adoptServiceArtifact(ctx, taskID, imagePath)}
	for _, p := range datasetPaths {
		if use := w.adoptServiceArtifact(ctx, taskID, p); use != nil {
			set.datasets = append(set.datasets, datasetUse{use: use})
		}
	}
	return set
}

// adoptServiceArtifact takes up the use of one cached file of an adopted
// service ("" = none).
func (w *Worker) adoptServiceArtifact(ctx context.Context, taskID, path string) *artifactUse {
	if path == "" {
		return nil
	}
	if w.artifacts == nil {
		w.logger.Warn("the adopted service uses a file of an artifact cache this worker does not use (no --artifact-cache-dir); its pin keeps it", "task_id", taskID, "file", path)
		return nil
	}
	use, err := w.artifacts.adoptUse(ctx, path)
	if err != nil {
		w.logger.Warn("the adopted service's cached file is not taken up again; its pin keeps it", "task_id", taskID, "file", path, "error", err)
		return nil
	}
	return use
}

// hasTaskShockImage reports whether the task runs a Shock image.
func hasTaskShockImage(task *model.Task) bool {
	return task.RuntimeHints != nil && task.RuntimeHints.Image != nil
}

// hasTaskShockArtifacts reports whether the task runs a Shock image or has
// a fetch dataset.
func hasTaskShockArtifacts(task *model.Task) bool {
	return hasTaskShockImage(task) || len(task.RuntimeHints.FetchDatasets()) > 0
}

// fetchTaskArtifacts returns the task's Shock image and fetch datasets from
// the artifact cache, each fetched (or found), verified and authorised with
// the task's credential, holding their uses until release (on an error
// every use taken is released). shockRefusal and shockArtifactRefusal passed
// before. The credential is bound to one host: the storage credential to
// its StorageCredentialHost (an artifact on another host is refused here,
// before any request), the submitter's token to each artifact's own host.
// The artifacts are taken in ascending sha256 order, in two phases: every
// node is read and checked first (fail fast; the task holds all its
// artifacts at once, so their sizes together must fit within
// --artifact-cache-size), then each is used, authorised again under its use
// lock (a hit, or a download after making room). Each artifact's step
// has its own artifactImageStepTimeout. Every dataset's file must start
// with the SquashFS magic. Errors are masked with the task's credentials; a
// checksum mismatch names only the expected value.
func (w *Worker) fetchTaskArtifacts(ctx context.Context, task *model.Task) (_ *artifactSet, retErr error) {
	hints := task.RuntimeHints
	mask := taskCredentialMask(hints)
	cred := taskShockToken(hints)
	if cred == "" {
		return nil, errors.New("container image or fetch dataset: the task carries no Shock credential: Shock is never used anonymously")
	}
	boundHost := ""
	if taskStorageCredential(hints) != "" {
		boundHost = taskStorageCredentialHost(hints)
	}

	type artifact struct {
		spec artifactSpec
		ds   *model.DatasetRequirement // nil: the image
		src  artifactSource
	}
	var items []artifact
	if hints.Image != nil {
		items = append(items, artifact{spec: imageArtifact(hints.Image)})
	}
	for _, ds := range hints.FetchDatasets() {
		items = append(items, artifact{spec: datasetArtifact(ds), ds: &ds})
	}
	slices.SortFunc(items, func(a, b artifact) int { return strings.Compare(a.spec.SHA256, b.spec.SHA256) })
	fail := func(spec artifactSpec, err error) error {
		return newRedactedError(fmt.Errorf("%s shock://%s/node/%s: %w", spec.Label, spec.Host, spec.NodeID, err), mask)
	}

	// Every artifact bound to its host, the storage credential's first.
	var total int64
	for i := range items {
		it := &items[i]
		host := it.spec.Host
		if boundHost != "" {
			if !w.shock.SameHost(host, boundHost) {
				return nil, fail(it.spec, fmt.Errorf("Shock host %q is not the Shock host %q the task's storage credential is bound to", host, boundHost))
			}
			host = boundHost
		}
		it.src = w.shock.WithTokenForHost(cred, host)
		total += it.spec.SizeBytes
	}

	// Phase 1 (more than one artifact; one alone is decided by its use as
	// before): every node read and checked (fail fast), and room for all of
	// them, cached or not: the task holds every artifact at once.
	if len(items) > 1 {
		for _, it := range items {
			err := artifactStep(ctx, it.spec, func(stepCtx context.Context) error {
				_, err := w.artifacts.authorise(stepCtx, it.spec, it.src)
				return err
			})
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, fail(it.spec, err)
			}
		}
		if limit := w.artifacts.maxBytes; limit > 0 && total > limit {
			return nil, fmt.Errorf("container image and fetch datasets: the task's artifacts need %d bytes together in the artifact cache, more than its limit of %d bytes (--artifact-cache-size); nothing was fetched", total, limit)
		}
	}

	// Phase 2: each used; every use taken is released on an error.
	set := &artifactSet{}
	defer func() {
		if retErr != nil {
			set.release()
		}
	}()
	for _, it := range items {
		var use *artifactUse
		err := artifactStep(ctx, it.spec, func(stepCtx context.Context) error {
			var err error
			use, err = w.artifacts.use(stepCtx, it.spec, it.src)
			return err
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fail(it.spec, err)
		}
		if it.ds == nil {
			set.image = use
			continue
		}
		set.datasets = append(set.datasets, datasetUse{ds: *it.ds, use: use})
		if err := w.artifacts.checkSquashFS(use.sha); err != nil {
			return nil, fail(it.spec, fmt.Errorf("cached sha256 %s: %w; the task is not run", use.sha, err))
		}
	}
	for _, d := range set.datasets {
		w.logger.Info("fetch dataset ready", "task_id", task.ID, "dataset", d.ds.ID, "sha256", d.ds.SHA256, "path", d.ds.Path)
	}
	return set, nil
}

// artifactStep runs fn for one artifact with its own context, limited to
// artifactImageStepTimeout (lock waits, node read, download).
func artifactStep(ctx context.Context, spec artifactSpec, fn func(context.Context) error) error {
	stepCtx, cancel := context.WithTimeout(ctx, artifactImageStepTimeout)
	defer cancel()
	err := fn(stepCtx)
	if err != nil && ctx.Err() == nil && stepCtx.Err() != nil {
		err = fmt.Errorf("the %s step did not finish within %s", spec.Label, artifactImageStepTimeout)
	}
	return err
}

// artifactImageStepTimeout bounds one artifact's step of a task (lock waits,
// node read, download); a variable so tests can shrink it.
var artifactImageStepTimeout = 2 * time.Hour
