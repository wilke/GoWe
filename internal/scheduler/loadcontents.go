package scheduler

import (
	"context"

	"github.com/me/gowe/internal/loadcontents"
	"github.com/me/gowe/pkg/model"
)

// maxSubmissionDepth bounds the walk from a child submission to its
// ancestors in wsStageRoots.
const maxSubmissionDepth = 64

// SetLoadContentsRoots sets the directories below which the scheduler applies
// loadContents (workflow inputs, step inputs, ExpressionTool inputs) to the
// files of a submitter who may not use a server host executor: directories
// whose files the server itself wrote or already serves (the upload
// directory, the download directories). Must be called before Start.
func (l *Loop) SetLoadContentsRoots(roots []string) {
	l.loadContentsRoots = append([]string(nil), roots...)
}

// loadContentsPolicy decides which local files the scheduler reads for
// loadContents on behalf of sub. This is the one place the server chooses
// between the two modes of package loadcontents:
//
//   - Unrestricted for a submitter who may use the local executor
//     (HostExecutorAllowed; also when no host executor policy is set): such
//     a submitter already runs tools as the server account.
//   - Otherwise Confined to the roots of SetLoadContentsRoots plus, with
//     server-side workspace staging, the stage directories of sub and of its
//     ancestors (a child submission's inputs point into its parent's).
//
// A file the policy does not allow is not read: tool execution loads it
// itself where the tool declares loadContents; where the server needs the
// contents (a step input's valueFrom, an ExpressionTool) the step fails.
func (l *Loop) loadContentsPolicy(ctx context.Context, sub *model.Submission) *loadcontents.Policy {
	if sub == nil {
		return loadcontents.Confined(l.loadContentsRoots...)
	}
	if l.HostExecutorAllowed(sub.SubmittedBy, model.ExecutorTypeLocal) {
		return loadcontents.Unrestricted()
	}
	p := loadcontents.Confined(l.loadContentsRoots...)
	if l.wsStager != nil {
		p = p.WithRoots(l.wsStageRoots(ctx, sub)...)
	}
	return p
}

// wsStageRoots returns the workspace stage directories of sub and of the
// submissions above it (parent task → its submission), nearest first. A
// lookup failure ends the walk.
func (l *Loop) wsStageRoots(ctx context.Context, sub *model.Submission) []string {
	roots := []string{wsStageDir(sub.ID)}
	for cur := sub; cur.ParentTaskID != "" && len(roots) < maxSubmissionDepth; {
		t, err := l.store.GetTask(ctx, cur.ParentTaskID)
		if err != nil || t == nil {
			break
		}
		parent, err := l.store.GetSubmission(ctx, t.SubmissionID)
		if err != nil || parent == nil {
			break
		}
		roots = append(roots, wsStageDir(parent.ID))
		cur = parent
	}
	return roots
}
