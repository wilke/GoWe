package ui

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/me/gowe/internal/queuepause"
	"github.com/me/gowe/pkg/model"
)

// Queue pause (#458) in the web UI: the banner of every page and the controls
// of the admin fleet page.

// queueBanner is the lines of the pause banner (none when nothing is
// paused). Best effort: an unreadable switch is logged and shows nothing.
func (ui *UI) queueBanner() []string {
	st, err := queuepause.Load(context.Background(), ui.store)
	if err != nil {
		ui.logger.Warn("queue pause banner not shown", "error", err)
		return nil
	}
	var out []string
	switch {
	case st.Server:
		out = append(out, "The queue is paused: running tasks go on, no new worker task is started.")
	case len(st.Groups) > 0:
		out = append(out, "Paused worker groups: "+strings.Join(st.Groups, ", ")+". Running tasks go on, no new task is started there.")
	}
	if st.SubmissionsStopped {
		out = append(out, "New submissions are stopped; running submissions go on.")
	}
	return out
}

// refuseWhileStopped answers a request that would restart an ended
// submission while submissions are stopped (503, or 500 when the switch
// cannot be read) and reports whether it did.
func (ui *UI) refuseWhileStopped(w http.ResponseWriter, r *http.Request) bool {
	apiErr := queuepause.CheckSubmissions(r.Context(), ui.store)
	if apiErr == nil {
		return false
	}
	if apiErr.Code != model.ErrUnavailable {
		ui.logger.Error("restart refused: queue pause not read", "error", apiErr.Message)
		w.WriteHeader(http.StatusInternalServerError)
		return true
	}
	w.WriteHeader(http.StatusServiceUnavailable)
	fmt.Fprint(w, apiErr.Message)
	return true
}

// queueRow is one switch of the fleet page's queue panel.
type queueRow struct {
	Label, Scope, Name string
	State, Action      string
	model.QueueSwitch
	Running int // -1: not applicable
}

// queueRowsOf lists the switches: the server, new submissions, then every
// group that has a worker or is paused, by name.
func queueRowsOf(st *model.QueueStatus, workers []*model.Worker) []queueRow {
	row := func(label, scope, name string, sw model.QueueSwitch, running int) queueRow {
		r := queueRow{Label: label, Scope: scope, Name: name, QueueSwitch: sw, Running: running, State: "running", Action: "Pause"}
		if sw.Paused {
			r.State, r.Action = "paused", "Resume"
		}
		return r
	}
	subs := row("New submissions", model.QueueScopeSubmissions, "", st.Submissions, -1)
	if subs.State, subs.Action = "accepted", "Stop"; subs.Paused {
		subs.State, subs.Action = "stopped", "Accept"
	}
	out := []queueRow{row("Whole server", model.QueueScopeServer, "", st.Server, st.Running.Total), subs}

	paused := map[string]model.QueueSwitch{}
	var groups []string
	for _, g := range st.Groups {
		paused[g.Group] = g.QueueSwitch
		groups = append(groups, g.Group)
	}
	for _, wk := range workers {
		groups = append(groups, queuepause.NormalizeGroup(wk.Group))
	}
	slices.Sort(groups)
	for _, g := range slices.Compact(groups) {
		out = append(out, row("Group "+g, model.QueueScopeGroup, g, paused[g], st.Running.Groups[g]))
	}
	return out
}

// CanForce: the row's button resumes the server or a group, which may be
// refused without workers (SetQueuePause).
func (r queueRow) CanForce() bool { return r.Paused && r.Scope != model.QueueScopeSubmissions }

// HandleAdminQueuePost sets one switch from the form fields scope, name,
// paused ("true" or "false") and force ("true": resume without workers) and returns to the fleet page.
// POST /admin/queue
func (ui *UI) HandleAdminQueuePost(w http.ResponseWriter, r *http.Request) {
	if !ui.requireGroupAdmin(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	paused := r.FormValue("paused")
	if paused != "true" && paused != "false" {
		ui.renderGroupError(w, r, &GroupError{Kind: GroupErrInvalid, Message: "paused must be true or false"})
		return
	}
	req := model.QueuePauseRequest{Scope: r.FormValue("scope"), Name: r.FormValue("name"), Paused: paused == "true", Force: r.FormValue("force") == "true"}
	if _, err := ui.groups.SetQueuePause(r.Context(), requestGroupActor(r), req); err != nil {
		ui.renderGroupError(w, r, err)
		return
	}
	http.Redirect(w, r, ui.href("/admin/fleet"), http.StatusSeeOther)
}
