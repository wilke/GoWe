package toolexec

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/me/gowe/internal/iwdr"
)

// outside reports whether p resolves outside the task's directories and the
// job's inputs (iwdr.TaskScope.Outside). Always false with Options.TrustPaths.
func (e *Executor) outside(p string) bool {
	return e.scope != nil && e.scope.Outside(p)
}

// outsideError is the error for a path refused by outside; what names it.
func outsideError(what, p string) error {
	return fmt.Errorf("%s %q resolves outside the task's directories and is not an input of the task", what, p)
}

// openStdin opens the tool's stdin file name: a relative name is taken in
// workDir. Unless paths are trusted, it must resolve inside the task's
// directories or to an input of the job.
func (e *Executor) openStdin(workDir, name string) (*os.File, error) {
	p := name
	if !filepath.IsAbs(p) {
		p = filepath.Join(workDir, p)
	}
	if e.outside(p) {
		return nil, outsideError("stdin", name)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, fmt.Errorf("open stdin: %w", err)
	}
	return f, nil
}

// createCapture creates (truncates) the stdout or stderr capture file name
// inside workDir (iwdr.LocalDest: a local relative name, no symlink on the
// way or at the end).
func createCapture(workDir, name, what string) (*os.File, error) {
	p, err := iwdr.LocalDest(workDir, name, what)
	if err != nil {
		return nil, err
	}
	f, err := os.Create(p)
	if err != nil {
		return nil, fmt.Errorf("create %s file: %w", what, err)
	}
	return f, nil
}

// checkOutputs refuses a collected output whose File or Directory (with its
// secondaryFiles and listing, at any depth) resolves outside the task's
// directories and the job's inputs. Relative paths are taken in workDir;
// locations with a scheme other than file:// are not local and not checked.
func (e *Executor) checkOutputs(outputs map[string]any, workDir string) error {
	if e.scope == nil {
		return nil
	}
	for id, v := range outputs {
		if err := e.checkOutputValue(v, workDir); err != nil {
			return fmt.Errorf("output %s: %w", id, err)
		}
	}
	return nil
}

func (e *Executor) checkOutputValue(v any, workDir string) error {
	switch val := v.(type) {
	case map[string]any:
		class, _ := val["class"].(string)
		if class != "File" && class != "Directory" {
			for _, item := range val {
				if err := e.checkOutputValue(item, workDir); err != nil {
					return err
				}
			}
			return nil
		}
		p := localObjectPath(val, workDir)
		if p != "" && e.outside(p) {
			return outsideError(class, p)
		}
		if class == "Directory" && p != "" {
			if err := e.checkDirectoryTree(p); err != nil {
				return err
			}
		}
		for _, key := range []string{"secondaryFiles", "listing"} {
			if err := e.checkOutputValue(val[key], workDir); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range val {
			if err := e.checkOutputValue(item, workDir); err != nil {
				return err
			}
		}
	case []map[string]any:
		for _, item := range val {
			if err := e.checkOutputValue(item, workDir); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkDirectoryTree refuses a Directory output inside the task's own
// directories that holds, at any depth, a symbolic link resolving outside
// them and the job's inputs: its listing may be partial or absent, and
// later readers (stage-out, downstream steps) see the whole tree. A
// Directory elsewhere (an input passed through) is not walked.
func (e *Executor) checkDirectoryTree(dir string) error {
	if !e.scope.InTaskDirs(dir) {
		return nil
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("Directory %q: %w", dir, err)
	}
	return filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("Directory %q: %w", dir, err)
		}
		if d.Type()&os.ModeSymlink != 0 && e.outside(p) {
			return outsideError("Directory entry", p)
		}
		return nil
	})
}

// localObjectPath returns the local path of a File/Directory object: its
// path, else its file:// or scheme-less location; relative paths are joined
// to workDir without lexical cleaning (a link before ".." is followed
// first, as when the file is opened). "" when it has none.
func localObjectPath(obj map[string]any, workDir string) string {
	p, _ := obj["path"].(string)
	if p == "" {
		loc, _ := obj["location"].(string)
		switch {
		case strings.HasPrefix(loc, "file://"):
			p = strings.TrimPrefix(loc, "file://")
		case !strings.Contains(loc, "://"):
			p = loc
		}
	}
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) {
		p = workDir + string(filepath.Separator) + p
	}
	return p
}
