package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/me/gowe/internal/executor"
	"github.com/me/gowe/pkg/model"
)

// The child workflow row of a sub-workflow step is created by the parent
// submission's submitter. A child row made through a service identity's
// submission does not win the by-name lookup over a human's workflow of the
// same name, even when the human's row is older.
func TestCreateChildSubmission_ChildRowOwnedBySubmitter(t *testing.T) {
	ctx := context.Background()
	for _, user := range []string{"alice", "router@service.gowe"} {
		t.Run(user, func(t *testing.T) {
			sched, st := testSetup(t)
			sched.registry.Register(executor.NewWorkerExecutor(st, sched.logger))
			subID := registerGraphWorkflowInputsAs(t, st, nonScatterSubwfCWL, map[string]any{"msg": "a"}, nil, user)
			for tick := 0; tick < 4; tick++ {
				if err := sched.Tick(ctx); err != nil {
					t.Fatalf("Tick: %v", err)
				}
			}
			proxies := subworkflowProxies(t, st, subID)
			if len(proxies) != 1 {
				t.Fatalf("proxies = %d, want 1", len(proxies))
			}
			child := onlyChild(t, st, proxies[0].ID)
			childWf, err := st.GetWorkflow(ctx, child.WorkflowID)
			if err != nil || childWf == nil {
				t.Fatalf("child workflow: %v", err)
			}
			if childWf.CreatedBy != user {
				t.Errorf("child row created_by = %q, want %q", childWf.CreatedBy, user)
			}
			if !model.IsServiceUsername(user) {
				return
			}
			// A human's workflow of the child's name, older than the child row.
			old := time.Now().UTC().Add(-time.Hour)
			human := &model.Workflow{ID: "wf_" + uuid.New().String(), Name: childWf.Name, CreatedBy: "bob",
				Class: "Workflow", CWLVersion: "v1.2", CreatedAt: old, UpdatedAt: old}
			if err := st.CreateWorkflow(ctx, human); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetWorkflowByName(ctx, childWf.Name)
			if err != nil || got == nil || got.ID != human.ID {
				t.Errorf("GetWorkflowByName(%q) = %+v, %v; want the human's row %s", childWf.Name, got, err, human.ID)
			}
		})
	}
}
