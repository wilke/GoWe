package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/me/gowe/pkg/model"
)

// qualifiedTaskColumns is taskColumns with every column prefixed by "t.",
// for a query that joins tasks (alias t) with other tables.
var qualifiedTaskColumns = func() string {
	cols := strings.Split(taskColumns, ",")
	for i, c := range cols {
		cols[i] = "t." + strings.TrimSpace(c)
	}
	return strings.Join(cols, ", ")
}()

// extraScanner scans a row whose first columns are taskColumns (read by
// scanTask) and whose last ones go to extra.
type extraScanner struct {
	row   scanner
	extra []any
}

func (e extraScanner) Scan(dest ...any) error {
	return e.row.Scan(append(dest, e.extra...)...)
}

// ListActiveTasks implements Store: the active tasks (PENDING, SCHEDULED,
// QUEUED, RUNNING) other than sub-workflow proxies, filtered in SQL by
// opts.Owner (the submission's submitter) OR opts.Groups (the worker group
// of a worker task: runtime_hints.worker_group, "default" when empty, the
// services list's rule), highest priority then oldest first, at most
// opts.Limit rows; Total and Counts are counted over the same filter.
//
// The worker name comes from the worker row whose id is the task's
// external_id, for a RUNNING task of the worker executor only (CheckoutTask
// writes the worker id there; other executors use external_id otherwise).
func (s *SQLStore) ListActiveTasks(ctx context.Context, opts model.ActiveTaskListOptions) (*model.ActiveTaskList, error) {
	states := model.ActiveTaskFilterStates(opts.State)
	if states == nil {
		return nil, fmt.Errorf("list active tasks: unknown state filter %q", opts.State)
	}
	if opts.Limit <= 0 || opts.Limit > model.MaxActiveTaskListLimit {
		opts.Limit = model.MaxActiveTaskListLimit
	}
	s.logger.Debug("sql", "op", "list_active_tasks", "state", opts.State, "limit", opts.Limit)

	// The visibility filter, shared by the count and the list.
	group := `COALESCE(NULLIF(CASE WHEN ` + s.dialect.jsonValid("t.runtime_hints") + ` THEN ` +
		s.dialect.jsonText("t.runtime_hints", "worker_group") + ` END, ''), 'default')`
	where := []string{`t.executor_type != 'subworkflow'`}
	var args []any
	var who []string
	if opts.Owner != "" {
		who = append(who, `sub.submitted_by = ?`)
		args = append(args, opts.Owner)
	}
	if len(opts.Groups) > 0 {
		marks := make([]string, len(opts.Groups))
		for i, g := range opts.Groups {
			marks[i] = "?"
			args = append(args, g)
		}
		// A group match needs the submission row and a worker task: only
		// the worker executor runs in a worker group.
		who = append(who, `(sub.id IS NOT NULL AND t.executor_type = 'worker' AND `+group+` IN (`+strings.Join(marks, ", ")+`))`)
	}
	if len(who) > 0 {
		where = append(where, `(`+strings.Join(who, " OR ")+`)`)
	}
	from := ` FROM tasks t LEFT JOIN submissions sub ON sub.id = t.submission_id `

	inStates := func(sts []model.TaskState) (string, []any) {
		marks := make([]string, len(sts))
		a := make([]any, len(sts))
		for i, st := range sts {
			marks[i], a[i] = "?", string(st)
		}
		return `t.state IN (` + strings.Join(marks, ", ") + `)`, a
	}

	// Counts per active state.
	allCond, allArgs := inStates(model.ActiveTaskStates)
	countArgs := append(append([]any{}, allArgs...), args...)
	rows, err := s.db.QueryContext(ctx,
		`SELECT t.state, COUNT(*)`+from+`WHERE `+allCond+` AND `+strings.Join(where, " AND ")+` GROUP BY t.state`,
		countArgs...)
	if err != nil {
		return nil, fmt.Errorf("list active tasks: count: %w", err)
	}
	out := &model.ActiveTaskList{Tasks: []model.ActiveTaskEntry{}, Counts: map[model.TaskState]int{}}
	for _, st := range model.ActiveTaskStates {
		out.Counts[st] = 0
	}
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			rows.Close()
			return nil, fmt.Errorf("list active tasks: count: scan: %w", err)
		}
		out.Counts[model.TaskState(state)] = n
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("list active tasks: count: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list active tasks: count: %w", err)
	}
	for _, st := range states {
		out.Total += out.Counts[st]
	}

	// The page.
	cond, condArgs := inStates(states)
	listArgs := append(append([]any{}, condArgs...), args...)
	listArgs = append(listArgs, opts.Limit)
	rows, err = s.db.QueryContext(ctx,
		`SELECT `+qualifiedTaskColumns+`,
		        COALESCE(sub.submitted_by, ''), COALESCE(sub.workflow_name, ''), COALESCE(wf.name, ''),
		        COALESCE(w.name, '')`+from+`
		 LEFT JOIN workflows wf ON wf.id = sub.workflow_id
		 LEFT JOIN workers w ON t.state = 'RUNNING' AND t.executor_type = 'worker' AND t.external_id != '' AND w.id = t.external_id
		 WHERE `+cond+` AND `+strings.Join(where, " AND ")+`
		 ORDER BY t.priority DESC, t.created_at, t.id
		 LIMIT ?`, listArgs...)
	if err != nil {
		return nil, fmt.Errorf("list active tasks: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var e model.ActiveTaskEntry
		var subWorkflowName, wfName string
		task, err := s.scanTask(extraScanner{row: rows, extra: []any{&e.Owner, &subWorkflowName, &wfName, &e.WorkerName}})
		if err != nil {
			return nil, fmt.Errorf("list active tasks: scan: %w", err)
		}
		e.Task = task
		e.WorkflowName = wfName
		if e.WorkflowName == "" {
			e.WorkflowName = subWorkflowName
		}
		out.Tasks = append(out.Tasks, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list active tasks: %w", err)
	}
	out.Truncated = len(out.Tasks) < out.Total
	return out, nil
}
