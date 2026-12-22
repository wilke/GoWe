package store

import (
	"context"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

func TestWorkflowNameTakenByOther(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	now := time.Now().UTC()
	for _, wf := range []*model.Workflow{
		{ID: "wf_1", Name: "shared", CreatedBy: "alice"},
		{ID: "wf_2", Name: "shared", CreatedBy: "router@service.gowe"},
		{ID: "wf_3", Name: "own", CreatedBy: "router@service.gowe"},
		{ID: "wf_4", Name: "legacy", CreatedBy: ""},
	} {
		wf.Class, wf.CWLVersion, wf.CreatedAt, wf.UpdatedAt = "Workflow", "v1.2", now, now
		if err := st.CreateWorkflow(ctx, wf); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name, wfName, createdBy string
		want                    bool
	}{
		{"another creator has it", "shared", "router@service.gowe", true},
		{"only the same creator has it", "own", "router@service.gowe", false},
		{"other creator, own name", "own", "alice", true},
		{"row without a creator counts as another", "legacy", "router@service.gowe", true},
		{"no such name", "fresh", "router@service.gowe", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := st.WorkflowNameTakenByOther(ctx, tt.wfName, tt.createdBy)
			if err != nil || got != tt.want {
				t.Errorf("WorkflowNameTakenByOther(%q, %q) = %v, %v; want %v", tt.wfName, tt.createdBy, got, err, tt.want)
			}
		})
	}
}
