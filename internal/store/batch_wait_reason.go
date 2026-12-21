package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/me/gowe/pkg/model"
)

// Wait reasons of a QUEUED batch worker task, as the active tasks list shows
// them (ListActiveTasks, model.ActiveTaskEntry.WaitReason). They are
// computed when the list is read from the online batch (not service-mode)
// workers of the task's group, with CheckoutTask's group and label rules
// (model.AcceptedSets), and name only the task's own group and labels.
const (
	batchWaitNoWorker      = "no online batch worker in group %q"
	batchWaitNoLabels      = "no online worker in group %q has label(s) %s"
	batchWaitLabelsElse    = "the online workers of group %q with label(s) %s are exclusive to other labels"
	batchWaitOnlyExclusive = "only exclusive workers are online in group %q; the task requires no labels"
)

// batchWait is a QUEUED batch worker task of an active tasks page whose wait
// reason is to be computed: its entry's index, its group ("default" for
// none) and its required labels (canonical).
type batchWait struct {
	idx    int
	group  string
	labels string
}

// batchWaitWorker is an online batch worker as the wait reasons see it.
type batchWaitWorker struct {
	route, exclusive []string
}

// fillBatchWaitReasons sets the wait reason of every entry of waits, from
// one read (in tx) of the online batch workers of their groups.
func fillBatchWaitReasons(ctx context.Context, tx *sqlTx, entries []model.ActiveTaskEntry, waits []batchWait) error {
	var groups []string
	for _, w := range waits {
		if !slices.Contains(groups, w.group) {
			groups = append(groups, w.group)
		}
	}
	args := make([]any, len(groups))
	for i, g := range groups {
		args[i] = g
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT worker_group, route_labels, exclusive_labels FROM workers
		 WHERE service_mode = 0 AND state = 'online'
		   AND worker_group IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(groups)), ", ")+`)`, args...)
	if err != nil {
		return fmt.Errorf("list workers: %w", err)
	}
	defer rows.Close()
	byGroup := map[string][]batchWaitWorker{}
	for rows.Next() {
		var group string
		var route, exclusive sql.NullString
		if err := rows.Scan(&group, &route, &exclusive); err != nil {
			return fmt.Errorf("list workers: scan: %w", err)
		}
		var ww batchWaitWorker
		// An undecodable list: CheckoutTask hands that worker nothing.
		if route.Valid && route.String != "" && json.Unmarshal([]byte(route.String), &ww.route) != nil {
			continue
		}
		if exclusive.Valid && exclusive.String != "" && json.Unmarshal([]byte(exclusive.String), &ww.exclusive) != nil {
			continue
		}
		byGroup[group] = append(byGroup[group], ww)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list workers: %w", err)
	}
	for _, w := range waits {
		entries[w.idx].WaitReason = batchWaitReason(w.group, w.labels, byGroup[w.group])
	}
	return nil
}

// batchWaitReason names the first cause that leaves no online batch worker
// of the group able to take a task with the required labels taskLabels: no
// worker, none with the labels (or those with them exclusive to others),
// only exclusive workers for a task without labels. "" when some worker
// accepts it (the task may wait for capacity or a poll: nothing is claimed).
func batchWaitReason(group, taskLabels string, workers []batchWaitWorker) string {
	if len(workers) == 0 {
		return fmt.Sprintf(batchWaitNoWorker, group)
	}
	for _, w := range workers {
		if model.LabelsAccepted(taskLabels, w.route, w.exclusive) {
			return ""
		}
	}
	if taskLabels == "" {
		return fmt.Sprintf(batchWaitOnlyExclusive, group)
	}
	want := model.LabelSet(taskLabels)
	text := strings.Join(want, ", ")
	for _, w := range workers {
		if len(model.MissingLabels(strings.Join(w.route, ","), want)) == 0 {
			return fmt.Sprintf(batchWaitLabelsElse, group, text)
		}
	}
	return fmt.Sprintf(batchWaitNoLabels, group, text)
}
