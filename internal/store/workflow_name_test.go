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

// GetWorkflowByName prefers rows whose creator is not a service identity
// (model.IsServiceUsername: case-insensitive, trimmed; an empty creator is
// not one), newest first among equals.
func TestGetWorkflowByName_ServiceRowsLast(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	type row struct {
		id, createdBy string
		age           time.Duration // larger = older
	}
	tests := []struct {
		name   string
		rows   []row
		wantID string
	}{
		{"human older, service newer: human", []row{{"wf_h", "alice", 2 * time.Minute}, {"wf_s", "router@service.gowe", time.Minute}}, "wf_h"},
		{"only service rows: newest", []row{{"wf_s1", "router@service.gowe", 2 * time.Minute}, {"wf_s2", "other@service.gowe", time.Minute}}, "wf_s2"},
		{"only human rows: newest", []row{{"wf_h1", "alice", 2 * time.Minute}, {"wf_h2", "bob", time.Minute}}, "wf_h2"},
		{"ownerless older, service newer: ownerless", []row{{"wf_o", "", 2 * time.Minute}, {"wf_s", "router@service.gowe", time.Minute}}, "wf_o"},
		{"realm in other case and padded counts as service", []row{{"wf_h", "alice", 2 * time.Minute}, {"wf_s", " Router@SERVICE.Gowe\t", time.Minute}}, "wf_h"},
		{"realm-like name is not the realm", []row{{"wf_s", "router@service.gowe", 2 * time.Minute}, {"wf_x", "router@service.gowe.example", time.Minute}}, "wf_x"},
		{"no such name", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			for _, r := range tt.rows {
				at := now.Add(-r.age)
				wf := &model.Workflow{ID: r.id, Name: "same", CreatedBy: r.createdBy, Class: "Workflow", CWLVersion: "v1.2", CreatedAt: at, UpdatedAt: at}
				if err := st.CreateWorkflow(ctx, wf); err != nil {
					t.Fatal(err)
				}
			}
			got, err := st.GetWorkflowByName(ctx, "same")
			if err != nil {
				t.Fatal(err)
			}
			gotID := ""
			if got != nil {
				gotID = got.ID
			}
			if gotID != tt.wantID {
				t.Errorf("GetWorkflowByName = %q, want %q", gotID, tt.wantID)
			}
		})
	}
}
