package toolexec

import (
	"fmt"
	"os"
	"path/filepath"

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

// refuse returns the error for a local path p of an output (what names it)
// that is not taken, before anything is read from it: p exists but does not
// resolve (a dangling link), resolves outside the task's directories and the
// job's inputs, or is neither a regular file nor a directory (a FIFO, socket
// or device). nil with Options.TrustPaths.
func (e *Executor) refuse(what, p string) error {
	if e.scope == nil {
		return nil
	}
	if iwdr.Unresolved(p) {
		return fmt.Errorf("%s %q does not resolve to an existing file (a dangling link or a deleted file)", what, p)
	}
	if e.scope.Outside(p) {
		return outsideError(what, p)
	}
	if fi, err := os.Stat(p); err == nil && !fi.Mode().IsRegular() && !fi.IsDir() {
		return fmt.Errorf("%s %q is not a regular file or directory", what, p)
	}
	return nil
}

// checkOutputs refuses a collected output whose File or Directory (with its
// secondaryFiles and listing, at any depth) is refused by checkObject.
// Relative paths are taken in workDir; locations with a scheme other than
// file:// are not local and not checked.
func (e *Executor) checkOutputs(outputs map[string]any, workDir string) error {
	if e.scope == nil {
		return nil
	}
	var walked []string
	for id, v := range outputs {
		if err := e.checkOutputValue(v, workDir, &walked); err != nil {
			return fmt.Errorf("output %s: %w", id, err)
		}
	}
	return nil
}

// checkOutputValue checks every File/Directory object in v; walked holds
// the real paths of the Directory trees checkDirectoryTree has walked, so a
// Directory inside one is not walked again.
func (e *Executor) checkOutputValue(v any, workDir string, walked *[]string) error {
	switch val := v.(type) {
	case map[string]any:
		class, _ := val["class"].(string)
		if class != "File" && class != "Directory" {
			for _, item := range val {
				if err := e.checkOutputValue(item, workDir, walked); err != nil {
					return err
				}
			}
			return nil
		}
		p, err := e.checkObject(val, workDir)
		if err != nil {
			return err
		}
		if class == "Directory" && p != "" {
			if err := e.checkDirectoryTree(p, walked); err != nil {
				return err
			}
		}
		for _, key := range []string{"secondaryFiles", "listing"} {
			if err := e.checkOutputValue(val[key], workDir, walked); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range val {
			if err := e.checkOutputValue(item, workDir, walked); err != nil {
				return err
			}
		}
	case []map[string]any:
		for _, item := range val {
			if err := e.checkOutputValue(item, workDir, walked); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkObject checks a File/Directory output object before anything is
// read from it and returns its local path ("" when it names none). Its path
// and every local form of its location (localObjectPaths) must pass refuse.
// With a path, the path is the file taken: a location that names another
// file (an input's original location after IWDR staging, or a form that
// decodes differently) is rewritten from the path, as collection derives
// location from path elsewhere; without one, the forms of the location
// that exist must name the same file. No-op with Options.TrustPaths.
func (e *Executor) checkObject(obj map[string]any, workDir string) (string, error) {
	if e.scope == nil {
		return "", nil
	}
	class, _ := obj["class"].(string)
	p, locs, err := localObjectPaths(obj, workDir)
	if err != nil {
		return "", fmt.Errorf("%s: %w", class, err)
	}
	if p != "" {
		if err := e.refuse(class, p); err != nil {
			return "", err
		}
		if len(locs) > 0 && !sameFiles(p, locs) {
			obj["location"] = "file://" + p
			if _, locs, _ = localObjectPaths(obj, workDir); !sameFiles(p, locs) {
				return "", fmt.Errorf("%s %q: its location does not name the same file", class, p)
			}
		}
		return p, nil
	}
	if len(locs) == 0 {
		return "", nil
	}
	for _, l := range locs {
		if err := e.refuse(class, l); err != nil {
			return "", err
		}
	}
	if !sameFiles(locs[0], locs[1:]) {
		return "", fmt.Errorf("%s location %q names more than one file", class, obj["location"])
	}
	return locs[0], nil
}

// sameFiles reports whether every path of others that exists is the same
// file as p (and p then exists too).
func sameFiles(p string, others []string) bool {
	fi, err := os.Stat(p)
	for _, o := range others {
		if o == p {
			continue
		}
		ofi, oerr := os.Stat(o)
		if oerr != nil {
			if _, lerr := os.Lstat(o); lerr != nil {
				continue // missing: nothing is read through it
			}
			return false
		}
		if err != nil || !os.SameFile(fi, ofi) {
			return false
		}
	}
	return true
}

// checkDirectoryTree refuses a Directory output inside the task's own
// directories that holds, at any depth, an entry refuse refuses (a symbolic
// link resolving outside them and the job's inputs or not resolving, a
// FIFO, socket or device): its listing may be partial or absent, and later
// readers (stage-out, downstream steps) see the whole tree. A Directory
// elsewhere (an input passed through) is not walked, nor one inside a tree
// already walked (walked, extended here).
func (e *Executor) checkDirectoryTree(dir string, walked *[]string) error {
	if !e.scope.InTaskDirs(dir) {
		return nil
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("Directory %q: %w", dir, err)
	}
	for _, w := range *walked {
		if rel, err := filepath.Rel(w, root); err == nil && filepath.IsLocal(rel) {
			return nil
		}
	}
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("Directory %q: %w", dir, err)
		}
		if t := d.Type(); t&os.ModeSymlink != 0 || (!t.IsDir() && !t.IsRegular()) {
			return e.refuse("Directory entry", p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	*walked = append(*walked, root)
	return nil
}

// localObjectPaths returns the local path of a File/Directory object (its
// path, "" when it has none) and every local form of its file:// or
// scheme-less location (iwdr.LocationPaths: percent-decoded as readers
// decode it, and as written); relative ones are joined to workDir without
// lexical cleaning (a link before ".." is followed first, as when the file
// is opened). A file:// location naming another host is an error.
func localObjectPaths(obj map[string]any, workDir string) (string, []string, error) {
	join := func(p string) string {
		if p != "" && !filepath.IsAbs(p) {
			return workDir + string(filepath.Separator) + p
		}
		return p
	}
	loc, _ := obj["location"].(string)
	locs, err := iwdr.LocationPaths(loc)
	if err != nil {
		return "", nil, err
	}
	for i := range locs {
		locs[i] = join(locs[i])
	}
	p, _ := obj["path"].(string)
	return join(p), locs, nil
}
