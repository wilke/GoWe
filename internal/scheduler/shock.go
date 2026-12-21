package scheduler

import (
	"fmt"
	"strings"
	"time"

	"github.com/me/gowe/pkg/model"
)

// Shock staging (shock://): a worker stages a task's Shock inputs and
// uploads its outputs to a shock:// output destination with the task's
// credential (the submitter's token, attached by addUserToken).

// shockTokenMargin is how long the submission's token must still be valid
// when a task that stages through Shock is (re)dispatched.
const shockTokenMargin = time.Hour

// isShockLocation reports whether loc has the shock scheme (any letter case).
func isShockLocation(loc string) bool {
	return strings.HasPrefix(strings.ToLower(loc), "shock://")
}

// taskUsesShock reports whether a task has a shock:// location in its job,
// its submission a shock:// output destination, or its tool a container
// image stored as a Shock node (RuntimeHints.Image) or a fetch dataset (both
// fetched by the worker with the task's credential).
func taskUsesShock(task *model.Task, sub *model.Submission) bool {
	if sub != nil && isShockLocation(sub.OutputDestination) {
		return true
	}
	if hasShockArtifacts(task) {
		return true
	}
	found := false
	walkLocations(task.Job, func(loc string) {
		if isShockLocation(loc) {
			found = true
		}
	})
	return found
}

// checkTokenLifetime fails a task that got the submitter's token (dispatch,
// scatter, retry, UI requeue) when the token has expired, and a worker task
// that stages through Shock when the token expires within shockTokenMargin.
// Submissions without a known expiry are not checked.
func checkTokenLifetime(task *model.Task, sub *model.Submission, now time.Time) error {
	h := task.RuntimeHints
	if h == nil || h.StagerOverrides == nil || h.StagerOverrides.HTTPCredential == nil || sub.TokenExpiry.IsZero() {
		return nil
	}
	expiry := sub.TokenExpiry.Format(time.RFC3339)
	if now.After(sub.TokenExpiry) {
		return fmt.Errorf("submission token expired at %s", expiry)
	}
	if task.ExecutorType == model.ExecutorTypeWorker && taskUsesShock(task, sub) && sub.TokenExpiry.Before(now.Add(shockTokenMargin)) {
		return fmt.Errorf("submission token expires at %s, less than 1 hour from now: a task that stages through Shock needs it for at least that long; submit again with a fresh token", expiry)
	}
	return nil
}

// setOutputExpiration marks the outputs of a worker task under a shock://
// output destination: RuntimeHints.OutputExpiration is the server's
// --shock-intermediate-expiration when the outputs are intermediate
// (outputsAreIntermediate), else empty (final outputs never expire). Every
// other task carries none.
func (l *Loop) setOutputExpiration(task *model.Task, step *model.Step, wf *model.Workflow, sub *model.Submission) {
	task.RuntimeHints.OutputExpiration = ""
	if task.ExecutorType != model.ExecutorTypeWorker || !isShockLocation(sub.OutputDestination) ||
		l.config.ShockIntermediateExpiration == "" {
		return
	}
	if l.outputsAreIntermediate(step, wf, sub) {
		task.RuntimeHints.OutputExpiration = l.config.ShockIntermediateExpiration
	}
}

// outputsAreIntermediate reports whether no workflow output can point at
// the outputs of step's tasks. Only when all of these hold (anything else,
// any doubt included, means final):
//  1. the step is not the step of any workflow output source;
//  2. every step that consumes one of its outputs is a CommandLineTool
//     (not an ExpressionTool, not a sub-workflow step) certain to run on the
//     worker executor whatever workers are online (consumerSurelyWorker),
//     so no other executor passes the location on;
//  3. the submission is a root (a child's outputs become its parent's).
func (l *Loop) outputsAreIntermediate(step *model.Step, wf *model.Workflow, sub *model.Submission) bool {
	if step == nil || wf == nil || sub.ParentTaskID != "" {
		return false
	}
	prefix := step.ID + "/"
	fromStep := func(src string) bool {
		return strings.HasPrefix(strings.TrimPrefix(src, "#"), prefix)
	}
	for _, out := range wf.Outputs {
		if fromStep(out.OutputSource) {
			return false
		}
		for _, src := range out.OutputSources {
			if fromStep(src) {
				return false
			}
		}
	}
	for i := range wf.Steps {
		consumer := &wf.Steps[i]
		consumes := false
		for _, in := range consumer.In {
			for _, src := range in.Sources {
				consumes = consumes || fromStep(src)
			}
			for _, src := range strings.Split(in.Source, ",") {
				consumes = consumes || fromStep(strings.TrimSpace(src))
			}
		}
		if !consumes {
			continue
		}
		if consumer.ToolInline == nil || consumer.ToolInline.Class != "CommandLineTool" || !l.consumerSurelyWorker(consumer) {
			return false
		}
	}
	return true
}

// consumerSurelyWorker reports whether step runs on the worker executor
// whatever workers are online when it is dispatched: the server forces the
// worker executor, or the step's gowe:Execution hint pins it (executor:
// worker), or no executor hint routes the step and the server's default
// executor is worker. A DockerRequirement step that determineExecutorType
// merely auto-promotes is not certain (with no worker online it runs
// elsewhere), and neither is a step with only a worker_group (the group
// does not choose the executor).
func (l *Loop) consumerSurelyWorker(step *model.Step) bool {
	if l.config.ForceExecutor != "" {
		return model.ExecutorType(l.config.ForceExecutor) == model.ExecutorTypeWorker
	}
	if h := step.Hints; h != nil && h.ExecutorType != "" && h.ExecutorType != model.ExecutorTypeContainer {
		return h.ExecutorType == model.ExecutorTypeWorker
	}
	return model.ExecutorType(l.config.DefaultExecutor) == model.ExecutorTypeWorker
}
