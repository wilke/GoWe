package scheduler

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/me/gowe/internal/serverfs"
	"github.com/me/gowe/pkg/bvbrc/bvbrctest"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// Workspace post-staging uploads only local output files the submission's
// policy lets the server open; with one refused, nothing is uploaded and
// the output state names it.
func TestPoststage_UploadsOnlyServerFiles(t *testing.T) {
	root, inside, outside := lcFiles(t)
	// A link below a root that leads outside it, and a Directory whose
	// listing names a file outside the roots.
	link := filepath.Join(root, "link.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	dirOut := map[string]any{"class": "Directory", "basename": "d", "location": "file://" + root,
		"listing": []any{lcFile(inside), map[string]any{"class": "File", "location": "file://" + outside}}}
	tests := []struct {
		name      string
		user      string
		outputs   map[string]any
		wantState string
		wantMsg   string
	}{
		{"outside a root: refused, nothing uploaded", "mallory",
			map[string]any{"good": lcFile(inside), "bad": lcFile(outside)},
			"upload_failed", "file://" + outside + " (" + serverfs.ErrNotPermitted.Error() + ")"},
		{"below a root: delivered", "mallory",
			map[string]any{"good": lcFile(inside)}, "delivered", ""},
		{"link below a root leading outside: refused", "mallory",
			map[string]any{"bad": lcFile(link)},
			"upload_failed", "file://" + link + " (" + serverfs.ErrNotPermitted.Error() + ")"},
		{"directory listing entry outside a root: refused", "mallory",
			map[string]any{"dir": dirOut},
			"upload_failed", "file://" + outside + " (" + serverfs.ErrNotPermitted.Error() + ")"},
		{"admin: any file, as before", "root",
			map[string]any{"bad": lcFile(outside)}, "delivered", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := bvbrctest.New(t)
			sched := lcSched(t, root)
			sched.SetWorkspaceStager(staging.NewWorkspaceStager(staging.WorkspaceConfig{
				WorkspaceURL: f.WorkspaceURL(), MaxRetries: 1,
			}, slog.Default()))
			ctx := context.Background()
			now := time.Now().UTC()
			sub := &model.Submission{
				ID: "sub_" + uuid.New().String(), WorkflowID: "wf_x", WorkflowName: "x",
				State: model.SubmissionStateCompleted, Inputs: map[string]any{}, Outputs: tt.outputs,
				Labels: map[string]string{}, SubmittedBy: tt.user, UserToken: "un=tester|sig=abc",
				OutputDestination: "ws:///tester@bvbrc/home/out/", CreatedAt: now, CompletedAt: &now,
			}
			if err := sched.store.CreateSubmission(ctx, sub); err != nil {
				t.Fatal(err)
			}
			if err := sched.poststageWorkspaceOutputs(ctx, map[string]bool{}); err != nil {
				t.Fatal(err)
			}
			got, err := sched.store.GetSubmission(ctx, sub.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.OutputState != tt.wantState {
				t.Fatalf("output_state = %q (error %+v), want %q", got.OutputState, got.Error, tt.wantState)
			}
			if tt.wantMsg != "" && (got.Error == nil || !strings.Contains(got.Error.Message, tt.wantMsg)) {
				t.Errorf("error = %+v, want it to name %q", got.Error, tt.wantMsg)
			}
			for _, put := range f.Puts() {
				if tt.user != "root" && bytes.Contains(put.Body, []byte(lcSecret)) {
					t.Errorf("the outside file was uploaded (%s)", put.Filename)
				}
			}
			if tt.wantState == "upload_failed" && len(f.Puts()) != 0 {
				t.Errorf("%d uploads, want none when an output is refused", len(f.Puts()))
			}
			if tt.wantState == "delivered" && len(f.Puts()) == 0 {
				t.Error("no upload, want the output uploaded")
			}
			if tt.user != "root" {
				assertNoSecret(t, sched, sub.ID)
			}
		})
	}
}

// Without server file directories every local output of a non-admin is
// refused, and the message says why.
func TestRefusedOutputs_NoRootsExplained(t *testing.T) {
	_, inside, _ := lcFiles(t)
	outputs := map[string]any{"o": lcFile(inside)}
	msg := refusedOutputs(outputs, serverfs.Confined(), true, nil)
	if !strings.Contains(msg, "no server file directories are configured") {
		t.Errorf("message = %q, want it to explain the missing configuration", msg)
	}
	if msg := refusedOutputs(outputs, serverfs.Confined("/elsewhere"), false, nil); strings.Contains(msg, "no server file directories") {
		t.Errorf("message = %q, want no configuration hint when roots exist", msg)
	}
}
