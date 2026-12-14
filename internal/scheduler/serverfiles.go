package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/me/gowe/internal/cwltool"
	"github.com/me/gowe/internal/fileliteral"
	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/pkg/model"
)

// maxSubmissionDepth bounds the walk from a child submission to its
// ancestors in submissionLineage.
const maxSubmissionDepth = 64

// SetServerFileRoots sets the directories below which the scheduler reads,
// lists or uploads local files named by the data of a submitter who may not
// use a server host executor (loadContents, directory listings,
// secondaryFiles, ExpressionTool output metadata, Workspace post-staging):
// directories whose files the server itself wrote or already serves (the
// upload directory, the download directories). Must be called before Start.
func (l *Loop) SetServerFileRoots(roots []string) {
	l.serverFileRoots = append([]string(nil), roots...)
}

// SetReferenceDirs sets the reference directories (--reference-dirs): read
// only data the operator makes visible to every submitter's server-side
// file access, as further roots of every confined policy. They are never
// written, served for download or delivered as outputs. Must be called
// before Start.
func (l *Loop) SetReferenceDirs(dirs []string) {
	l.referenceDirs = append([]string(nil), dirs...)
}

// StagingParents returns the directories below which the scheduler writes
// a submission's files (file literals, ExpressionTool outputs, Workspace
// stage directories): a reference directory must not overlap them.
func StagingParents() []string {
	return []string{literalParent(), exprOutputParent(), wsStageParent()}
}

// serverFilePolicy decides which local files the scheduler reads on behalf
// of sub. This is the one place the server chooses between the two modes of
// package serverfs:
//
//   - Unrestricted for a submitter who may use the local executor
//     (HostExecutorAllowed; also when no host executor policy is set): such
//     a submitter already runs tools as the server account.
//   - Otherwise Confined to the roots of SetServerFileRoots and
//     SetReferenceDirs, the
//     ExpressionTool output directory of sub's submission tree and, with
//     server-side workspace staging, the stage directories of sub and of
//     its ancestors (a child submission's inputs point into its parent's).
//     The server-owned parents of the last two are verified first.
func (l *Loop) serverFilePolicy(ctx context.Context, sub *model.Submission) *serverfs.Policy {
	if sub == nil {
		return serverfs.Confined(l.serverFileRoots...).WithRoots(l.referenceDirs...)
	}
	if l.HostExecutorAllowed(sub.SubmittedBy, model.ExecutorTypeLocal) {
		return serverfs.Unrestricted()
	}
	p := serverfs.Confined(l.serverFileRoots...).WithRoots(l.referenceDirs...)
	lineage := l.submissionLineage(ctx, sub)
	if checkPrivateDir(exprOutputParent()) == nil {
		p = p.WithRoots(exprOutputRoot(lineage[len(lineage)-1]))
	}
	if l.wsStager != nil && checkPrivateDir(wsStageParent()) == nil {
		for _, id := range lineage {
			p = p.WithRoots(wsStageDir(id))
		}
	}
	if checkPrivateDir(literalParent()) == nil {
		for _, id := range lineage {
			p = p.WithRoots(literalRoot(id))
		}
	}
	return p
}

// literalParent holds one directory per submission for the file literals
// the server materializes (submission inputs, step input defaults).
func literalParent() string {
	return filepath.Join(os.TempDir(), "gowe-literals")
}

func literalRoot(submissionID string) string {
	return filepath.Join(literalParent(), submissionID)
}

// literalDir returns the literal directory of submissionID, created private
// to the server account.
func literalDir(submissionID string) (string, error) {
	if err := ensurePrivateDir(literalParent()); err != nil {
		return "", err
	}
	root := literalRoot(submissionID)
	if err := ensurePrivateDir(root); err != nil {
		return "", err
	}
	return root, nil
}

// MaterializeInputLiterals writes the file literals (File objects with
// contents and no path or location) of a new submission's inputs into the
// submission's own literal directory, private to the server account and a
// root of its server file policy, each in a fresh subdirectory.
func MaterializeInputLiterals(submissionID string, inputs map[string]any) error {
	if !hasFileLiteral(inputs) {
		return nil
	}
	dir, err := literalDir(submissionID)
	if err != nil {
		return fmt.Errorf("literal directory: %w", err)
	}
	for k, v := range inputs {
		materialized, err := fileliteral.MaterializeRecursiveIn(v, dir)
		if err != nil {
			return fmt.Errorf("input %s: %w", k, err)
		}
		inputs[k] = materialized
	}
	return nil
}

// hasFileLiteral reports whether v holds a File with contents and neither
// path nor location.
func hasFileLiteral(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		if class, _ := x["class"].(string); class == "File" {
			_, c := x["contents"].(string)
			_, p := x["path"]
			_, l := x["location"]
			if c && !p && !l {
				return true
			}
		}
		for _, item := range x {
			if hasFileLiteral(item) {
				return true
			}
		}
	case []any:
		for _, item := range x {
			if hasFileLiteral(item) {
				return true
			}
		}
	}
	return false
}

// submissionLineage returns the ids of sub and of the submissions above it
// (parent task → its submission), nearest first, the top-level one last. A
// lookup failure ends the walk.
func (l *Loop) submissionLineage(ctx context.Context, sub *model.Submission) []string {
	ids := []string{sub.ID}
	for cur := sub; cur.ParentTaskID != "" && len(ids) < maxSubmissionDepth; {
		t, err := l.store.GetTask(ctx, cur.ParentTaskID)
		if err != nil || t == nil {
			break
		}
		parent, err := l.store.GetSubmission(ctx, t.SubmissionID)
		if err != nil || parent == nil {
			break
		}
		ids = append(ids, parent.ID)
		cur = parent
	}
	return ids
}

// exprOutputParent holds one directory per top-level submission for the
// files ExpressionTool outputs materialize (file literals).
func exprOutputParent() string {
	return filepath.Join(os.TempDir(), "gowe-exprtool")
}

func exprOutputRoot(topSubmissionID string) string {
	return filepath.Join(exprOutputParent(), topSubmissionID)
}

// exprOutputDir creates a fresh directory for the materialized outputs of
// one ExpressionTool evaluation of sub, below its submission tree's root.
func (l *Loop) exprOutputDir(ctx context.Context, sub *model.Submission, pattern string) (string, error) {
	if err := ensurePrivateDir(exprOutputParent()); err != nil {
		return "", err
	}
	lineage := l.submissionLineage(ctx, sub)
	root := exprOutputRoot(lineage[len(lineage)-1])
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("create expression output dir: %w", err)
	}
	return os.MkdirTemp(root, pattern)
}

// ensurePrivateDir creates path (mode 0700) if missing and verifies it with
// checkPrivateDir.
func ensurePrivateDir(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create %s: %w", path, err)
	}
	return checkPrivateDir(path)
}

// checkPrivateDir verifies that path is a directory (not a symlink) owned by
// the server's account, and restricts it to that account (0700). A shared
// temporary directory lets anyone create a name first; such a directory is
// never used.
func checkPrivateDir(path string) error {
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

// Limits of a directory listing the server builds for an ExpressionTool
// (loadListing): nesting levels and entries in all.
const (
	serverListingMaxDepth   = 16
	serverListingMaxEntries = 10000
)

// serverListing lists directories as files allows, within the limits above.
func serverListing(files *serverfs.Policy) *cwltool.Lister {
	return &cwltool.Lister{ReadDir: files.ReadDirN, MaxDepth: serverListingMaxDepth, MaxEntries: serverListingMaxEntries}
}
