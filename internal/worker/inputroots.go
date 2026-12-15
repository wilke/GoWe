package worker

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/me/gowe/internal/toolexec"
	"github.com/me/gowe/pkg/cwl"
)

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

// checkLocalInputs checks every local path of the File and Directory
// objects in v (records, arrays, listings and secondaryFiles at any depth;
// "path" and a file:// or scheme-less "location") against roots
// (toolexec.CheckInputPath). A relative path is taken below baseDir (the
// tool's directory, as loadContents resolves it), else the worker's
// current directory. No roots: nothing is checked.
func checkLocalInputs(inputID string, v any, roots []string, baseDir string) error {
	if len(roots) == 0 {
		return nil
	}
	switch val := v.(type) {
	case map[string]any:
		if class, _ := val["class"].(string); class == "File" || class == "Directory" {
			for _, key := range []string{"path", "location"} {
				s, _ := val[key].(string)
				if s == "" || strings.HasPrefix(s, "_:") { // literal: written by the worker
					continue
				}
				p := s
				if key == "location" {
					var scheme string
					if scheme, p = cwl.ParseLocationScheme(s); scheme != cwl.SchemeFile && scheme != "" {
						continue
					}
				}
				if p == "" {
					continue
				}
				if !filepath.IsAbs(p) {
					if baseDir != "" {
						p = filepath.Join(baseDir, p)
					} else if abs, err := filepath.Abs(p); err == nil {
						p = abs
					}
				}
				if err := toolexec.CheckInputPath(p, roots); err != nil {
					return fmt.Errorf("input %s: %w", inputID, err)
				}
			}
		}
		for k, nested := range val {
			if err := checkLocalInputs(inputID+"."+k, nested, roots, baseDir); err != nil {
				return err
			}
		}
	case []any:
		for i, item := range val {
			if err := checkLocalInputs(fmt.Sprintf("%s[%d]", inputID, i), item, roots, baseDir); err != nil {
				return err
			}
		}
	}
	return nil
}
