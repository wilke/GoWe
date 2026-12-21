package parser

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/model"
)

// labelsKey is the gowe:Execution key that names the worker labels a tool's
// tasks require.
const labelsKey = "labels"

func labelsErr(format string, args ...any) error {
	return fmt.Errorf("%w: gowe:Execution.labels %s", ErrInvalidExecutionHint, fmt.Sprintf(format, args...))
}

// executionLabels returns the canonical form of the gowe:Execution.labels of
// a hints map, whether the key is present, and an error when its value is not
// a list of valid labels (model.CanonicalLabels).
func executionLabels(hints map[string]any) (string, bool, error) {
	body, ok := executionHintMap(hints)
	if !ok {
		return "", false, nil
	}
	raw, ok := body[labelsKey]
	if !ok {
		return "", false, nil
	}
	list, ok := raw.([]any)
	if !ok {
		if ss, isStrings := raw.([]string); isStrings {
			for _, s := range ss {
				list = append(list, s)
			}
		} else {
			return "", true, labelsErr("must be a list of key=value strings, got %T", raw)
		}
	}
	// An empty list would register as "no labels" while the text names the
	// key, which the dispatch's stale-registration check cannot tell apart.
	if len(list) == 0 {
		return "", true, labelsErr("must name at least one label; omit the key instead")
	}
	labels := make([]string, 0, len(list))
	for _, item := range list {
		s, ok := item.(string)
		if !ok {
			return "", true, labelsErr("must be a list of key=value strings, got an item of type %T", item)
		}
		labels = append(labels, s)
	}
	canonical, err := model.CanonicalLabels(labels)
	if err != nil {
		return "", true, labelsErr("%v", err)
	}
	return canonical, true, nil
}

// checkLabelsExecutor refuses labels together with an executor other than
// worker / container: only a worker takes a task that requires labels.
func checkLabelsExecutor(h *model.StepHints) error {
	if h == nil || h.Labels == "" {
		return nil
	}
	switch h.ExecutorType {
	case "", model.ExecutorTypeWorker, model.ExecutorTypeContainer:
		return nil
	}
	return labelsErr("needs the worker executor; gowe:Execution.executor is %q", h.ExecutorType)
}

// checkLabelsPlacement checks every gowe:Execution.labels of a document at
// any depth (the sub-workflows included), so registration gives the early
// 400 wherever one appears: the value must be a list of valid labels, and
// labels are refused on a Workflow object, on a step that runs a sub-workflow
// or an ExpressionTool (they would be dropped), on an ExpressionTool, and
// together with a gowe:Service (services take no labels). The executor rule
// and the service rule on the merged hints are checked in ToModel.
func checkLabelsPlacement(graph *cwl.GraphDocument) error {
	return checkLabelsPlacementIn(graph, nil, nil)
}

func checkLabelsPlacementIn(graph *cwl.GraphDocument, outerSubs map[string]*cwl.GraphDocument, outerExprs map[string]*cwl.ExpressionTool) error {
	if graph == nil {
		return nil
	}
	subs := maps.Clone(outerSubs)
	if subs == nil {
		subs = map[string]*cwl.GraphDocument{}
	}
	maps.Copy(subs, graph.SubWorkflows)
	exprs := maps.Clone(outerExprs)
	if exprs == nil {
		exprs = map[string]*cwl.ExpressionTool{}
	}
	maps.Copy(exprs, graph.ExpressionTools)

	if wf := graph.Workflow; wf != nil {
		if _, ok, err := executionLabels(wf.Hints); err != nil {
			return fmt.Errorf("workflow %s: %w", wf.ID, err)
		} else if ok {
			return labelsErr("is declared on workflow %s; declare it on the CommandLineTool or its step", wf.ID)
		}
		for _, id := range slices.Sorted(maps.Keys(wf.Steps)) {
			st := wf.Steps[id]
			_, ok, err := executionLabels(st.Hints)
			if err != nil {
				return fmt.Errorf("step %s: %w", id, err)
			}
			if !ok {
				continue
			}
			run := strings.TrimPrefix(st.Run, "#")
			if _, isSub := subs[run]; isSub {
				return labelsErr("is declared on step %s, which runs a sub-workflow; declare it on the CommandLineTool or its step", id)
			}
			if _, isExpr := exprs[run]; isExpr {
				return labelsErr("is declared on step %s, which runs an ExpressionTool; only a CommandLineTool runs on a worker", id)
			}
			if hasServiceHint(st.Hints, st.Requirements) {
				return labelsErr("is declared on service step %s; a gowe:Service takes no labels", id)
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(graph.Tools)) {
		t := graph.Tools[id]
		if t == nil {
			continue
		}
		_, ok, err := executionLabels(t.Hints)
		if err != nil {
			return fmt.Errorf("tool %s: %w", id, err)
		}
		if ok && hasServiceHint(t.Hints, t.Requirements) {
			return labelsErr("is declared on service tool %s; a gowe:Service takes no labels", id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(graph.ExpressionTools)) {
		et := graph.ExpressionTools[id]
		if et == nil {
			continue
		}
		if _, ok, err := executionLabels(et.Hints); err != nil {
			return fmt.Errorf("ExpressionTool %s: %w", id, err)
		} else if ok {
			return labelsErr("is declared on ExpressionTool %s; only a CommandLineTool runs on a worker", id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(graph.SubWorkflows)) {
		if err := checkLabelsPlacementIn(graph.SubWorkflows[id], subs, exprs); err != nil {
			return err
		}
	}
	return nil
}

// RegisteredStepLabels returns the canonical labels the registered text of a
// workflow declares for one of its top-level steps: the step's
// gowe:Execution.labels when it has the key, else those of the
// CommandLineTool it runs (the parser's merge rule). The scheduler compares
// them with the stored step hints to find a workflow registered by a server
// that did not know the key.
func RegisteredStepLabels(graph *cwl.GraphDocument, stepID, toolID string) (string, bool, error) {
	if graph == nil || graph.Workflow == nil {
		return "", false, nil
	}
	if st, ok := graph.Workflow.Steps[stepID]; ok {
		labels, has, err := executionLabels(st.Hints)
		if err != nil || has {
			return labels, has, err
		}
		if toolID == "" {
			toolID = strings.TrimPrefix(st.Run, "#")
		}
	}
	if t, ok := graph.Tools[strings.TrimPrefix(toolID, "#")]; ok && t != nil {
		return executionLabels(t.Hints)
	}
	return "", false, nil
}
