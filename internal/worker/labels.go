package worker

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/me/gowe/pkg/model"
)

// checkWorkerLabels validates the worker labels of the configuration: every
// exclusive label is also a route label (--exclusive-label implies --label),
// then model.ValidateWorkerLabels; none with service mode. It returns both
// lists sorted.
func checkWorkerLabels(route, exclusive []string, serviceMode bool) ([]string, []string, error) {
	all := slices.Clone(route)
	for _, l := range exclusive {
		if !slices.Contains(all, l) {
			all = append(all, l)
		}
	}
	r, x, err := model.ValidateWorkerLabels(all, exclusive)
	if err != nil {
		return nil, nil, fmt.Errorf("worker labels (--label, --exclusive-label): %w", err)
	}
	if len(r) > 0 && serviceMode {
		return nil, nil, errors.New("--label and --exclusive-label cannot be used with --service-mode: a service-mode worker takes no labels")
	}
	return r, x, nil
}

// checkLabelsEcho checks the registration answer for the worker labels: an
// exclusive worker needs the server to echo exclusive_labels (an older
// server ignores them and would hand it every task of its group), so
// without the echo it refuses to start; plain labels without the echo get
// one WARN (the server ignores them: tasks that require them are not routed
// to this worker).
func (w *Worker) checkLabelsEcho(reg *model.Worker) error {
	if len(w.exclusiveLabels) > 0 && !slices.Equal(reg.ExclusiveLabels, w.exclusiveLabels) {
		return fmt.Errorf("register: the server did not confirm the exclusive labels %s (no exclusive_labels in its registration response: it does not support worker labels): upgrade the server or start without --exclusive-label",
			strings.Join(w.exclusiveLabels, ", "))
	}
	if len(w.routeLabels) > 0 && !slices.Equal(reg.RouteLabels, w.routeLabels) {
		w.logger.Warn("the server did not confirm the worker labels (no route_labels in its registration response: it does not support worker labels); tasks that require them are not routed to this worker",
			"labels", strings.Join(w.routeLabels, ","))
	}
	return nil
}

// labelRefusal is the error a task is reported FAILED with, without
// running, when this worker is exclusive and the task does not require
// every one of its exclusive labels; nil otherwise.
func (w *Worker) labelRefusal(task *model.Task) error {
	if len(w.exclusiveLabels) == 0 {
		return nil
	}
	have := ""
	if task.RuntimeHints != nil {
		have = task.RuntimeHints.Labels
	}
	if missing := model.MissingLabels(have, w.exclusiveLabels); len(missing) > 0 {
		return fmt.Errorf("this worker is exclusive to label(s) %s; the task does not require %s",
			strings.Join(w.exclusiveLabels, ", "), strings.Join(missing, ", "))
	}
	return nil
}
