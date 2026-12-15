package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/me/gowe/internal/execution"
	"github.com/me/gowe/internal/iwdr"
	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// outputStager stages one task's File/Directory outputs, keeping each
// object's layout below the task output directory (outDir) at the
// destination, and detecting distinct sources that claim the same
// destination path.
type outputStager struct {
	w      *Worker
	ctx    context.Context
	task   *model.Task
	stager execution.Stager
	outDir string // absolute CWL output directory of the task

	staged   map[string]string // source path -> staged location
	dests    map[string]string // destination RelPath -> source path
	collided []string
	refused  []string // outputs a shock:// destination cannot take (outside the task's own directories)
	failed   int      // File/Directory objects left local because their stage-out failed
	firstErr error    // the first stage-out error behind failed

	// shockDest: the outputs go to a shock:// output destination.
	shockDest bool

	// scope: the task's own directories and the inputs of the job the tool
	// ran with. Under any other destination an output must resolve inside
	// it (outsideScope). Nil: only the task's own directories count.
	scope *iwdr.TaskScope

	// roots: the real paths of the task's own directories (taskRoots),
	// computed on first use under a shock:// destination.
	roots     []string
	rootsDone bool

	// uploaded: the locations this attempt uploaded to Shock (deleted when
	// the attempt does not end in SUCCESS, Worker.deleteShockUploads).
	uploaded []string
}

func (w *Worker) newOutputStager(ctx context.Context, task *model.Task, stager execution.Stager, taskDir string) *outputStager {
	outDir := filepath.Clean(taskDir)
	if abs, err := filepath.Abs(outDir); err == nil {
		outDir = abs
	}
	return &outputStager{
		w: w, ctx: ctx, task: task, stager: stager, outDir: outDir,
		staged:    make(map[string]string),
		dests:     make(map[string]string),
		shockDest: hasShockDestination(task),
	}
}

// fail records a stage-out failure.
func (s *outputStager) fail(err error) {
	s.failed++
	if s.firstErr == nil {
		s.firstErr = err
	}
}

// redact returns err's text with the task's credentials (token and storage
// credential) masked, for a log line (a Shock error reply may echo what it
// received).
func (s *outputStager) redact(err error) string {
	return redactSecrets(err.Error(), taskCredentialMask(s.task.RuntimeHints))
}

// taskRoots returns the real paths of the task's own directories that
// exist: the task dir (outDir) and its "_tmp", "_staging" and "_output"
// siblings.
func (s *outputStager) taskRoots() []string {
	if !s.rootsDone {
		s.rootsDone = true
		for _, d := range []string{s.outDir, s.outDir + "_tmp", taskStagingDir(s.outDir), s.outDir + "_output"} {
			if real, err := filepath.EvalSymlinks(d); err == nil {
				s.roots = append(s.roots, real)
			}
		}
	}
	return s.roots
}

// inTaskDirs reports whether the real path of p (symbolic links resolved)
// is one of the task's own directories or lies inside one: those of the
// scope fixed before the tool ran when there is one.
func (s *outputStager) inTaskDirs(p string) bool {
	if s.scope != nil {
		return s.scope.InTaskDirs(p)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return false
	}
	for _, root := range s.taskRoots() {
		if rel, err := filepath.Rel(root, real); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true
		}
	}
	return false
}

// refuseOutside records an output (destination rel) a shock:// destination
// does not take: its real path is outside the task's own directories.
func (s *outputStager) refuseOutside(kind, rel string) {
	s.refused = append(s.refused, fmt.Sprintf("stage-out: %s output %s resolves outside the task's own directories; a shock:// output_destination takes only what the task produced or staged in", kind, rel))
}

// outsideScope reports whether p resolves (symbolic links followed) outside
// the task's own directories and is not an input of the job, or exists but
// does not resolve (iwdr.Unresolved: a dangling link). A missing path is not
// reported: its stage-out fails on its own.
func (s *outputStager) outsideScope(p string) bool {
	if s.scope != nil {
		return s.scope.Outside(p)
	}
	if _, err := filepath.EvalSymlinks(p); err != nil {
		return iwdr.Unresolved(p)
	}
	return !s.inTaskDirs(p)
}

// special reports whether p (symbolic links followed) is neither a regular
// file nor a directory: a FIFO, socket or device is never staged out.
func special(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.Mode().IsRegular() && !fi.IsDir()
}

// refuseOutsideScope records an output (destination rel) that is staged
// out nowhere: it resolves outside the task's own directories and is not an
// input of the job (outsideScope).
func (s *outputStager) refuseOutsideScope(kind, rel string) {
	s.refused = append(s.refused, fmt.Sprintf("stage-out: %s output %s resolves outside the task's own directories and is not an input of the task", kind, rel))
}

// refuseFile records a File output (destination rel, source src) that is
// not staged out, and reports whether it did: under a shock:// destination
// refuseShockFile, under any other one a File outside the scope.
func (s *outputStager) refuseFile(src, rel string) bool {
	if s.shockDest {
		return s.refuseShockFile(src, rel)
	}
	if s.outsideScope(src) {
		s.refuseOutsideScope("File", rel)
		return true
	}
	if special(src) {
		s.refused = append(s.refused, fmt.Sprintf("stage-out: File output %s is not a regular file", rel))
		return true
	}
	return false
}

// linkOutsideScope returns the first entry below dir (symbolic links not
// followed during the walk) that a Directory copied as a tree (no listing)
// must not hold, with the reason, or "" when there is none: a symbolic link
// that resolves outside the scope or does not resolve (the copy would take
// its target), or a FIFO, socket or device.
func (s *outputStager) linkOutsideScope(dir string) (found, why string, err error) {
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		t := d.Type()
		switch {
		case t&os.ModeSymlink != 0 && s.outsideScope(p):
			found, why = p, "is a symbolic link that resolves outside the task's own directories and is not an input of the task, or does not resolve"
		case t&os.ModeSymlink != 0 && special(p), t&os.ModeSymlink == 0 && !t.IsDir() && !t.IsRegular():
			found, why = p, "is not a regular file or directory"
		default:
			return nil
		}
		return filepath.SkipAll
	})
	return found, why, err
}

// refuseDirectory records a Directory output (local path p, destination
// rel) that is not staged out, and reports whether it did, under a
// destination other than shock://: a Directory outside the scope, or one
// copied as a tree (no listing, inside the output directory) holding a
// symbolic link outside the scope.
func (s *outputStager) refuseDirectory(p, rel string, hasListing bool) bool {
	if s.outsideScope(p) {
		s.refuseOutsideScope("Directory", rel)
		return true
	}
	if hasListing || !s.insideOutDir(p) {
		return false
	}
	entry, why, err := s.linkOutsideScope(p)
	switch {
	case err != nil:
		s.refused = append(s.refused, fmt.Sprintf("stage-out: Directory output %s: %v", rel, err))
		return true
	case entry != "":
		s.refused = append(s.refused, fmt.Sprintf("stage-out: Directory output %s: %s %s", rel, entry, why))
		return true
	}
	return false
}

// precheck runs over all outputs before the first stage-out and records
// every refusal: precheckShock under a shock:// destination, else
// precheckScope.
func (s *outputStager) precheck(v any) {
	if s.shockDest {
		s.precheckShock(v, "")
		return
	}
	s.precheckScope(v, "")
}

// precheckScope records every File (Directory listings and secondaryFiles
// included) and Directory output that a destination other than shock://
// does not take (refuseFile, refuseDirectory).
func (s *outputStager) precheckScope(v any, destSubPath string) {
	switch val := v.(type) {
	case map[string]any:
		switch class, _ := val["class"].(string); class {
		case "File":
			if p, ok := val["path"].(string); ok && p != "" {
				src := filepath.Clean(p)
				basename, _ := val["basename"].(string)
				rel := s.relPath(src, destSubPath, basename)
				// The cleaned path is the one staged out; the path as
				// named (a link before "..") must not leave the scope
				// either.
				if !s.refuseFile(src, rel) && p != src {
					s.refuseFile(p, rel)
				}
			}
			if secFiles, ok := val["secondaryFiles"].([]any); ok {
				for _, sf := range secFiles {
					s.precheckScope(sf, destSubPath)
				}
			}
			return
		case "Directory":
			basename, _ := val["basename"].(string)
			childSubPath := destSubPath
			if basename != "" {
				childSubPath = path.Join(destSubPath, basename)
			}
			hasListing := false
			switch listing := val["listing"].(type) {
			case []any:
				hasListing = true
				s.precheckScope(listing, childSubPath)
			case []map[string]any:
				hasListing = true
				s.precheckScope(listing, childSubPath)
			}
			if p, _ := val["path"].(string); p != "" {
				p = filepath.Clean(p)
				s.refuseDirectory(p, s.relPath(p, destSubPath, basename), hasListing)
			}
			return
		}
		for _, item := range val {
			s.precheckScope(item, destSubPath)
		}
	case []any:
		for _, item := range val {
			s.precheckScope(item, destSubPath)
		}
	case []map[string]any:
		for _, item := range val {
			s.precheckScope(item, destSubPath)
		}
	}
}

// refuseShockFile records a File output (destination rel, source src) a
// shock:// destination does not take, and reports whether it did: a File
// whose path does not exist, or whose real path is outside the task's own
// directories (refuseOutside).
func (s *outputStager) refuseShockFile(src, rel string) bool {
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		s.refused = append(s.refused, fmt.Sprintf("stage-out: File output %s: output file does not exist", rel))
		return true
	}
	if !s.inTaskDirs(src) {
		s.refuseOutside("File", rel)
		return true
	}
	return false
}

// precheckShock runs over all outputs before the first upload under a
// shock:// destination and records every refusal (refused, collided): a File
// (Directory listings and secondaryFiles included) whose real path is
// outside the task's own directories, a Directory without a listing outside
// them, and distinct sources claiming one destination. A Directory without a
// listing inside them gets a deep listing (buildShockListing) and is then
// uploaded like one with a listing.
func (s *outputStager) precheckShock(v any, destSubPath string) {
	switch val := v.(type) {
	case map[string]any:
		switch class, _ := val["class"].(string); class {
		case "File":
			if p, ok := val["path"].(string); ok && p != "" {
				src := filepath.Clean(p)
				basename, _ := val["basename"].(string)
				rel := s.relPath(src, destSubPath, basename)
				switch prev, ok := s.dests[rel]; {
				case s.refuseShockFile(src, rel):
					// recorded
				case ok && prev != src:
					s.collided = append(s.collided, fmt.Sprintf("stage-out: destination %s claimed by both %s and %s", rel, prev, src))
				default:
					s.dests[rel] = src
				}
			}
			if secFiles, ok := val["secondaryFiles"].([]any); ok {
				for _, sf := range secFiles {
					s.precheckShock(sf, destSubPath)
				}
			}
			return
		case "Directory":
			s.precheckShockDirectory(val, destSubPath)
			return
		}
		for _, item := range val {
			s.precheckShock(item, destSubPath)
		}
	case []any:
		for _, item := range val {
			s.precheckShock(item, destSubPath)
		}
	case []map[string]any:
		for _, item := range val {
			s.precheckShock(item, destSubPath)
		}
	}
}

// precheckShockDirectory is precheckShock for a Directory.
func (s *outputStager) precheckShockDirectory(val map[string]any, destSubPath string) {
	basename, _ := val["basename"].(string)
	childSubPath := destSubPath
	if basename != "" {
		childSubPath = path.Join(destSubPath, basename)
	}
	switch listing := val["listing"].(type) {
	case []any:
		s.precheckShock(listing, childSubPath)
		return
	case []map[string]any:
		s.precheckShock(listing, childSubPath)
		return
	}
	p, _ := val["path"].(string)
	if p == "" {
		return
	}
	p = filepath.Clean(p)
	rel := s.relPath(p, destSubPath, basename)
	if !s.inTaskDirs(p) {
		s.refuseOutside("Directory", rel)
		return
	}
	listing, err := s.buildShockListing(p, map[string]bool{})
	if err != nil {
		s.refused = append(s.refused, fmt.Sprintf("stage-out: Directory output %s: %v", rel, err))
		return
	}
	val["listing"] = listing
	s.precheckShock(listing, childSubPath)
}

// buildShockListing returns the deep listing of the directory at dir: its
// regular files and sub-directories (recursively), by name. A symbolic link
// is followed and must resolve inside the task's own directories; a link to
// a directory being listed (a loop) and a dangling link are refused. Other
// entries (sockets, devices, ...) are left out. ancestors holds the real
// paths of the directories being listed.
func (s *outputStager) buildShockListing(dir string, ancestors map[string]bool) ([]any, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	if ancestors[real] {
		return nil, fmt.Errorf("%s: symbolic link loop", dir)
	}
	ancestors[real] = true
	defer delete(ancestors, real)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	listing := make([]any, 0, len(entries))
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		fi, err := os.Stat(p) // follows a link
		if err != nil {
			return nil, err
		}
		if e.Type()&os.ModeSymlink != 0 && !s.inTaskDirs(p) {
			return nil, fmt.Errorf("%s is a symbolic link that resolves outside the task's own directories", p)
		}
		switch {
		case fi.Mode().IsRegular():
			listing = append(listing, map[string]any{
				"class": "File", "basename": e.Name(), "size": fi.Size(),
				"path": p, "location": cwl.BuildLocation(cwl.SchemeFile, p),
			})
		case fi.IsDir():
			sub, err := s.buildShockListing(p, ancestors)
			if err != nil {
				return nil, err
			}
			listing = append(listing, map[string]any{
				"class": "Directory", "basename": e.Name(),
				"path": p, "location": cwl.BuildLocation(cwl.SchemeFile, p), "listing": sub,
			})
		}
	}
	return listing, nil
}

// stageOutputValue stages the outputs in v with a fresh walker rooted at the
// task's directory under the worker's work dir.
func (w *Worker) stageOutputValue(ctx context.Context, v any, task *model.Task, stager execution.Stager, destSubPath string) any {
	return w.newOutputStager(ctx, task, stager, filepath.Join(w.workDir, task.ID)).stage(v, destSubPath)
}

// err reports destination collisions found while staging, and outputs a
// shock:// destination cannot take. Both are properties of the tool's
// outputs: a retry would end the same way.
func (s *outputStager) err() error {
	msgs := append(append([]string(nil), s.collided...), s.refused...)
	if len(msgs) == 0 {
		return nil
	}
	return errors.New(strings.Join(msgs, "\n"))
}

// relPath returns the destination path (slash-separated, below the task root)
// for the object at p: its location relative to the output directory when it
// lies inside it, otherwise destSubPath/basename. The relative path is
// computed lexically (no symlink resolution): outputs may legitimately be
// symlinks inside the output directory.
func (s *outputStager) relPath(p, destSubPath, basename string) string {
	if rel, err := filepath.Rel(s.outDir, p); err == nil && rel != "." && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel)
	}
	if basename == "" {
		basename = filepath.Base(p)
	}
	return path.Join(destSubPath, basename)
}

func (s *outputStager) stage(v any, destSubPath string) any {
	switch val := v.(type) {
	case map[string]any:
		switch class, _ := val["class"].(string); class {
		case "File":
			s.stageFile(val, destSubPath)
			return val
		case "Directory":
			s.stageDirectory(val, destSubPath)
			return val
		}
		for k, item := range val {
			val[k] = s.stage(item, destSubPath)
		}
		return val
	case []any:
		for i, item := range val {
			val[i] = s.stage(item, destSubPath)
		}
		return val
	case []map[string]any:
		result := make([]any, len(val))
		for i, item := range val {
			result[i] = s.stage(item, destSubPath)
		}
		return result
	default:
		return v
	}
}

// markStaged records the staged location on a File/Directory object. If the
// output actually moved (not an in-place file:// URI), the stale local
// path/dirname are dropped so server-side consumers resolve via the staged
// location instead of a path inside a task dir that cleanupTaskDir may delete.
func markStaged(val map[string]any, p, loc string) {
	val["location"] = loc
	if loc != cwl.BuildLocation(cwl.SchemeFile, p) {
		delete(val, "path")
		delete(val, "dirname")
	}
}

func (s *outputStager) stageFile(val map[string]any, destSubPath string) {
	if p, ok := val["path"].(string); ok {
		s.stageFilePath(val, p, destSubPath)
	}
	// Also stage secondary files.
	if secFiles, ok := val["secondaryFiles"].([]any); ok {
		for i, sf := range secFiles {
			secFiles[i] = s.stage(sf, destSubPath)
		}
	}
}

func (s *outputStager) stageFilePath(val map[string]any, p, destSubPath string) {
	w := s.w
	src := filepath.Clean(p)
	basename, _ := val["basename"].(string)
	rel := s.relPath(src, destSubPath, basename)

	if prev, ok := s.dests[rel]; ok && prev != src {
		s.collided = append(s.collided, fmt.Sprintf("stage-out: destination %s claimed by both %s and %s", rel, prev, src))
		return
	}
	if loc, ok := s.staged[src]; ok {
		markStaged(val, p, loc)
		return
	}
	// Under a shock:// destination only what lies in the task's own
	// directories is uploaded, under any other one only what lies there or
	// is an input of the job (precheck finds this before any stage-out).
	if s.refuseFile(src, rel) {
		return
	}

	opts := execution.StageOptions{RelPath: rel}
	if s.task.RuntimeHints != nil && s.task.RuntimeHints.OutputDestination != "" {
		dest := s.task.RuntimeHints.OutputDestination
		if destSubPath != "" {
			dest = strings.TrimRight(dest, "/") + "/" + destSubPath
		}
		opts.Metadata = map[string]string{"destination": dest}
		if s.shockDest {
			addShockUploadMetadata(s.task, opts.Metadata)
		}
		w.logger.Debug("staging file to ws", "file", filepath.Base(p), "dest", dest)
	}
	loc, err := s.stager.StageOut(s.ctx, src, s.task.ID, opts)
	if err != nil {
		w.logger.Warn("stage-out failed", "path", p, "error", s.redact(err))
		s.fail(err)
		return
	}
	w.logger.Debug("staged file", "file", filepath.Base(p), "location", loc)
	if s.shockDest {
		s.uploaded = append(s.uploaded, loc)
	}
	s.dests[rel] = src
	s.staged[src] = loc
	markStaged(val, p, loc)
}

// insideOutDir reports whether the directory at p is part of the task output
// directory: lexically below outDir and, when p itself is a symlink, resolving
// below it as well. An input Directory echoed as an output (outputEval /
// cwl.output.json passthrough of a path on shared storage) or an IWDR symlink
// to one is not: copying it would duplicate arbitrary external data.
func (s *outputStager) insideOutDir(p string) bool {
	rel, err := filepath.Rel(s.outDir, p)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return false
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return false
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return true
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return false
	}
	realOut, err := filepath.EvalSymlinks(s.outDir)
	if err != nil {
		return false
	}
	rel, err = filepath.Rel(realOut, real)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

func (s *outputStager) stageDirectory(val map[string]any, destSubPath string) {
	basename, _ := val["basename"].(string)

	// Recurse into listing, appending this directory's basename to the subpath.
	childSubPath := destSubPath
	if basename != "" {
		childSubPath = path.Join(destSubPath, basename)
	}
	failedBefore := s.failed
	hasListing := false
	switch listing := val["listing"].(type) {
	case []any:
		hasListing = true
		for i, item := range listing {
			listing[i] = s.stage(item, childSubPath)
		}
	case []map[string]any:
		hasListing = true
		converted := make([]any, len(listing))
		for i, item := range listing {
			converted[i] = s.stage(item, childSubPath)
		}
		val["listing"] = converted
	}

	p, ok := val["path"].(string)
	if !ok || p == "" {
		return
	}
	p = filepath.Clean(p)
	if s.shockDest {
		s.stageShockDirectory(val, p, destSubPath, basename, hasListing, failedBefore)
		return
	}
	if s.refuseDirectory(p, s.relPath(p, destSubPath, basename), hasListing) {
		return
	}
	// Only directories produced inside the task output directory are staged
	// as directories. Anything else (passthrough inputs, IWDR symlinks to
	// shared storage) keeps its original location; its listing entries, if
	// any, were staged individually above exactly as before.
	if !s.insideOutDir(p) {
		s.w.logger.Debug("directory outside the task output dir, leaving location untouched", "path", p)
		return
	}
	// A descendant that failed to stage keeps its local path; pointing the
	// directory at an incomplete staged copy would hide that, so leave the
	// directory local too (which also keeps the task dir pinned).
	if s.failed != failedBefore {
		s.w.logger.Warn("directory left local: a listing entry failed to stage", "path", p)
		return
	}
	ds, ok := s.stager.(staging.DirectoryStager)
	if !ok {
		return
	}
	rel := s.relPath(p, destSubPath, basename)
	opts := execution.StageOptions{RelPath: rel, CopyTree: !hasListing}
	if s.task.RuntimeHints != nil && s.task.RuntimeHints.OutputDestination != "" {
		dest := strings.TrimRight(s.task.RuntimeHints.OutputDestination, "/") + "/" + rel
		opts.Metadata = map[string]string{"destination": dest}
	}
	loc, err := ds.StageOutDir(s.ctx, p, s.task.ID, opts)
	switch {
	case err == nil:
		markStaged(val, p, loc)
	case errors.Is(err, staging.ErrDirectoryStagingUnsupported):
		s.w.logger.Debug("directory stage-out unsupported, leaving directory local", "path", p)
	default:
		// Leave the object untouched: the local location keeps the task
		// dir pinned so the data is not deleted. A partially copied tree
		// may remain under the stage-out root; nothing references it.
		s.fail(err)
		s.w.logger.Warn("directory stage-out failed", "path", p, "error", s.redact(err))
	}
}

// stageShockDirectory finishes a Directory output (at local path p) under a
// shock:// destination, after its listing entries were staged. Shock stores
// files only: a Directory with a listing keeps the listing, now holding the
// uploaded locations, and loses its local path and location (an empty
// Directory keeps an empty listing). precheckShock gave a Directory without
// a listing one (or refused it); one still without a listing here (stage
// called without precheckShock) is refused. When a listing entry failed to
// upload the Directory is left as it is (the task fails).
func (s *outputStager) stageShockDirectory(val map[string]any, p, destSubPath, basename string, hasListing bool, failedBefore int) {
	if !hasListing {
		rel := s.relPath(p, destSubPath, basename)
		s.refused = append(s.refused, fmt.Sprintf("stage-out: Directory output %s has no listing; a shock:// output_destination stores files only, so the Directory needs a listing (e.g. outputBinding loadListing: deep_listing) or the tool must return its Files", rel))
		return
	}
	if s.failed != failedBefore {
		return
	}
	delete(val, "path")
	delete(val, "dirname")
	delete(val, "location")
}
