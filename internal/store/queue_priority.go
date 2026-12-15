package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/me/gowe/pkg/model"
)

// ErrSubmissionNotFound is returned (wrapped) when a submission row does not
// exist.
var ErrSubmissionNotFound = errors.New("submission not found")

// NotTopLevelError is SetSubmissionPriority's refusal of a child submission
// (a sub-workflow's): only its top-level submission, RootID, has a priority
// of its own.
type NotTopLevelError struct {
	RootID string
}

func (e *NotTopLevelError) Error() string {
	return fmt.Sprintf("only a top-level submission has its own priority: this is a sub-workflow submission of %s", e.RootID)
}

// SetSubmissionPriority sets the queue priority of the top-level submission
// id, of every submission of its tree (root_submission_id = id) and of every
// task of them (tasks.submission_priority), in one transaction, and returns
// the previous priority. Tasks already handed out keep running; the new
// value orders the tasks not yet handed out, and those a requeue or retry
// puts back. ErrSubmissionNotFound when there is no such row, a
// *NotTopLevelError (nothing changed) for a child submission, an error for a
// priority out of range.
func (s *SQLStore) SetSubmissionPriority(ctx context.Context, id string, priority int) (int, error) {
	if err := model.ValidateSubmissionPriority(priority); err != nil {
		return 0, err
	}
	s.logger.Debug("sql", "op", "set_submission_priority", "table", "submissions", "id", id, "priority", priority)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("set submission priority: begin tx: %w", err)
	}
	defer tx.Rollback()

	var old int
	var root string
	err = tx.QueryRowContext(ctx,
		`SELECT priority, root_submission_id FROM submissions WHERE id = ?`, id).Scan(&old, &root)
	if err == sql.ErrNoRows {
		return 0, fmt.Errorf("submission %s: %w", id, ErrSubmissionNotFound)
	}
	if err != nil {
		return 0, fmt.Errorf("set submission priority: read %s: %w", id, err)
	}
	if root != id {
		return 0, &NotTopLevelError{RootID: root}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE submissions SET priority = ? WHERE root_submission_id = ?`, priority, id); err != nil {
		return 0, fmt.Errorf("set submission priority: submissions of %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE tasks SET submission_priority = ?
		 WHERE submission_id IN (SELECT sb.id FROM submissions sb WHERE sb.root_submission_id = ?)`, priority, id); err != nil {
		return 0, fmt.Errorf("set submission priority: tasks of %s: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("set submission priority: commit: %w", err)
	}
	return old, nil
}
