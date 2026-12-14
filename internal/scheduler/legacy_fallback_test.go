package scheduler

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/me/gowe/internal/executor"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// TestDispatch_UnresolvableToolFailsStep checks that a step of a workflow
// with a CWL document whose tool cannot be resolved fails, without a task
// (no fallback to a legacy _base_command task).
func TestDispatch_UnresolvableToolFailsStep(t *testing.T) {
	cases := map[string]string{
		"not a CWL document": "test",
		"NaN in a requirement": `cwlVersion: v1.2
class: CommandLineTool
id: echo-tool
requirements:
  ResourceRequirement: {coresMin: .nan}
baseCommand: [echo, hi]
inputs: []
outputs: []
`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			st, err := store.NewSQLiteStore(":memory:", logger)
			if err != nil {
				t.Fatalf("create store: %v", err)
			}
			defer st.Close()
			if err := st.Migrate(ctx); err != nil {
				t.Fatalf("migrate: %v", err)
			}
			reg := executor.NewRegistry(logger)
			reg.Register(executor.NewLocalExecutor(t.TempDir(), logger))
			sched := NewLoop(st, reg, DefaultConfig(), logger)
			sched.config.MaxRetries = 0

			now := time.Now().UTC()
			wf := &model.Workflow{
				ID:         "wf_" + uuid.New().String(),
				Name:       "unresolvable",
				CWLVersion: "v1.2",
				RawCWL:     raw,
				Steps: []model.Step{{
					ID:      "step1",
					ToolRef: "echo-tool",
					ToolInline: &model.Tool{
						ID:          "echo-tool",
						Class:       "CommandLineTool",
						BaseCommand: []string{"echo", "must not run"},
					},
					DependsOn: []string{},
					In:        []model.StepInput{},
					Out:       []string{},
				}},
				Inputs:    []model.WorkflowInput{},
				Outputs:   []model.WorkflowOutput{},
				CreatedAt: now,
				UpdatedAt: now,
			}
			if err := st.CreateWorkflow(ctx, wf); err != nil {
				t.Fatalf("create workflow: %v", err)
			}
			sub := &model.Submission{
				ID:           "sub_" + uuid.New().String(),
				WorkflowID:   wf.ID,
				WorkflowName: wf.Name,
				State:        model.SubmissionStatePending,
				Inputs:       map[string]any{},
				Outputs:      map[string]any{},
				Labels:       map[string]string{},
				CreatedAt:    now,
			}
			if err := st.CreateSubmission(ctx, sub); err != nil {
				t.Fatalf("create submission: %v", err)
			}
			si := &model.StepInstance{
				ID:           "si_" + uuid.New().String(),
				SubmissionID: sub.ID,
				StepID:       "step1",
				State:        model.StepStateWaiting,
				Outputs:      map[string]any{},
				CreatedAt:    now,
			}
			if err := st.CreateStepInstance(ctx, si); err != nil {
				t.Fatalf("create step instance: %v", err)
			}

			for tick := 0; tick < 5; tick++ {
				if err := sched.Tick(ctx); err != nil {
					t.Fatalf("tick: %v", err)
				}
			}
			got, err := st.GetSubmission(ctx, sub.ID)
			if err != nil {
				t.Fatalf("get submission: %v", err)
			}
			if got.State != model.SubmissionStateFailed {
				t.Errorf("submission state = %s, want FAILED", got.State)
			}
			if len(got.Tasks) != 0 {
				t.Errorf("tasks created: %+v", got.Tasks)
			}
			gotSI, err := st.GetStepInstance(ctx, si.ID)
			if err != nil {
				t.Fatalf("get step instance: %v", err)
			}
			if gotSI.State != model.StepStateFailed || !strings.Contains(gotSI.Error, "resolve tool") {
				t.Errorf("step instance = %s %q, want FAILED with a resolve tool error", gotSI.State, gotSI.Error)
			}
		})
	}
}
