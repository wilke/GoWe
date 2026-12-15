package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/pkg/model"
)

// Deleting a top-level submission removes the server's staging directories
// of its whole tree; deleting a child submission removes none (its files
// may be outputs of its ancestors), nor do other submissions lose theirs.
func TestDeleteSubmission_RemovesStagingDirs(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx := context.Background()
	srv, st, _ := newManagedGroupServer(t)

	seedOwnedSubmission(t, st, "sub_top", "admin")
	seedOwnedSubmission(t, st, "sub_other", "admin")
	proxy := &model.Task{
		ID: "task_proxy", SubmissionID: "sub_top", StepID: "s", State: model.TaskStateSuccess,
		ExecutorType: model.ExecutorTypeSubworkflow, Inputs: map[string]any{}, Outputs: map[string]any{},
		Job: map[string]any{}, ScatterIndex: -1,
	}
	if err := st.CreateTask(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	child := &model.Submission{
		ID: "sub_child", WorkflowID: "wf_svc", State: model.SubmissionStateCompleted, SubmittedBy: "admin",
		ParentTaskID: proxy.ID, Inputs: map[string]any{}, Outputs: map[string]any{}, Labels: map[string]string{},
		CreatedAt: now, CompletedAt: &now,
	}
	if err := st.CreateSubmission(ctx, child); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"sub_top", "sub_other"} {
		sub, _ := st.GetSubmission(ctx, id)
		sub.State, sub.CompletedAt = model.SubmissionStateCompleted, &now
		if err := st.UpdateSubmission(ctx, sub); err != nil {
			t.Fatal(err)
		}
	}

	var dirs []string
	mk := func(parent, id string) string {
		if err := serverfs.EnsurePrivateDir(parent); err != nil {
			t.Fatal(err)
		}
		d := filepath.Join(parent, id)
		if err := os.MkdirAll(filepath.Join(d, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, d)
		return d
	}
	topLit := mk(serverfs.LiteralParent(), "sub_top")
	topWS := mk(serverfs.WSStageParent(), "sub_top")
	topExpr := mk(serverfs.ExprOutputParent(), "sub_top")
	childLit := mk(serverfs.LiteralParent(), "sub_child")
	otherLit := mk(serverfs.LiteralParent(), "sub_other")

	exists := func(d string) bool { _, err := os.Lstat(d); return err == nil }

	// A child submission: nothing removed.
	if w, _ := mgDo(t, srv, "DELETE", "/api/v1/submissions/sub_child", "", adminAuthToken); w.Code != http.StatusOK {
		t.Fatalf("delete child = %d %s", w.Code, w.Body.String())
	}
	for _, d := range dirs {
		if !exists(d) {
			t.Fatalf("%s removed by the delete of a child submission", d)
		}
	}
	// Re-create the child (the delete above removed its row).
	if err := st.CreateSubmission(ctx, child); err != nil {
		t.Fatal(err)
	}

	if w, _ := mgDo(t, srv, "DELETE", "/api/v1/submissions/sub_top", "", adminAuthToken); w.Code != http.StatusOK {
		t.Fatalf("delete top = %d %s", w.Code, w.Body.String())
	}
	for _, d := range []string{topLit, topWS, topExpr, childLit} {
		if exists(d) {
			t.Errorf("%s still there after the top-level submission was deleted", d)
		}
	}
	if !exists(otherLit) {
		t.Errorf("%s of another submission was removed", otherLit)
	}
}
