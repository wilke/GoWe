package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/internal/toolmerge"
	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/model"
)

// errServiceInSubWorkflow is the permanent child-creation error for a
// sub-workflow that contains a gowe:Service step.
var errServiceInSubWorkflow = errors.New("a service (gowe:Service) cannot run inside a sub-workflow")

// isSubWorkflow checks if a tool map represents a CWL Workflow (sub-workflow).
func isSubWorkflow(tool map[string]any) bool {
	if tool == nil {
		return false
	}
	class, ok := tool["class"].(string)
	return ok && class == "Workflow"
}

// createChildSubmission creates the child submission paired 1:1 with a
// persisted sub-workflow proxy task. It converts the sub-workflow graph to a
// model.Workflow, stores it (deduplicated by content hash), and creates a
// PENDING submission plus WAITING step instances that flow through the normal
// tick machinery like any other submission.
//
// Idempotent per proxy: if a child already exists for this task (dispatch
// re-entered, or repair raced a slow write), it is returned as-is.
//
// INVARIANT: the workflow dedup below (GetWorkflowByHash + CreateWorkflow) is
// race-free only because every dispatch and repair path runs on the single
// scheduler goroutine — do not call this concurrently. [F10]
func (l *Loop) createChildSubmission(ctx context.Context, parentTask *model.Task,
	subGraph *cwl.GraphDocument, inputs map[string]any, parentSub *model.Submission,
	parentWf *model.Workflow) (*model.Submission, error) {

	existing, err := l.store.GetChildSubmissions(ctx, parentTask.ID)
	if err != nil {
		return nil, fmt.Errorf("check existing child submission: %w", err)
	}
	if len(existing) > 0 {
		return existing[0], nil
	}

	// Convert sub-workflow graph to model.Workflow.
	p := parser.New(l.logger)
	childWf, err := p.ToModel(subGraph, "sub_"+parentTask.StepID)
	if err != nil {
		return nil, fmt.Errorf("convert sub-workflow to model: %w", err)
	}
	// Authoritative gowe:Service rule: the parser refuses a nested service
	// at registration, but a workflow registered before that check (or one
	// that slipped past it) reaches here, where the sub-workflow's steps are
	// top-level and would carry the service. Permanent: every caller fails
	// the proxy (MaxRetries 0) and the step.
	if _, isService, _ := model.ValidateServiceWorkflow(childWf); isService {
		return nil, errServiceInSubWorkflow
	}

	// Build a proper RawCWL for the child that includes the sub-workflow as
	// the main workflow and all tools from the parent graph. Using the parent's
	// RawCWL directly would cause infinite recursion for nested sub-workflows
	// because the parser would find the parent's sub-workflows, not the child's.
	childRawCWL, err := toolmerge.ChildGraphForStep(parentWf.RawCWL, parentTask.StepID)
	if err != nil {
		return nil, fmt.Errorf("build child RawCWL: %w", err)
	}
	childWf.RawCWL = childRawCWL
	childWf.Class = "Workflow"
	childWf.CreatedBy = parentSub.SubmittedBy
	if err := fillChildStepLabels(p, childWf); err != nil {
		return nil, err
	}

	// Compute content hash for deduplication.
	hashInput := childWf.RawCWL + "|" + parentTask.StepID
	hash := sha256.Sum256([]byte(hashInput))
	childWf.ContentHash = hex.EncodeToString(hash[:])

	// Check for existing workflow with same content.
	existingWf, err := l.store.GetWorkflowByHash(ctx, childWf.ContentHash)
	if err != nil {
		return nil, fmt.Errorf("check existing workflow: %w", err)
	}
	// A row stored by a server that ignored gowe:Execution.labels has the
	// same hash but no labels: no hit, a fresh row is stored (the newest row
	// of a hash wins the next lookup), as the registration handler does.
	if existingWf != nil && !model.SameStepLabels(existingWf, childWf) {
		l.logger.Info("child workflow dedup skipped: the stored row has other worker labels than the new parse",
			"id", existingWf.ID, "hash", childWf.ContentHash[:12])
		existingWf = nil
	}
	if existingWf != nil {
		childWf = existingWf
	} else {
		childWf.ID = "wf_" + uuid.New().String()
		if err := l.store.CreateWorkflow(ctx, childWf); err != nil {
			return nil, fmt.Errorf("store child workflow: %w", err)
		}
	}

	// Child labels: a FRESH map per child. Inheriting the parent's map
	// wholesale would leak a grandparent's parent_task into deeper nesting
	// levels — only the routing/debug labels are inherited, and parent_task
	// is always overwritten per level. [F10]
	labels := map[string]string{"parent_task": parentTask.ID}
	for _, key := range []string{"debug", "worker_group"} {
		if v := parentSub.Labels[key]; v != "" {
			labels[key] = v
		}
	}

	// Create child submission. A ws:// OutputDestination is deliberately NOT
	// inherited: every child would otherwise upload its shard of outputs to
	// the same workspace destination, overwrite _gowe_outputs.json, and fail
	// the parent on any upload error. The parent uploads the gathered
	// outputs after fan-in, as today. [F6]
	// A shock:// one IS inherited: there the workers upload every task's
	// outputs to their own node (no shared file, no server post-stage), so a
	// child's tasks must upload too, or the parent's outputs would point at
	// local paths on some worker. All of a child's outputs count as final
	// (outputsAreIntermediate).
	//
	// Secrets/SecretNames/SecretsRetention ARE inherited (unlike
	// OutputDestination): a sub-workflow step's tools may need the same
	// secret_env/inject_secrets/cwltool:Secrets access as any other step, and
	// the child submission is the source of truth its own dispatch reads
	// from (mirrors UserToken below) — the proxy task itself carries none,
	// see createSubworkflowProxyTask. The storage credential (StorageToken)
	// is inherited the same way, with the one host it is bound to
	// (StorageHost).
	now := time.Now().UTC()
	childSub := &model.Submission{
		ID:               "sub_" + uuid.New().String(),
		WorkflowID:       childWf.ID,
		WorkflowName:     childWf.Name,
		State:            model.SubmissionStatePending,
		Inputs:           inputs,
		Outputs:          map[string]any{},
		Labels:           labels,
		SubmittedBy:      parentSub.SubmittedBy,
		ParentTaskID:     parentTask.ID,
		UserToken:        parentSub.UserToken,
		TokenExpiry:      parentSub.TokenExpiry,
		AuthProvider:     parentSub.AuthProvider,
		StorageToken:     parentSub.StorageToken, // like UserToken: same submitter's work
		StorageHost:      parentSub.StorageHost,
		Secrets:          parentSub.Secrets,
		SecretNames:      parentSub.SecretNames,
		SecretsRetention: parentSub.SecretsRetention,
		CreatedAt:        now,
	}
	if isShockLocation(parentSub.OutputDestination) {
		childSub.OutputDestination = parentSub.OutputDestination
	}

	// StepInstances for each child workflow step, persisted with the
	// submission in ONE transaction: a crash mid-creation can never leave a
	// child submission with zero step instances, which the finalize phase
	// would complete as an (empty) success.
	//
	// CreatedAt is staggered by one nanosecond per step: steps are read back
	// ORDER BY created_at, and PostgreSQL returns rows with equal keys in no
	// particular order, so equal timestamps would lose the workflow order.
	steps := make([]*model.StepInstance, 0, len(childWf.Steps))
	for i, step := range childWf.Steps {
		steps = append(steps, &model.StepInstance{
			ID:           "si_" + uuid.New().String(),
			SubmissionID: childSub.ID,
			StepID:       step.ID,
			State:        model.StepStateWaiting,
			Outputs:      map[string]any{},
			CreatedAt:    now.Add(time.Duration(i) * time.Nanosecond),
		})
	}
	if err := l.store.CreateSubmissionWithSteps(ctx, childSub, steps); err != nil {
		return nil, fmt.Errorf("store child submission: %w", err)
	}
	l.cache.invalidateSteps(childSub.ID)

	l.logger.Info("child submission created",
		"child_sub_id", childSub.ID,
		"parent_task_id", parentTask.ID,
		"workflow", childWf.Name,
		"steps", len(childWf.Steps))

	return childSub, nil
}

// subWorkflowMarker returns a tool map that marks the task as a sub-workflow.
func subWorkflowMarker(subWfID string) map[string]any {
	return map[string]any{
		"class": "Workflow",
		"id":    subWfID,
	}
}

// fillChildStepLabels sets the worker labels of every step of a child
// workflow from its RawCWL, with the rule the dispatch's stale-registration
// check (staleLabelsError) reads: ToModel of the sub-workflow's graph sees
// only the tools defined inside it, so a step running a tool of the parent's
// $graph would otherwise lose its gowe:Execution.labels (and fail at
// dispatch as stale).
func fillChildStepLabels(p *parser.Parser, childWf *model.Workflow) error {
	graph, err := p.ParseGraph([]byte(childWf.RawCWL))
	if err != nil {
		return fmt.Errorf("parse child RawCWL: %w", err)
	}
	for i := range childWf.Steps {
		st := &childWf.Steps[i]
		labels, has, err := parser.RegisteredStepLabels(graph, st.ID, st.ToolRef)
		if err != nil {
			return fmt.Errorf("child step %s: %w", st.ID, err)
		}
		if !has {
			continue
		}
		if st.Hints == nil {
			st.Hints = &model.StepHints{}
		}
		st.Hints.Labels = labels
	}
	return nil
}
