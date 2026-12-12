package ui

import (
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/me/gowe/pkg/model"
)

// The tasks list (/tasks): the active tasks the user may see. Who sees which
// tasks is decided by GroupAdmin.ListActiveTasks (the server), the same
// function behind GET /api/v1/tasks/active; this page only parses the query
// and renders. It never renders a task's inputs, job or runtime hints.

// ParseActiveTaskQuery reads an active tasks query from the URL query
// values, as GET /api/v1/tasks/active and the /tasks page take it:
// state=running|queued|all (absent: all). Another value is an error whose
// message may be shown to the caller.
func ParseActiveTaskQuery(v url.Values) (ActiveTaskQuery, error) {
	q := ActiveTaskQuery{State: v.Get("state")}
	if model.ActiveTaskFilterStates(q.State) == nil {
		return ActiveTaskQuery{}, fmt.Errorf("state must be running, queued or all, got %q", q.State)
	}
	if q.State == model.ActiveTaskFilterAll {
		q.State = ""
	}
	return q, nil
}

// compactDuration renders d as at most two units: "45s", "7m 12s",
// "3h 5m", "2d 4h" (negative: 0s).
func compactDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	s := int64(d / time.Second)
	days, hours, mins, secs := s/86400, s/3600%24, s/60%60, s%60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, mins)
	case mins > 0:
		return fmt.Sprintf("%dm %ds", mins, secs)
	}
	return fmt.Sprintf("%ds", secs)
}

// activeTaskRow is one task on the page.
type activeTaskRow struct {
	model.ActiveTaskEntry
	// Age is the time since the task started (RUNNING) or was created
	// (waiting), compact.
	Age string
	// Linked: the viewer owns the task's submission or is a server admin,
	// so the submission is linked (a manager sees other users' ids only).
	Linked bool
}

// activeTaskCount is one state's total on the page.
type activeTaskCount struct {
	State model.TaskState
	Count int
}

// HandleTasks renders the active tasks list. ?state=running|queued|all.
// GET /tasks
func (ui *UI) HandleTasks(w http.ResponseWriter, r *http.Request) {
	if !ui.requireGroupAdmin(w, r) {
		return
	}
	q, err := ParseActiveTaskQuery(r.URL.Query())
	if err != nil {
		ui.renderGroupError(w, r, &GroupError{Kind: GroupErrInvalid, Message: err.Error()})
		return
	}
	actor := requestGroupActor(r)
	list, err := ui.groups.ListActiveTasks(r.Context(), actor, q)
	if err != nil {
		ui.renderGroupError(w, r, err)
		return
	}
	now := time.Now()
	rows := make([]activeTaskRow, len(list.Tasks))
	for i, e := range list.Tasks {
		since := e.CreatedAt
		if e.State == model.TaskStateRunning && e.StartedAt != nil {
			since = *e.StartedAt
		}
		rows[i] = activeTaskRow{ActiveTaskEntry: e, Age: compactDuration(now.Sub(since)),
			Linked: actor.IsAdmin || (e.Owner != "" && e.Owner == actor.Username)}
	}
	counts := make([]activeTaskCount, len(model.ActiveTaskStates))
	all := 0
	for i, st := range model.ActiveTaskStates {
		counts[i] = activeTaskCount{State: st, Count: list.Counts[st]}
		all += list.Counts[st]
	}
	state := q.State
	if state == "" {
		state = model.ActiveTaskFilterAll
	}
	ui.render(w, "tasks", map[string]any{
		"Title":     "Tasks - GoWe",
		"Session":   SessionFromContext(r.Context()),
		"Tasks":     rows,
		"Total":     list.Total,
		"AllActive": all,
		"Truncated": list.Truncated,
		"Counts":    counts,
		"State":     state,
		"ShowUser":  actor.IsAdmin,
	})
}

// HandleAdminActiveTasks redirects the former admin page to /tasks, query
// string kept.
// GET /admin/tasks
func (ui *UI) HandleAdminActiveTasks(w http.ResponseWriter, r *http.Request) {
	target := "/tasks"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, ui.href(target), http.StatusSeeOther)
}
