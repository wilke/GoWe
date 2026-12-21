package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/me/gowe/pkg/model"
)

// ListActiveTasks implements Store: the active tasks (PENDING, SCHEDULED,
// QUEUED, RUNNING) other than sub-workflow proxies, filtered in SQL by
// opts.Owner (the submission's submitter) OR opts.Groups (the worker group
// of a worker task: runtime_hints.worker_group, "default" when empty or not
// valid JSON, the services list's rule), in the worker queue order
// (submission priority, task priority, top-level submission age, task
// age: queueAhead), at most opts.Limit rows; Total and Counts are counted over the same
// filter in the same read transaction as the page.
//
// Only the entry's columns are read: no task document, hints (beyond the
// group and the required labels, read in SQL) or log is loaded or
// decrypted, so an unreadable field of a row cannot fail the list.
//
// A QUEUED batch worker task of the page gets a wait reason
// (fillBatchWaitReasons: one read of the online batch workers of the page's
// groups, in the same transaction).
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

	// Guarded by jsonValid: a row with malformed hints gets "default"
	// (SQLite json_extract errors on it).
	group := `COALESCE(NULLIF(CASE WHEN ` + s.dialect.jsonValid("t.runtime_hints") + ` THEN ` +
		s.dialect.jsonText("t.runtime_hints", "worker_group") + ` END, ''), 'default')`
	// The required worker labels (canonical, '' when none or unreadable),
	// read in SQL like the group: a scalar, for the wait reason only.
	labels := `COALESCE(CASE WHEN ` + s.dialect.jsonValid("t.runtime_hints") + ` THEN ` +
		s.dialect.jsonText("t.runtime_hints", "labels") + ` END, '')`
	// The requests CheckoutTask bounds by a worker's total capacity, as
	// scalars (wait reason only): cores, RAM and the GPU count
	// (model.RuntimeHints.GPUCount, CheckoutTask's gpuRequest).
	validTask := func(expr string) string {
		return `CASE WHEN ` + s.dialect.jsonValid("t.runtime_hints") + ` THEN ` + expr + ` END`
	}
	numTask := func(path string) string { return validTask(s.dialect.jsonNumber("t.runtime_hints", path)) }
	reqCores := `CAST(COALESCE(` + numTask("cores") + `, 0) AS BIGINT)`
	reqRam := `CAST(COALESCE(` + numTask("ram_mb") + `, 0) AS BIGINT)`
	reqGPUs := `CAST(CASE WHEN COALESCE(` + numTask("gpus") + `, 0) > 0 THEN ` + numTask("gpus") +
		` WHEN COALESCE(` + validTask(s.dialect.jsonIsTrue("t.runtime_hints", "requires_gpu")) + `, FALSE) THEN 1 ELSE 0 END AS BIGINT)`

	// The visibility filter, shared by the count and the page.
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

	// One read transaction, so the totals and the page see the same tasks
	// (SQLite: one snapshot from the first read; PostgreSQL: asked for).
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list active tasks: begin tx: %w", err)
	}
	defer tx.Rollback()
	if s.dialect.name() == "postgres" {
		if _, err := tx.ExecContext(ctx, `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY`); err != nil {
			return nil, fmt.Errorf("list active tasks: set isolation: %w", err)
		}
	}

	// Counts per active state.
	allCond, allArgs := inStates(model.ActiveTaskStates)
	rows, err := tx.QueryContext(ctx,
		`SELECT t.state, COUNT(*)`+from+`WHERE `+allCond+` AND `+strings.Join(where, " AND ")+` GROUP BY t.state`,
		append(append([]any{}, allArgs...), args...)...)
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
	rows, err = tx.QueryContext(ctx,
		`SELECT t.id, t.submission_id, t.step_id, t.scatter_index, t.state, t.executor_type, `+group+`,
		        t.submission_priority, t.priority, t.created_at, t.started_at, t.charged_cores, t.charged_ram_mb, t.charged_gpus,
		        COALESCE(sub.submitted_by, ''), COALESCE(sub.workflow_name, ''), COALESCE(wf.name, ''),
		        COALESCE(w.name, ''), t.is_service, `+labels+`, `+reqCores+`, `+reqRam+`, `+reqGPUs+from+`
		 LEFT JOIN workflows wf ON wf.id = sub.workflow_id
		 LEFT JOIN workers w ON t.state = 'RUNNING' AND t.executor_type = 'worker' AND t.external_id != '' AND w.id = t.external_id
		 WHERE `+cond+` AND `+strings.Join(where, " AND ")+`
		 ORDER BY t.submission_priority DESC, t.priority DESC, t.root_created_at, t.created_at, t.id
		 LIMIT ?`, listArgs...)
	if err != nil {
		return nil, fmt.Errorf("list active tasks: %w", err)
	}
	defer rows.Close()
	var waits []batchWait
	for rows.Next() {
		var (
			e                       model.ActiveTaskEntry
			state, exec, createdAt  string
			startedAt               *string
			subWorkflowName, wfName string
			isService               int
			taskLabels              string
			req                     batchRequest
		)
		if err := rows.Scan(&e.TaskID, &e.SubmissionID, &e.StepID, &e.ScatterIndex, &state, &exec, &e.WorkerGroup,
			&e.SubmissionPriority, &e.Priority, &createdAt, &startedAt, &e.ChargedCores, &e.ChargedRamMB, &e.ChargedGPUs,
			&e.Owner, &subWorkflowName, &wfName, &e.WorkerName, &isService, &taskLabels,
			&req.cores, &req.ramMB, &req.gpus); err != nil {
			return nil, fmt.Errorf("list active tasks: scan: %w", err)
		}
		e.State, e.ExecutorType = model.TaskState(state), model.ExecutorType(exec)
		bad := func(field string, err error) {
			s.logger.Warn("list active tasks: ignoring an unreadable field", "task_id", e.TaskID, "field", field, "error", err)
		}
		if e.CreatedAt, err = parseTimeOrZero(createdAt); err != nil {
			bad("created_at", err)
		}
		if e.StartedAt, err = scanTimePtr(startedAt); err != nil {
			bad("started_at", err)
		}
		e.WorkflowName = wfName
		if e.WorkflowName == "" {
			e.WorkflowName = subWorkflowName
		}
		if e.State == model.TaskStateQueued && e.ExecutorType == model.ExecutorTypeWorker && isService == 0 {
			waits = append(waits, batchWait{idx: len(out.Tasks), group: e.WorkerGroup, labels: taskLabels, req: req})
		}
		out.Tasks = append(out.Tasks, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list active tasks: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("list active tasks: %w", err)
	}
	if len(waits) > 0 {
		if err := fillBatchWaitReasons(ctx, tx, out.Tasks, waits); err != nil {
			return nil, fmt.Errorf("list active tasks: wait reasons: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("list active tasks: commit: %w", err)
	}
	out.Truncated = len(out.Tasks) < out.Total
	return out, nil
}
