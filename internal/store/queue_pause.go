package store

import (
	"context"
	"fmt"
	"time"

	"github.com/me/gowe/internal/queuepause"
	"github.com/me/gowe/pkg/model"
)

// ListServerSettings implements Store.
func (s *SQLStore) ListServerSettings(ctx context.Context, prefix string) ([]model.ServerSetting, error) {
	s.logger.Debug("sql", "op", "list", "table", "server_settings", "prefix", prefix)
	return listServerSettings(ctx, s.db, prefix)
}

// listServerSettings reads the settings whose key starts with prefix (ASCII)
// from q (the database or an open transaction), sorted by key.
func listServerSettings(ctx context.Context, q queryer, prefix string) ([]model.ServerSetting, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT key, value, updated_by, updated_at FROM server_settings WHERE substr(key, 1, ?) = ? ORDER BY key`,
		len(prefix), prefix)
	if err != nil {
		return nil, fmt.Errorf("list server settings: %w", err)
	}
	defer rows.Close()
	var out []model.ServerSetting
	for rows.Next() {
		var st model.ServerSetting
		var updatedAt string
		if err := rows.Scan(&st.Key, &st.Value, &st.UpdatedBy, &updatedAt); err != nil {
			return nil, fmt.Errorf("list server settings: scan: %w", err)
		}
		if st.UpdatedAt, err = parseTimeOrZero(updatedAt); err != nil {
			return nil, fmt.Errorf("list server settings: %s: updated_at: %w", st.Key, err)
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list server settings: %w", err)
	}
	return out, nil
}

// queuePauseReason is the wait reason of a queued task of group while the
// server or the group is paused, "" otherwise.
func queuePauseReason(pause queuepause.State, group string) string {
	switch {
	case pause.Server:
		return waitQueuePaused
	case pause.Covers(group):
		return fmt.Sprintf(waitGroupPaused, group)
	}
	return ""
}

// Wait reasons of a pause, of batch tasks and of services.
const (
	waitQueuePaused      = "the queue is paused"
	waitGroupPaused      = "worker group %q is paused"
	waitWorkersPaused    = "every online worker of group %q is paused"
	waitTakeWorkerPaused = "every online worker of group %q that could take it is paused"
)

// SetWorkerPaused implements Store.
func (s *SQLStore) SetWorkerPaused(ctx context.Context, id string, paused bool, by string) (bool, error) {
	s.logger.Debug("sql", "op", "update", "table", "workers", "id", id, "paused", paused)
	flag, at := 0, any(nil)
	if paused {
		flag, at = 1, formatTime(time.Now().UTC())
	} else {
		by = ""
	}
	res, err := s.db.ExecContext(ctx, `UPDATE workers SET paused = ?, paused_by = ?, paused_at = ? WHERE id = ?`, flag, by, at, id)
	if err != nil {
		return false, fmt.Errorf("set paused of worker %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("set paused of worker %s: %w", id, err)
	}
	return n > 0, nil
}

// CountRunningTasks implements Store.
func (s *SQLStore) CountRunningTasks(ctx context.Context) (*model.RunningTaskCounts, error) {
	s.logger.Debug("sql", "op", "count_running", "table", "tasks")
	rows, err := s.db.QueryContext(ctx,
		`SELECT t.executor_type, t.external_id,
		        CASE WHEN w.id IS NULL THEN '' WHEN w.worker_group = '' THEN 'default' ELSE w.worker_group END, COUNT(*)
		 FROM tasks t LEFT JOIN workers w ON t.executor_type = 'worker' AND w.id = t.external_id
		 WHERE t.state = 'RUNNING' AND t.is_service = 0 AND t.executor_type != 'subworkflow'
		 GROUP BY 1, 2, 3`)
	if err != nil {
		return nil, fmt.Errorf("count running tasks: %w", err)
	}
	defer rows.Close()
	out := &model.RunningTaskCounts{ByGroup: map[string]int{}, ByWorker: map[string]int{}}
	for rows.Next() {
		var executor, worker, group string
		var n int
		if err := rows.Scan(&executor, &worker, &group, &n); err != nil {
			return nil, fmt.Errorf("count running tasks: scan: %w", err)
		}
		if executor != string(model.ExecutorTypeWorker) {
			out.Other += n
			continue
		}
		out.Total += n
		out.ByWorker[worker] += n
		if group != "" {
			out.ByGroup[group] += n
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("count running tasks: %w", err)
	}
	return out, nil
}
