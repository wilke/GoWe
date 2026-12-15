package store

import (
	"context"
	"fmt"

	"github.com/me/gowe/pkg/model"
)

// SubmissionTreeIDs returns id and the ids of every submission below it
// (child submissions of its sub-workflow proxy tasks, recursively).
func SubmissionTreeIDs(ctx context.Context, st Store, id string) ([]string, error) {
	ids := []string{id}
	seen := map[string]bool{id: true}
	for i := 0; i < len(ids); i++ {
		tasks, err := st.ListTasksBySubmission(ctx, ids[i])
		if err != nil {
			return nil, fmt.Errorf("list tasks of %s: %w", ids[i], err)
		}
		for _, t := range tasks {
			if t.ExecutorType != model.ExecutorTypeSubworkflow {
				continue
			}
			children, err := st.GetChildSubmissions(ctx, t.ID)
			if err != nil {
				return nil, fmt.Errorf("list children of task %s: %w", t.ID, err)
			}
			for _, c := range children {
				if !seen[c.ID] {
					seen[c.ID] = true
					ids = append(ids, c.ID)
				}
			}
		}
	}
	return ids, nil
}
