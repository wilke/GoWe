package ui

import (
	"net/http"
	"time"

	"github.com/me/gowe/pkg/model"
)

// HandleAdminFleet renders the complete worker fleet for admins.
//
// This deliberately calls store.ListWorkers directly rather than going
// through the paginated /api/v1/workers endpoint (default page size 20):
// an admin auditing the fleet needs every row, not just the first page.
// store.ListWorkers has no LIMIT clause, so it always returns the full set.
func (ui *UI) HandleAdminFleet(w http.ResponseWriter, r *http.Request) {
	sess := SessionFromContext(r.Context())

	workers, err := ui.store.ListWorkers(r.Context())
	if err != nil {
		ui.renderError(w, "Failed to load worker fleet", err)
		return
	}

	// Resolve the submission behind each worker's current task, for linking.
	taskSubmission := map[string]string{}
	for _, wk := range workers {
		if wk.CurrentTask != "" {
			if t, err := ui.store.GetTask(r.Context(), wk.CurrentTask); err == nil && t != nil {
				taskSubmission[wk.CurrentTask] = t.SubmissionID
			}
		}
	}

	// Per-host view (#323), the same aggregation as GET /api/v1/hosts. This
	// page is admin-only, so hostnames are shown.
	running, err := ui.store.CountRunningTasksByWorker(r.Context())
	if err != nil {
		ui.renderError(w, "Failed to load running tasks", err)
		return
	}
	charged, err := ui.store.SumChargedByWorker(r.Context())
	if err != nil {
		ui.renderError(w, "Failed to load charged resources", err)
		return
	}
	hosts := model.AggregateHosts(workers, running, charged, time.Now())

	// Queue pause (#458): the switches and the running tasks, shown when the
	// server gives the UI its operations.
	var queueRows []queueRow
	queueWorkers := map[string]model.QueuePausedWorker{}
	if ui.groups != nil {
		st, err := ui.groups.QueueStatus(r.Context(), actorFromContext(r.Context()))
		if err != nil {
			ui.renderGroupError(w, r, err)
			return
		}
		queueRows = queueRowsOf(st, workers)
		for _, wk := range st.Workers {
			queueWorkers[wk.ID] = wk
		}
	}

	var online, offline, draining, gpu int
	for _, wk := range workers {
		switch wk.State {
		case model.WorkerStateOnline:
			online++
		case model.WorkerStateOffline:
			offline++
		case model.WorkerStateDraining:
			draining++
		}
		if wk.GPUEnabled {
			gpu++
		}
	}

	data := map[string]any{
		"Title":          "Worker Fleet - GoWe",
		"Session":        sess,
		"Workers":        workers,
		"Total":          len(workers),
		"OnlineCount":    online,
		"OfflineCount":   offline,
		"DrainingCount":  draining,
		"GPUCount":       gpu,
		"TaskSubmission": taskSubmission,
		"Hosts":          hosts,
		"Queue":          queueRows,
		"QueueWorkers":   queueWorkers,
	}
	ui.render(w, "admin/fleet", data)
}
