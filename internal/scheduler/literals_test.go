package scheduler

import (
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

// A submission's file literals are written into its own private literal
// directory, each in a fresh subdirectory, never into a shared one; the
// directory is a root of the submission's policy (and its children's), not
// of another submission's.
func TestMaterializeInputLiterals(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	lit := func(contents string) map[string]any {
		return map[string]any{"class": "File", "basename": "same.txt", "contents": contents}
	}
	inputs := map[string]any{"a": lit("A"), "b": []any{lit("B")}, "n": 3}
	if err := MaterializeInputLiterals("sub_lit_1", inputs); err != nil {
		t.Fatal(err)
	}
	pa := inputs["a"].(map[string]any)["path"].(string)
	pb := inputs["b"].([]any)[0].(map[string]any)["path"].(string)
	if pa == pb {
		t.Fatalf("two literals of the same basename share %s", pa)
	}
	for p, want := range map[string]string{pa: "A", pb: "B"} {
		if !strings.HasPrefix(p, serverfs.LiteralRoot("sub_lit_1")+string(filepath.Separator)) {
			t.Errorf("%s is not below the submission's literal directory", p)
		}
		if data, err := os.ReadFile(p); err != nil || string(data) != want {
			t.Errorf("%s = %q, %v; want %q", p, data, err, want)
		}
	}
	for _, d := range []string{serverfs.LiteralParent(), serverfs.LiteralRoot("sub_lit_1")} {
		if info, err := os.Lstat(d); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s mode = %v, %v; want 0700", d, info.Mode().Perm(), err)
		}
	}

	sched := lcSched(t)
	own := sched.serverFilePolicy(context.Background(), &model.Submission{ID: "sub_lit_1", SubmittedBy: "mallory"})
	if _, err := own.ReadLimited(pa, 10); err != nil {
		t.Errorf("own literal: %v, want readable", err)
	}
	other := sched.serverFilePolicy(context.Background(), &model.Submission{ID: "sub_lit_2", SubmittedBy: "mallory"})
	if _, err := other.ReadLimited(pa, 10); err == nil {
		t.Error("another submission's literal is readable")
	}
}

// A literal parent that is not the server's private directory is never
// written through: the literal keeps its contents only.
func TestMaterializeInputLiterals_ForeignParent(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(tmp, "gowe-literals")); err != nil {
		t.Fatal(err)
	}
	inputs := map[string]any{"a": map[string]any{"class": "File", "basename": "x.txt", "contents": "X"}}
	if err := MaterializeInputLiterals("sub_lit_3", inputs); err == nil {
		t.Error("err = nil, want a refusal of the foreign parent")
	}
	if _, ok := inputs["a"].(map[string]any)["path"]; ok {
		t.Error("the literal was materialized through the foreign parent")
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Errorf("files written through the foreign parent: %v", entries)
	}
}

// A workflow output that passes a submitted file literal through is
// delivered to the Workspace: the literal lies below a server root.
func TestPoststage_DeliversLiteralOutput(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	subID := "sub_" + uuid.New().String()
	inputs := map[string]any{"f": map[string]any{"class": "File", "basename": "lit.txt", "contents": "literal-ok"}}
	if err := MaterializeInputLiterals(subID, inputs); err != nil {
		t.Fatal(err)
	}
	f := bvbrctest.New(t)
	sched := lcSched(t)
	sched.SetWorkspaceStager(staging.NewWorkspaceStager(staging.WorkspaceConfig{
		WorkspaceURL: f.WorkspaceURL(), MaxRetries: 1,
	}, slog.Default()))
	ctx := context.Background()
	now := time.Now().UTC()
	sub := &model.Submission{
		ID: subID, WorkflowID: "wf_x", WorkflowName: "x",
		State: model.SubmissionStateCompleted, Inputs: inputs, Outputs: map[string]any{"o": inputs["f"]},
		Labels: map[string]string{}, SubmittedBy: "mallory", UserToken: "un=tester|sig=abc",
		OutputDestination: "ws:///tester@bvbrc/home/out/", CreatedAt: now, CompletedAt: &now,
	}
	if err := sched.store.CreateSubmission(ctx, sub); err != nil {
		t.Fatal(err)
	}
	if err := sched.poststageWorkspaceOutputs(ctx, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	got, err := sched.store.GetSubmission(ctx, subID)
	if err != nil {
		t.Fatal(err)
	}
	if got.OutputState != "delivered" {
		t.Errorf("output_state = %q (error %+v), want delivered", got.OutputState, got.Error)
	}
}

// A file literal in a step input default is materialized into the
// submission's literal directory, not a shared one.
func TestStepDefaultLiteral_PrivateDir(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	const doc = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    inputs: []
    outputs: []
    steps:
      s:
        run: "#cat-tool"
        in:
          f:
            default:
              class: File
              basename: d.txt
              contents: default-literal
        out: []
  - id: cat-tool
    class: CommandLineTool
    baseCommand: cat
    inputs:
      f: File
    outputs: []
`
	sched := lcSched(t)
	queueOnlyWorkerExecutor(sched, sched.store)
	subID := registerGraphWorkflowInputsAs(t, sched.store, doc, map[string]any{}, nil, "mallory")
	if err := sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	tasks := hintsByStep(t, sched, subID)["s"]
	if len(tasks) != 1 {
		t.Fatalf("tasks = %d, want 1", len(tasks))
	}
	f, _ := tasks[0].Job["f"].(map[string]any)
	p, _ := f["path"].(string)
	if !strings.HasPrefix(p, serverfs.LiteralRoot(subID)+string(filepath.Separator)) {
		t.Errorf("default literal path = %q, want below %s", p, serverfs.LiteralRoot(subID))
	}
}
