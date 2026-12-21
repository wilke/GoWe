package store

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// Worker labels (gowe-worker --label / --exclusive-label, gowe:Execution.labels):
// the worker row stores them, CheckoutTask hands a task only to a worker
// whose accepted label sets (model.AcceptedSets) contain the task's canonical
// labels.

// labelWorker returns an online worker of group svcGroup with the given route
// and exclusive labels; in service mode when service is set.
func labelWorker(id string, service bool, route, exclusive []string) *model.Worker {
	return svcWorker(id, service, func(w *model.Worker) {
		w.RouteLabels, w.ExclusiveLabels = route, exclusive
	})
}

// labelTask returns a QUEUED worker task of group svcGroup requiring the
// canonical labels; a service task when service is set.
func labelTask(id, labels string, service bool, age time.Duration) *model.Task {
	tk := svcQueued(id, service, 0, 0, age)
	tk.RuntimeHints.Labels = labels
	return tk
}

func TestWorkerLabels_RoundTrip(t *testing.T) {
	tests := []struct {
		name             string
		route, exclusive []string
	}{
		{name: "none", route: nil, exclusive: nil},
		{name: "route only", route: []string{"role=a", "zone=x"}, exclusive: nil},
		{name: "route and exclusive", route: []string{"role=a", "zone=x"}, exclusive: []string{"role=a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			mustCreateWorker(t, st, labelWorker("wrk_l", false, tt.route, tt.exclusive))

			check := func(what string, w *model.Worker) {
				t.Helper()
				if w == nil {
					t.Fatalf("%s: worker not found", what)
				}
				if !reflect.DeepEqual(w.RouteLabels, tt.route) || !reflect.DeepEqual(w.ExclusiveLabels, tt.exclusive) {
					t.Errorf("%s: route %#v exclusive %#v, want %#v / %#v",
						what, w.RouteLabels, w.ExclusiveLabels, tt.route, tt.exclusive)
				}
			}
			got, err := st.GetWorker(ctx, "wrk_l")
			if err != nil {
				t.Fatal(err)
			}
			check("GetWorker", got)
			list, err := st.ListWorkers(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(list) != 1 {
				t.Fatalf("ListWorkers = %d workers, want 1", len(list))
			}
			check("ListWorkers", list[0])

			// Empty lists are stored as NULL, not as "null" or "[]".
			var route, excl sql.NullString
			if err := st.db.QueryRowContext(ctx,
				`SELECT route_labels, exclusive_labels FROM workers WHERE id = ?`, "wrk_l").Scan(&route, &excl); err != nil {
				t.Fatal(err)
			}
			if (tt.route == nil) == route.Valid {
				t.Errorf("route_labels column valid = %v (%q) for route %v", route.Valid, route.String, tt.route)
			}
			if (tt.exclusive == nil) == excl.Valid {
				t.Errorf("exclusive_labels column valid = %v (%q) for exclusive %v", excl.Valid, excl.String, tt.exclusive)
			}
		})
	}
}

func TestCheckoutTask_Labels(t *testing.T) {
	taskLabelSets := []string{"", "role=a", "role=a,zone=x", "zone=x", "role=b"}
	workers := []struct {
		name             string
		service          bool
		route, exclusive []string
		// accepted are the task label sets the worker takes (service-mode
		// workers are offered service tasks only).
		accepted []string
	}{
		{name: "no labels", accepted: []string{""}},
		{name: "route role=a", route: []string{"role=a"}, accepted: []string{"", "role=a"}},
		{
			name: "route role=a,zone=x exclusive role=a", route: []string{"role=a", "zone=x"}, exclusive: []string{"role=a"},
			accepted: []string{"role=a", "role=a,zone=x"},
		},
		{name: "service-mode worker", service: true, accepted: []string{""}},
	}
	for _, wk := range workers {
		for _, labels := range taskLabelSets {
			name := wk.name + "/task " + strings.ReplaceAll(labels, ",", "+")
			if labels == "" {
				name = wk.name + "/task unlabeled"
			}
			t.Run(name, func(t *testing.T) {
				st := testStore(t)
				ctx := context.Background()
				w := labelWorker("wrk_l", wk.service, wk.route, wk.exclusive)
				mustCreateWorker(t, st, w)
				mustCreateTask(t, st, labelTask("tk", labels, wk.service, time.Minute))

				got, err := st.CheckoutTask(ctx, w.ID, w.Group, w.Runtime)
				if err != nil {
					t.Fatalf("CheckoutTask: %v", err)
				}
				want := false
				for _, a := range wk.accepted {
					want = want || a == labels
				}
				// The Go rule agrees with the table.
				if !wk.service && model.LabelsAccepted(labels, wk.route, wk.exclusive) != want {
					t.Fatalf("test table disagrees with model.LabelsAccepted for %q", labels)
				}
				switch {
				case want && (got == nil || got.ID != "tk"):
					t.Errorf("checkout = %v, want task tk", got)
				case !want && got != nil:
					t.Errorf("checkout = %s, want none", got.ID)
				}
			})
		}
	}
}

// The label predicate is part of the candidate SQL: tasks a worker cannot
// take must not fill the candidate window ahead of one it can.
func TestCheckoutTask_LabelsLimitWindow(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	w := labelWorker("wrk_l", false, nil, nil)
	mustCreateWorker(t, st, w)
	for i := 0; i < 12; i++ {
		mustCreateTask(t, st, labelTask("need_b_"+string(rune('a'+i)), "role=b", false, time.Hour+time.Duration(i)*time.Minute))
	}
	mustCreateTask(t, st, labelTask("plain", "", false, time.Minute))

	got, err := st.CheckoutTask(ctx, w.ID, w.Group, w.Runtime)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.ID != "plain" {
		t.Fatalf("checkout = %v, want the unlabeled task behind 12 older role=b tasks", got)
	}
}

// An exclusive worker gets its one labelled task behind 12 older unlabeled
// QUEUED tasks: the label predicate keeps those out of the candidate window.
func TestCheckoutTask_ExclusiveLimitWindow(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	w := labelWorker("wrk_x", false, []string{"role=a"}, []string{"role=a"})
	mustCreateWorker(t, st, w)
	for i := 0; i < 12; i++ {
		mustCreateTask(t, st, labelTask("plain_"+string(rune('a'+i)), "", false, time.Hour+time.Duration(i)*time.Minute))
	}
	mustCreateTask(t, st, labelTask("mine", "role=a", false, time.Minute))

	got, err := st.CheckoutTask(ctx, w.ID, w.Group, w.Runtime)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.ID != "mine" {
		t.Fatalf("checkout = %v, want the labelled task behind 12 older unlabeled tasks", got)
	}
}

// A worker row whose label column cannot be decoded gets nothing (it must not
// take tasks it may be barred from).
func TestCheckoutTask_LabelsUndecodableColumn(t *testing.T) {
	tests := []struct {
		name, column string
	}{
		{name: "route_labels", column: "route_labels"},
		{name: "exclusive_labels", column: "exclusive_labels"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := testStore(t)
			ctx := context.Background()
			w := labelWorker("wrk_l", false, nil, nil)
			mustCreateWorker(t, st, w)
			mustCreateTask(t, st, labelTask("tk", "", false, time.Minute))
			if _, err := st.db.ExecContext(ctx, `UPDATE workers SET `+tt.column+` = ? WHERE id = ?`, "{not json", w.ID); err != nil {
				t.Fatal(err)
			}
			got, err := st.CheckoutTask(ctx, w.ID, w.Group, w.Runtime)
			if err != nil {
				// An error is also "nothing handed out".
				return
			}
			if got != nil {
				t.Errorf("checkout = %s, want none for an undecodable %s", got.ID, tt.column)
			}
		})
	}
}

func TestResumeServiceWorker_ClearsLabels(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	mustCreateWorker(t, st, resumableWorker(func(w *model.Worker) {
		w.RouteLabels, w.ExclusiveLabels = []string{"role=a"}, []string{"role=a"}
	}))
	got, err := st.ResumeServiceWorker(ctx, registration(func(w *model.Worker) { w.Incarnation = "inc-1" }), "key-1")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Outcome != ResumeOutcomeResumed {
		t.Fatalf("ResumeServiceWorker = %+v, want resumed", got)
	}
	w, err := st.GetWorker(ctx, "wrk_s")
	if err != nil || w == nil {
		t.Fatalf("GetWorker = (%v, %v)", w, err)
	}
	if w.RouteLabels != nil || w.ExclusiveLabels != nil {
		t.Errorf("labels after resume = %v / %v, want none", w.RouteLabels, w.ExclusiveLabels)
	}
	var route, excl sql.NullString
	if err := st.db.QueryRowContext(ctx,
		`SELECT route_labels, exclusive_labels FROM workers WHERE id = ?`, "wrk_s").Scan(&route, &excl); err != nil {
		t.Fatal(err)
	}
	if route.Valid || excl.Valid {
		t.Errorf("label columns = %v / %v, want NULL", route, excl)
	}
}
