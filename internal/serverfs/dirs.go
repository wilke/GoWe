package serverfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// The server writes a submission's files below three parents in $TMPDIR,
// each private to the server account (EnsurePrivateDir): file literals
// (per submission), ExpressionTool outputs (per top-level submission) and
// pre-staged Workspace inputs (per submission). They are removed with the
// top-level submission (RemoveSubmissionDirs).

// LiteralParent holds one directory per submission for the file literals
// the server materializes (submission inputs, step input defaults, the
// literals of tools run by a server host executor).
func LiteralParent() string {
	return filepath.Join(os.TempDir(), "gowe-literals")
}

// LiteralRoot is the literal directory of submissionID.
func LiteralRoot(submissionID string) string {
	return filepath.Join(LiteralParent(), submissionID)
}

// LiteralDir returns the literal directory of submissionID, created private
// to the server account.
func LiteralDir(submissionID string) (string, error) {
	if err := EnsurePrivateDir(LiteralParent()); err != nil {
		return "", err
	}
	root := LiteralRoot(submissionID)
	if err := EnsurePrivateDir(root); err != nil {
		return "", err
	}
	return root, nil
}

// ExprOutputParent holds one directory per top-level submission for the
// files ExpressionTool outputs materialize (file literals).
func ExprOutputParent() string {
	return filepath.Join(os.TempDir(), "gowe-exprtool")
}

// ExprOutputRoot is the ExpressionTool output directory of the submission
// tree whose top-level submission is topSubmissionID.
func ExprOutputRoot(topSubmissionID string) string {
	return filepath.Join(ExprOutputParent(), topSubmissionID)
}

// WSStageParent holds one directory per submission for its pre-staged
// ws:// inputs.
func WSStageParent() string {
	return filepath.Join(os.TempDir(), "gowe-ws-stage")
}

// WSStageDir is the directory a submission's ws:// inputs are staged into.
func WSStageDir(submissionID string) string {
	return filepath.Join(WSStageParent(), submissionID)
}

// StagingParents returns the directories below which the server writes a
// submission's files.
func StagingParents() []string {
	return []string{LiteralParent(), ExprOutputParent(), WSStageParent()}
}

// RemoveSubmissionDirs removes the directories the server wrote for the
// given submissions (file literals, ExpressionTool outputs, pre-staged
// Workspace inputs), each only below a parent that is the server's own
// private directory. Called when a top-level submission is deleted, with
// the ids of the whole tree: until then outputs and retries may still read
// them. Returns the first error; the others are still attempted.
func RemoveSubmissionDirs(ids ...string) error {
	var first error
	for _, parent := range StagingParents() {
		if _, err := os.Lstat(parent); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := CheckPrivateDir(parent); err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		for _, id := range ids {
			if id == "" || id != filepath.Base(id) || strings.HasPrefix(id, ".") {
				continue
			}
			if err := os.RemoveAll(filepath.Join(parent, id)); err != nil && first == nil {
				first = fmt.Errorf("remove submission directory: %w", err)
			}
		}
	}
	return first
}

// EnsurePrivateDir creates path (mode 0700) if missing and verifies it with
// CheckPrivateDir.
func EnsurePrivateDir(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create %s: %w", path, err)
	}
	return CheckPrivateDir(path)
}

// CheckPrivateDir verifies that path is a directory (not a symlink) owned by
// the server's account, and restricts it to that account (0700). A shared
// temporary directory lets anyone create a name first; such a directory is
// never used.
func CheckPrivateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s is not owned by the server account", path)
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(path, 0o700); err != nil {
			return fmt.Errorf("restrict %s: %w", path, err)
		}
	}
	return nil
}
