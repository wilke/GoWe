package scheduler

import (
	"context"
	"reflect"
	"sort"
	"strings"

	"github.com/me/gowe/internal/loadcontents"
	"github.com/me/gowe/pkg/model"
)

// Files whose loadContents the server did not apply carry the mark
// loadcontents.UnavailableKey only between the place where loadContents
// applies and the consumer in the same step dispatch:
//
//   - a mark arriving from outside is never trusted: submission inputs and
//     workflow defaults are stripped in dispatchStep, step defaults in
//     stepinput, and a marked File reaching loadContents is judged again;
//   - marks are made by the workflow inputs' loadContents
//     (ResolveWorkflowLoadContents, also for the inputs a parent step listed
//     for a child submission), the step inputs' (stepinput) and an
//     ExpressionTool's own (exprtool);
//   - every created task (worker, sub-workflow proxy, when-skipped) is
//     stored without marks; a step input to which loadContents applies is
//     listed in RuntimeHints.LoadContentsInputs instead (leaveToWorker);
//   - outputs are recorded without marks (withoutMarks): a later consumer
//     judges the File again.

// stepContents is what one step dispatch knows about marks.
type stepContents struct {
	// eligible holds the step inputs to which loadContents applies: at the
	// step input, or sourced from a workflow input with it.
	eligible map[string]bool
	// marked: the workflow inputs or the step job hold a mark, so the
	// expressions of this step look for them (cwlexpr Context.Unavailable).
	marked bool
	// perTask holds, for a scatter step, the job keys whose value differs
	// per task (scattered or valueFrom); the others are shared and
	// stripped once (shared).
	perTask map[string]bool
	shared  map[string]strippedValue
}

type strippedValue struct {
	v       any
	changed bool
}

// newStepContents decides once per step dispatch which inputs may be left
// to the worker and whether expressions need to look for marks.
func newStepContents(step *model.Step, workflowContents map[string]bool, mergedInputs, job map[string]any) *stepContents {
	sc := &stepContents{eligible: make(map[string]bool)}
	for _, in := range step.In {
		if in.LoadContents {
			sc.eligible[in.ID] = true
			continue
		}
		sources := in.Sources
		if len(sources) == 0 && in.Source != "" {
			sources = strings.Split(in.Source, ",")
		}
		for _, src := range sources {
			if !strings.Contains(src, "/") && workflowContents[src] {
				sc.eligible[in.ID] = true
			}
		}
	}
	sc.marked = loadcontents.HasUnavailable(mergedInputs) || loadcontents.HasUnavailable(job)
	return sc
}

// forScatter makes leaveToWorker strip the values the iterations share
// only once.
func (sc *stepContents) forScatter(step *model.Step) {
	sc.perTask = make(map[string]bool)
	sc.shared = make(map[string]strippedValue)
	for _, k := range step.Scatter {
		sc.perTask[k] = true
	}
	for _, in := range step.In {
		if in.ValueFrom != "" {
			sc.perTask[in.ID] = true
		}
	}
}

func (sc *stepContents) strip(k string, v any) (any, bool) {
	if sc.perTask == nil || sc.perTask[k] {
		return loadcontents.StripUnavailableChanged(v)
	}
	if c, ok := sc.shared[k]; ok {
		return c.v, c.changed
	}
	out, changed := loadcontents.StripUnavailableChanged(v)
	sc.shared[k] = strippedValue{out, changed}
	return out, changed
}

// leaveToWorker stores task without marks: its Job and Inputs are
// replaced (never changed in place, a scatter template's maps are shared)
// and, when list is set, the inputs to which loadContents applies whose
// value held a mark are listed in RuntimeHints.LoadContentsInputs: the
// worker loads them after stage-in. A mark in any other input is dropped.
func (sc *stepContents) leaveToWorker(task *model.Task, list bool) {
	sameMap := sameMapOf(task.Job, task.Inputs)
	var ids []string
	if job, changedKeys := sc.stripJob(task.Job); changedKeys != nil {
		task.Job = job
		for _, k := range changedKeys {
			if sc.eligible[k] {
				ids = append(ids, k)
			}
		}
	}
	if sameMap {
		task.Inputs = task.Job
	} else {
		task.Inputs = loadcontents.StripUnavailableMap(task.Inputs)
	}
	if !list || len(ids) == 0 {
		return
	}
	sort.Strings(ids)
	if task.RuntimeHints == nil {
		task.RuntimeHints = &model.RuntimeHints{}
	}
	task.RuntimeHints.LoadContentsInputs = ids
}

// stripJob returns job without marks and the keys whose value held one
// (nil and job itself when none did).
func (sc *stepContents) stripJob(job map[string]any) (map[string]any, []string) {
	var out map[string]any
	var changedKeys []string
	for k, v := range job {
		s, changed := sc.strip(k, v)
		if !changed {
			continue
		}
		if out == nil {
			out = make(map[string]any, len(job))
			for k2, v2 := range job {
				out[k2] = v2
			}
		}
		out[k] = s
		changedKeys = append(changedKeys, k)
	}
	if out == nil {
		return job, nil
	}
	return out, changedKeys
}

func sameMapOf(a, b map[string]any) bool {
	if a == nil || b == nil {
		return false
	}
	return reflect.ValueOf(a).UnsafePointer() == reflect.ValueOf(b).UnsafePointer()
}

// withoutMarks returns outputs without marks, for recording.
func withoutMarks(outputs map[string]any) map[string]any {
	return loadcontents.StripUnavailableMap(outputs)
}

// inheritedContentsInputs returns, for a child submission, the inputs its
// parent step listed: loadContents applied to them in the parent, so the
// child applies it to its workflow inputs of the same name.
func (l *Loop) inheritedContentsInputs(ctx context.Context, sub *model.Submission) []string {
	if sub.ParentTaskID == "" {
		return nil
	}
	t, err := l.store.GetTask(ctx, sub.ParentTaskID)
	if err != nil || t == nil || t.RuntimeHints == nil {
		return nil
	}
	return t.RuntimeHints.LoadContentsInputs
}
