package worker

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/cwl"
)

// taskWritableDirs returns the directories a task on this worker can write
// (toolexec.NewInputRoots form), with or without --input-root: the work
// directory, the file:// stage-out directory, the shared stage-out
// directory, --pre-stage-dir, every --dataset path and every --extra-bind
// path. No local container image may lie in one
// (toolexec.ResolveLocalImage).
func taskWritableDirs(cfg Config, extraBinds []toolexec.ExtraBind, datasets map[string]string) []string {
	dirs := []string{cfg.WorkDir, cfg.PreStageDir}
	if scheme, p := cwl.ParseLocationScheme(cfg.StageOut); scheme == cwl.SchemeFile && filepath.IsAbs(p) {
		dirs = append(dirs, p)
	}
	if cfg.Stager.Shared.Enabled {
		dirs = append(dirs, cfg.Stager.Shared.StageOutDir)
	}
	for _, eb := range extraBinds {
		dirs = append(dirs, eb.HostPath)
	}
	for _, p := range datasets {
		dirs = append(dirs, p)
	}
	return toolexec.NewInputRoots(dirs...)
}

// workerInputRoots returns the worker's allow-list for local inputs
// (toolexec.NewInputRoots), or nil when no --input-root is given (no
// allow-list; one WARN). With one, the roots are the --input-root dirs
// (each must be an existing directory), the work directory (task dirs and
// their staging dirs), the file:// stage-out directory, the shared
// stage-out directory, --pre-stage-dir, every --dataset path and every
// --extra-bind path (extraBinds and datasets as hostres.ResolveBinds
// returned them). --image-dir is not one.
func workerInputRoots(cfg Config, extraBinds []toolexec.ExtraBind, datasets map[string]string, logger *slog.Logger) ([]string, error) {
	if len(cfg.InputRoots) == 0 {
		logger.Warn("local job inputs are not confined: no --input-root given, so a job may name any local path the worker can read")
		return nil, nil
	}
	dirs := []string{cfg.WorkDir}
	for _, r := range cfg.InputRoots {
		fi, err := os.Stat(r)
		if err != nil {
			return nil, fmt.Errorf("--input-root %s: %w", r, err)
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("--input-root %s: not a directory", r)
		}
		dirs = append(dirs, r)
	}
	if scheme, p := cwl.ParseLocationScheme(cfg.StageOut); scheme == cwl.SchemeFile && filepath.IsAbs(p) {
		dirs = append(dirs, p)
	}
	if cfg.Stager.Shared.Enabled {
		dirs = append(dirs, cfg.Stager.Shared.StageOutDir)
	}
	for _, eb := range extraBinds {
		dirs = append(dirs, eb.HostPath)
	}
	for _, p := range datasets {
		dirs = append(dirs, p)
	}
	roots := toolexec.NewInputRoots(dirs...)
	logger.Info("local job inputs confined to input roots", "roots", roots)
	return roots, nil
}

// imageDirScanMax bounds the entries of --image-dir read by
// warnImageDirPlacement.
const imageDirScanMax = 10000

// warnImageDirPlacement logs, at start-up, one WARN when --image-dir itself
// lies in a task-writable directory or the artifact cache, and one WARN
// listing (up to 10 names and a count) the top-level *.sif entries of
// --image-dir whose real path does: every task naming them will be refused
// (toolexec.ResolveLocalImage). Nothing when all is fine; errors ignored.
func warnImageDirPlacement(logger *slog.Logger, imageDir string, roots, writable []string, ids toolexec.RootIDs) {
	if inCache, inWritable := toolexec.DirPlacement(imageDir, roots, writable, ids); inCache || inWritable {
		where := "a directory tasks on this worker can write (--workdir, a file:// --stage-out, --shared-stage-out-dir, --extra-bind, --dataset or --pre-stage-dir)"
		if inCache {
			where = "the artifact cache (--artifact-cache-dir)"
		}
		logger.Warn("--image-dir lies in "+where+": every local image there will be refused", "image_dir", imageDir, "writable_dirs", writable)
		return
	}
	d, err := os.Open(imageDir)
	if err != nil {
		return
	}
	names, _ := d.Readdirnames(imageDirScanMax)
	_ = d.Close()
	var refused []string
	for _, n := range names {
		if !strings.HasSuffix(n, ".sif") {
			continue
		}
		_, err := toolexec.ResolveLocalImage(filepath.Join(imageDir, n), n, imageDir, roots, writable, ids)
		if errors.Is(err, toolexec.ErrImageInCache) || errors.Is(err, toolexec.ErrImageInWritableDir) {
			refused = append(refused, n)
		}
	}
	if len(refused) == 0 {
		return
	}
	sort.Strings(refused)
	count := len(refused)
	logger.Warn("images in --image-dir resolve into a directory tasks can write or the artifact cache: tasks naming them will be refused",
		"image_dir", imageDir, "count", count, "images", refused[:min(10, count)])
}
