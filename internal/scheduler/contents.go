package scheduler

import (
	"context"
	"log/slog"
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
	// secondary holds, by step input, the workflow-level secondaryFiles
	// patterns the server could not apply to the workflow input it is
	// sourced from (ResolveWorkflowSecondaryFiles): listed for the worker.
	secondary []model.SecondaryFilesInput
}

type strippedValue struct {
	v       any
	changed bool
}

// newStepContents decides once per step dispatch which inputs may be left
// to the worker and whether expressions need to look for marks.
func newStepContents(step *model.Step, workflowContents map[string]bool, workflowSecondary []model.SecondaryFilesInput, mergedInputs, job map[string]any) *stepContents {
	sc := &stepContents{eligible: make(map[string]bool)}
	for _, in := range step.In {
		sources := in.Sources
		if len(sources) == 0 && in.Source != "" {
			sources = strings.Split(in.Source, ",")
		}
		for _, src := range sources {
			if strings.Contains(src, "/") {
				continue
			}
			if workflowContents[src] {
				sc.eligible[in.ID] = true
			}
			for _, sf := range workflowSecondary {
				if sf.Input != src {
					continue
				}
				// The workflow input's patterns apply to its own files:
				// only a step input that passes it on unchanged is listed.
				if len(sources) != 1 || in.ValueFrom != "" || in.PickValue != "" || in.LinkMerge != "" {
					slog.Debug("secondaryFiles not left to the worker: the step input is not the workflow input unchanged",
						"step", step.ID, "input", in.ID, "source", src)
					continue
				}
				sf.Input = in.ID
				sc.secondary = append(sc.secondary, sf)
			}
		}
		if in.LoadContents {
			sc.eligible[in.ID] = true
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
//
// When list is set, the secondaryFiles patterns the server could not apply
// to the inputs (sc.secondary) are listed in
// RuntimeHints.SecondaryFilesInputs: the worker resolves them after
// stage-in. The hints are copied first (a scatter template's are shared).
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
	if !list {
		return
	}
	if len(ids) == 0 && len(sc.secondary) == 0 {
		// Only the server's own lists reach the worker.
		if h := task.RuntimeHints; h != nil && (h.LoadContentsInputs != nil || h.SecondaryFilesInputs != nil) {
			task.RuntimeHints = cloneRuntimeHints(h)
			task.RuntimeHints.LoadContentsInputs = nil
			task.RuntimeHints.SecondaryFilesInputs = nil
		}
		return
	}
	sort.Strings(ids)
	task.RuntimeHints = cloneRuntimeHints(task.RuntimeHints)
	task.RuntimeHints.LoadContentsInputs = ids
	task.RuntimeHints.SecondaryFilesInputs = sc.secondary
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

// inheritedSecondaryFiles returns, for a child submission, the
// secondaryFiles patterns its parent step listed (the server could not
// apply them in the parent), by the child's input names.
func (l *Loop) inheritedSecondaryFiles(ctx context.Context, sub *model.Submission) []model.SecondaryFilesInput {
	if sub.ParentTaskID == "" {
		return nil
	}
	t, err := l.store.GetTask(ctx, sub.ParentTaskID)
	if err != nil || t == nil || t.RuntimeHints == nil {
		return nil
	}
	// A child input may be declared differently: record-field entries are
	// not carried into it (their companions are not resolved).
	var out []model.SecondaryFilesInput
	for _, e := range t.RuntimeHints.SecondaryFilesInputs {
		if e.Field != "" {
			l.logger.Debug("secondaryFiles of a record field not passed to the sub-workflow", "input", e.Input, "field", e.Field)
			continue
		}
		out = append(out, e)
	}
	return out
}
