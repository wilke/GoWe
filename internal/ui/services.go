package ui

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/me/gowe/pkg/model"
)

// The services list (/services): the long-running gowe:Service tasks the
// user may see, with the resources they hold. Who sees which services is
// decided by GroupAdmin.ListServices (the server), the same function behind
// GET /api/v1/services; this page only parses the query and renders.

// maxServiceLabelFilters bounds the label filters of one services query.
const maxServiceLabelFilters = 20

// ParseServiceQuery reads a services query from the URL query values, as
// GET /api/v1/services and the /services page take it: all=true|false
// (ended services too), label (repeatable; "key:value" exact, or "value" for
// any key, the submissions and workflows lists' form) and limit (1 to
// model.MaxServiceListLimit; absent: the default). A malformed value is an
// error whose message may be shown to the caller.
func ParseServiceQuery(v url.Values) (ServiceQuery, error) {
	var q ServiceQuery
	if s := v.Get("all"); s != "" {
		b, err := strconv.ParseBool(s)
		if err != nil {
			return q, fmt.Errorf("all must be true or false, got %q", s)
		}
		q.IncludeEnded = b
	}
	if s := v.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > model.MaxServiceListLimit {
			return q, fmt.Errorf("limit must be a whole number from 1 to %d", model.MaxServiceListLimit)
		}
		q.Limit = n
	}
	labels := v["label"]
	if len(labels) > maxServiceLabelFilters {
		return q, fmt.Errorf("at most %d label filters are allowed", maxServiceLabelFilters)
	}
	for _, l := range labels {
		if strings.TrimSpace(l) == "" {
			return q, fmt.Errorf("label must not be empty")
		}
		if k, val, ok := strings.Cut(l, ":"); ok && (k == "" || val == "") {
			return q, fmt.Errorf("label %q must be key:value (both non-empty) or a value", l)
		}
		q.Labels = append(q.Labels, l)
	}
	return q, nil
}

// serviceRow is one service on the page.
type serviceRow struct {
	model.ServiceListEntry
	// GPUIndexes is the GPUs' indexes, comma-separated ("" for none).
	GPUIndexes string
}

// HandleServices renders the services list. ?all=true shows ended services
// too; label and limit filter as on the REST route.
// GET /services
func (ui *UI) HandleServices(w http.ResponseWriter, r *http.Request) {
	if !ui.requireGroupAdmin(w, r) {
		return
	}
	q, err := ParseServiceQuery(r.URL.Query())
	if err != nil {
		ui.renderGroupError(w, r, &GroupError{Kind: GroupErrInvalid, Message: err.Error()})
		return
	}
	entries, err := ui.groups.ListServices(r.Context(), requestGroupActor(r), q)
	if err != nil {
		ui.renderGroupError(w, r, err)
		return
	}
	rows := make([]serviceRow, len(entries))
	for i, e := range entries {
		idx := make([]string, len(e.GPUs))
		for j, g := range e.GPUs {
			idx[j] = strconv.Itoa(g.Index)
		}
		rows[i] = serviceRow{ServiceListEntry: e, GPUIndexes: strings.Join(idx, ",")}
	}
	ui.render(w, "services", map[string]any{
		"Title":        "Services - GoWe",
		"Session":      SessionFromContext(r.Context()),
		"Services":     rows,
		"IncludeEnded": q.IncludeEnded,
		"Labels":       q.Labels,
	})
}
