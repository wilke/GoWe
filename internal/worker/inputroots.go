package worker

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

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
