package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/me/gowe/internal/executor"
	"github.com/me/gowe/internal/scheduler"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// labelsWorkflowDoc is a one-step workflow whose tool requires worker label
// role=a.
const labelsWorkflowDoc = `cwlVersion: v1.2
$graph:
  - id: t
    class: CommandLineTool
    baseCommand: [echo]
    hints:
      gowe:Execution:
        labels: [role=a]
    inputs: []
    outputs: []
  - id: main
    class: Workflow
    inputs: []
    outputs: []
    steps:
      s:
        run: "#t"
        in: []
        out: []
`

// dispatchOnce submits workflow wfID, ticks a scheduler once and returns
// step s's instance.
func dispatchOnce(t *testing.T, srv *Server, st store.Store, wfID string) *model.StepInstance {
	t.Helper()
	ctx := context.Background()
	body, _ := json.Marshal(map[string]any{"workflow_id": wfID, "inputs": map[string]any{}})
	w, env := mgDo(t, srv, "POST", "/api/v1/submissions", string(body), adminAuthToken)
	if w.Code != http.StatusCreated {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	var sub model.Submission
	if err := json.Unmarshal(env.Data, &sub); err != nil {
		t.Fatal(err)
	}
	logger := slog.Default()
	reg := executor.NewRegistry(logger)
	reg.Register(executor.NewWorkerExecutor(st, logger))
	sched := scheduler.NewLoop(st, reg, scheduler.DefaultConfig(), logger)
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}
	sis, err := st.ListStepsBySubmission(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, si := range sis {
		if si.StepID == "s" {
			return si
		}
	}
	t.Fatalf("no step instance s in %s", sub.ID)
	return nil
}

// M1: a row stored by a server that did not know gowe:Execution.labels has
// the text (and hash) but no labels. Registering the same text again stores
// a fresh row with the labels instead of handing out the stale one, and a
// submission against it dispatches.
func TestRegister_DedupSkipsRowWithoutLabels(t *testing.T) {
	srv, st, _ := newManagedGroupServer(t)
	ctx := context.Background()
	w, env := mgDo(t, srv, "POST", "/api/v1/workflows", wfRegisterNoForce("lab", labelsWorkflowDoc), adminAuthToken)
	if w.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	first, _ := createdWorkflow(t, env)
	// Same text again: a plain dedup hit.
	_, env = mgDo(t, srv, "POST", "/api/v1/workflows", wfRegisterNoForce("lab", labelsWorkflowDoc), adminAuthToken)
	if got, dedup := createdWorkflow(t, env); !dedup || got.ID != first.ID {
		t.Fatalf("same row expected: dedup=%v id=%s want %s", dedup, got.ID, first.ID)
	}
	// Rewrite the stored row as an older server would have stored it.
	stored, err := st.GetWorkflow(ctx, first.ID)
	if err != nil || stored == nil {
		t.Fatalf("GetWorkflow: %v", err)
	}
	for i := range stored.Steps {
		if h := stored.Steps[i].Hints; h != nil {
			h.Labels = ""
		}
		if ti := stored.Steps[i].ToolInline; ti != nil && ti.Hints != nil {
			ti.Hints.Labels = ""
		}
	}
	if err := st.UpdateWorkflow(ctx, stored); err != nil {
		t.Fatalf("UpdateWorkflow: %v", err)
	}
	if si := dispatchOnce(t, srv, st, first.ID); si.State != model.StepStateFailed ||
		!strings.Contains(si.Error, "register the workflow again") {
		t.Fatalf("stale row: step %s %q, want FAILED asking for a re-registration", si.State, si.Error)
	}

	w, env = mgDo(t, srv, "POST", "/api/v1/workflows", wfRegisterNoForce("lab", labelsWorkflowDoc), adminAuthToken)
	if w.Code != http.StatusCreated {
		t.Fatalf("re-register: %d %s, want 201 (a fresh row)", w.Code, w.Body.String())
	}
	got, dedup := createdWorkflow(t, env)
	if dedup || got.ID == first.ID {
		t.Fatalf("stale row handed out: dedup=%v id=%s", dedup, got.ID)
	}
	if h := got.Steps[0].Hints; h == nil || h.Labels != "role=a" {
		t.Fatalf("answer hints = %+v, want labels role=a", h)
	}
	// The fresh row is now the dedup hit.
	_, env = mgDo(t, srv, "POST", "/api/v1/workflows", wfRegisterNoForce("lab", labelsWorkflowDoc), adminAuthToken)
	if again, dedup := createdWorkflow(t, env); !dedup || again.ID != got.ID {
		t.Fatalf("fresh row expected: dedup=%v id=%s want %s", dedup, again.ID, got.ID)
	}
	si := dispatchOnce(t, srv, st, got.ID)
	if si.State == model.StepStateFailed {
		t.Fatalf("fresh row: step FAILED: %s", si.Error)
	}
	tasks, err := st.ListTasksBySubmission(ctx, si.SubmissionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].State != model.TaskStateQueued || tasks[0].RuntimeHints == nil ||
		tasks[0].RuntimeHints.Labels != "role=a" {
		t.Fatalf("tasks = %+v, want one QUEUED worker task requiring role=a", tasks)
	}
}
