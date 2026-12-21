// Package tokencheck is the submit-time fast-fail of the provider-token policy,
// shared by the REST handler and the web UI so both refuse the same
// submissions. Dispatch in the scheduler stays authoritative.
package tokencheck

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/internal/toolhash"
	"github.com/me/gowe/internal/toolmerge"
	"github.com/me/gowe/pkg/cwl"
	"github.com/me/gowe/pkg/model"
	"github.com/me/gowe/pkg/staging"
)

// Error codes of the check.
const (
	// ErrToolNotBlessed: a step's tool requests the user's token but no
	// active blessing covers its exact post-merge content (or its worker group).
	ErrToolNotBlessed model.ErrorCode = "TOOL_NOT_BLESSED"
	// ErrTokenToolOverrideRefused: the submission tries to alter a
	// token-requesting tool (job cwl:requirements, step-level image settings).
	ErrTokenToolOverrideRefused model.ErrorCode = "TOKEN_TOOL_OVERRIDE_REFUSED"
)

// Checker evaluates submissions against the blessing policy.
type Checker struct {
	Parser *parser.Parser
	Store  store.Store
	Logger *slog.Logger
	// Dev downgrades an unblessed request from a refusal to a warning
	// (--token-blessing=dev).
	Dev bool
}

// tokenFinding is one step whose tool requests the token.
type tokenFinding struct {
	step      string // path, e.g. "cga/annotate"
	tool      string
	hash      string
	inherited []string
	reason    string // human text for this finding
}

func (f tokenFinding) detail() model.FieldError {
	msg := fmt.Sprintf("step %q (tool %q, tool_hash %s): %s", f.step, f.tool, f.hash, f.reason)
	if len(f.inherited) > 0 {
		msg += fmt.Sprintf(" [inherited_non_benign: %s]", strings.Join(f.inherited, ", "))
	}
	return model.FieldError{Field: f.step, Path: f.hash, Message: msg}
}

// Check is the submit-time fast-fail of the provider-token policy
// (dispatch in the scheduler stays authoritative). For every step, recursing
// into sub-workflows on the CHILD's raw CWL exactly as the scheduler builds it
// (toolmerge.ChildGraphForStep), whose tool requests the token it:
//
//   - refuses job cwl:requirements and step-level image settings
//     (DockerRequirement or gowe:Execution.docker_image under requirements OR
//     hints): TOKEN_TOOL_OVERRIDE_REFUSED;
//   - computes the digest the scheduler will compute (DigestForStep with the
//     ACTUAL job cwl:requirements) and requires an active blessing that
//     allows the effective worker group: TOOL_NOT_BLESSED. In dev mode an
//     unblessed tool is accepted and returned as a warning instead.
//
// Nested steps get nil job requirements: createChildSubmission passes the
// proxy task's resolved job as the child's inputs, which never carries the
// parent submission's cwl:requirements, so nothing from the top-level job can
// reach a nested step at dispatch. Refusing top-level cwl:requirements only
// for top-level token steps keeps dry run and dispatch identical.
//
// Before any of that, a service workflow (model.ValidateServiceWorkflow)
// whose inputs hold the key cwl:requirements at all is refused (see
// ServiceJobRequirements), and so is a cwl:requirements entry of class
// gowe:Image for any workflow (see JobImageRequirement), and one of class
// gowe:ResourceData that holds a fetch entry or comes with a workflow whose
// tools have one (see jobResourceDataRequirement). A workflow whose
// image reference the parser
// refuses (parser.ErrInvalidContainerImage, e.g. stored before that rule)
// is refused with that reason (a validation error, HTTP 400).
//
// It returns a non-nil APIError to reject the submission, and warnings to
// attach to the accepted response.
func (c *Checker) Check(ctx context.Context, wf *model.Workflow, inputs map[string]any, labels map[string]string, hasUserToken bool) (*model.APIError, []model.FieldError) {
	if apiErr := ServiceJobRequirements(wf, inputs); apiErr != nil {
		return apiErr, nil
	}
	if apiErr := JobImageRequirement(inputs); apiErr != nil {
		return apiErr, nil
	}
	if apiErr := c.jobResourceDataRequirement(wf, inputs); apiErr != nil {
		return apiErr, nil
	}
	if wf == nil || wf.RawCWL == "" {
		return nil, nil
	}
	var overrides, unblessed, invalid []tokenFinding
	var warnings []model.FieldError
	var imageErr error // first ToModel refusal of an image reference or a fetch dataset

	jobReqs, _ := inputs["cwl:requirements"].([]any)
	jobReqsPresent := inputs["cwl:requirements"] != nil
	if l, ok := inputs["cwl:requirements"].([]any); ok && len(l) == 0 {
		jobReqsPresent = false // an empty list overrides nothing
	}

	var walk func(raw, prefix string, depth int)
	walk = func(raw, prefix string, depth int) {
		graph, err := c.Parser.ParseGraph([]byte(raw))
		if err != nil || graph.Workflow == nil {
			c.Logger.Debug("token check: cannot parse CWL; dispatch will decide", "prefix", prefix, "error", err)
			return
		}
		// Merged step hints (tool + step, field-wise) give the effective worker group.
		groups := map[string]string{}
		mw, err := c.Parser.ToModel(graph, "token-check")
		switch {
		case err == nil:
			for _, st := range mw.Steps {
				if st.Hints != nil {
					groups[st.ID] = st.Hints.WorkerGroup
				}
			}
		case errors.Is(err, parser.ErrInvalidContainerImage), errors.Is(err, parser.ErrInvalidResourceData):
			// A workflow stored before the image rules: refused below
			// rather than checked with default worker groups.
			if imageErr == nil {
				imageErr = err
			}
			return
		}

		ids := make([]string, 0, len(graph.Workflow.Steps))
		for id := range graph.Workflow.Steps {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			step := graph.Workflow.Steps[id]
			path := prefix + id
			runID := strings.TrimPrefix(step.Run, "#")

			if _, isSub := graph.SubWorkflows[runID]; isSub {
				child, err := toolmerge.ChildGraphForStep(raw, id)
				if err != nil {
					c.Logger.Debug("token check: cannot build child root", "step", path, "error", err)
					continue
				}
				walk(child, path+"/", depth+1)
				continue
			}
			if !hasCommandLineTool(graph, runID) {
				continue
			}

			var reqs []any
			if depth == 0 {
				reqs = jobReqs
			}
			res, err := toolhash.DigestForStep(raw, id, reqs)
			if err != nil {
				c.Logger.Debug("token check: cannot digest step", "step", path, "error", err)
				continue
			}
			if !toolhash.ToolRequestsToken(res.Tool) {
				continue
			}
			f := tokenFinding{step: path, tool: res.ToolID, hash: res.Hash, inherited: res.Inherited}

			if !hasUserToken {
				o := f
				o.reason = "requests the user's token but this submission carries none (anonymous or token-less authentication); authenticate with a provider token"
				invalid = append(invalid, o)
			}
			if res.ImageRef == "" {
				o := f
				o.reason = "requests the user's token but declares no container image (DockerRequirement.dockerPull); only tools in a pinned image can be blessed"
				invalid = append(invalid, o)
			}

			if depth == 0 && jobReqsPresent {
				o := f
				o.reason = "job-level cwl:requirements are not allowed with a token-requesting step"
				overrides = append(overrides, o)
			}
			if what := stepImageSettings(step); len(what) > 0 {
				o := f
				o.reason = "step-level image settings are not allowed on a token-requesting step (" + strings.Join(what, ", ") + ")"
				overrides = append(overrides, o)
			}

			b, err := c.Store.GetActiveToolBlessingByHash(ctx, res.Hash)
			if err != nil {
				c.Logger.Error("token check: blessing lookup failed", "step", path, "error", err)
				f.reason = "could not look up the blessing: " + err.Error()
				unblessed = append(unblessed, f)
				continue
			}
			switch {
			case b == nil && c.Dev:
				w := f
				w.reason = "requests the user's token and is NOT blessed; accepted because the server runs with --token-blessing=dev"
				warnings = append(warnings, w.detail())
			case b == nil:
				f.reason = "requests the user's token but is not blessed (ask an administrator to run `gowe admin bless`)"
				if len(f.inherited) > 0 {
					f.reason = fmt.Sprintf("the registered tool may be blessed, but this workflow adds %s to it, which changes the blessed content; blessed tools must declare their own requirements",
						strings.Join(f.inherited, ", "))
				}
				unblessed = append(unblessed, f)
			default:
				group := groups[id]
				if group == "" {
					group = labels["worker_group"]
				}
				if group == "" {
					group = "default"
				}
				if !b.AllowsGroup(group) {
					f.reason = fmt.Sprintf("is blessed (%s) but not for worker group %q (allowed: %s)", b.ID, group, strings.Join(b.WorkerGroups, ", "))
					unblessed = append(unblessed, f)
				}
			}
		}
	}
	walk(wf.RawCWL, "", 0)

	if imageErr != nil {
		msg := "submission refused: " + imageErr.Error()
		return model.NewValidationError(msg, model.FieldError{Field: "workflow", Message: msg}), nil
	}

	if len(invalid) > 0 {
		details := make([]model.FieldError, len(invalid))
		for i, f := range invalid {
			details[i] = f.detail()
		}
		return model.NewValidationError("submission refused: "+details[0].Message, details...), nil
	}
	if len(overrides) > 0 {
		details := make([]model.FieldError, len(overrides))
		for i, f := range overrides {
			details[i] = f.detail()
		}
		return &model.APIError{
			Code:    ErrTokenToolOverrideRefused,
			Message: "submission refused: " + details[0].Message,
			Details: details,
		}, nil
	}
	if len(unblessed) > 0 {
		details := make([]model.FieldError, len(unblessed))
		for i, f := range unblessed {
			details[i] = f.detail()
		}
		return &model.APIError{
			Code:    ErrToolNotBlessed,
			Message: "submission refused: " + details[0].Message,
			Details: details,
		}, nil
	}
	return nil, warnings
}

// ServiceJobRequirementsRefused is the message of ServiceJobRequirements.
const ServiceJobRequirementsRefused = "cwl:requirements is not accepted for a service workflow"

// ServiceJobRequirements refuses (a validation error, HTTP 400) the
// submission of a service workflow whose inputs contain the key
// cwl:requirements, whatever its value: a service's image and environment are
// fixed by its registration. nil for any other workflow or inputs.
func ServiceJobRequirements(wf *model.Workflow, inputs map[string]any) *model.APIError {
	if _, present := inputs["cwl:requirements"]; !present {
		return nil
	}
	if _, isService, _ := model.ValidateServiceWorkflow(wf); !isService {
		return nil
	}
	return model.NewValidationError(ServiceJobRequirementsRefused,
		model.FieldError{Field: "inputs.cwl:requirements", Message: ServiceJobRequirementsRefused})
}

// JobImageRequirementRefused is the message of JobImageRequirement.
const JobImageRequirementRefused = "cwl:requirements may not contain gowe:Image: a Shock image is pinned only by the tool document"

// JobImageRequirement refuses (a validation error, HTTP 400) a submission
// whose cwl:requirements list holds an entry of class gowe:Image (the
// literal class, the only one the job merge and the parser match): the pin
// of a Shock image is part of the registered tool, never of a job. The
// scheduler's check of the merged tool at dispatch stays the backstop. nil
// otherwise.
func JobImageRequirement(inputs map[string]any) *model.APIError {
	reqs, _ := inputs["cwl:requirements"].([]any)
	for _, r := range reqs {
		if m, ok := r.(map[string]any); ok && m["class"] == "gowe:Image" {
			return model.NewValidationError(JobImageRequirementRefused,
				model.FieldError{Field: "inputs.cwl:requirements", Message: JobImageRequirementRefused})
		}
	}
	return nil
}

// JobResourceDataRequirementRefused is the message of
// jobResourceDataRequirement.
const JobResourceDataRequirementRefused = "cwl:requirements may not contain gowe:ResourceData with a fetch dataset, nor gowe:ResourceData for a workflow whose tools have one: a fetch dataset is declared only by the tool document"

// jobResourceDataRequirement refuses (a validation error, HTTP 400) a
// submission whose cwl:requirements list holds an entry of class
// gowe:ResourceData (the literal class, the only one the job merge and the
// parser match) that has a fetch entry (mode: fetch), or that comes with a
// workflow any of whose CommandLineTools (at any depth) declares one: the
// job merge would replace the tool's datasets. The scheduler's comparison
// of the merged tool with the registered one at dispatch stays the
// backstop. nil otherwise, also when the workflow's CWL cannot be parsed
// (dispatch decides).
func (c *Checker) jobResourceDataRequirement(wf *model.Workflow, inputs map[string]any) *model.APIError {
	reqs, _ := inputs["cwl:requirements"].([]any)
	found := false
	for _, r := range reqs {
		m, ok := r.(map[string]any)
		if !ok || m["class"] != "gowe:ResourceData" {
			continue
		}
		found = true
		list, _ := m["datasets"].([]any)
		for _, d := range list {
			if dm, ok := d.(map[string]any); ok && parser.IsFetchDatasetEntry(dm) {
				return jobResourceDataRefusal()
			}
		}
	}
	if !found || wf == nil || wf.RawCWL == "" || c.Parser == nil {
		return nil
	}
	if graph, err := c.Parser.ParseGraph([]byte(wf.RawCWL)); err == nil && parser.GraphHasFetchEntry(graph) {
		return jobResourceDataRefusal()
	}
	return nil
}

func jobResourceDataRefusal() *model.APIError {
	return model.NewValidationError(JobResourceDataRequirementRefused,
		model.FieldError{Field: "inputs.cwl:requirements", Message: JobResourceDataRequirementRefused})
}

// ServiceFetchDataset refuses (a validation error, HTTP 400,
// model.ServiceFetchDatasetRefused) the submission of a service workflow
// (model.ValidateServiceWorkflow) by a service identity (serviceIdentity)
// whose service step's tool (as the scheduler merges it, without job
// requirements) declares a fetch dataset, with or without a storage_token:
// a service identity's storage credential only fetches the service's Shock
// container image. The scheduler refuses it again at dispatch
// (authoritative). nil for any other submission, a user's service included.
func ServiceFetchDataset(wf *model.Workflow, serviceIdentity bool) *model.APIError {
	if !serviceIdentity {
		return nil
	}
	if _, isService, _ := model.ValidateServiceWorkflow(wf); !isService {
		return nil
	}
	if wf == nil || wf.RawCWL == "" || len(wf.Steps) != 1 {
		return nil
	}
	res, err := toolhash.DigestForStep(wf.RawCWL, wf.Steps[0].ID, nil)
	if err != nil || res == nil || !parser.ToolHasFetchEntry(res.Tool) {
		return nil
	}
	return model.NewValidationError(model.ServiceFetchDatasetRefused,
		model.FieldError{Field: "workflow_id", Message: model.ServiceFetchDatasetRefused})
}

// ServiceStorageToken refuses (a validation error, HTTP 400,
// model.ServiceStorageCredentialRefused) the submission of a service
// workflow (model.ValidateServiceWorkflow) with a storage_token unless the
// service step's tool (as the scheduler merges it, without job
// requirements: a service accepts none) runs a container image stored as a
// Shock node whose host is storageHost (normalised by the caller): a
// service's storage credential only fetches that image. The scheduler and
// the worker check it again. nil without a storage token or for any other
// workflow.
func ServiceStorageToken(wf *model.Workflow, hasStorageToken bool, storageHost string) *model.APIError {
	if !hasStorageToken {
		return nil
	}
	if _, isService, _ := model.ValidateServiceWorkflow(wf); !isService {
		return nil
	}
	if host := serviceImageHost(wf); host != "" && staging.SameShockHost(host, storageHost) {
		return nil
	}
	return model.NewValidationError(model.ServiceStorageCredentialRefused,
		model.FieldError{Field: "storage_token", Message: model.ServiceStorageCredentialRefused})
}

// serviceImageHost returns the Shock host of the container image of the
// one step of a service workflow, from its stored CWL (the tool as the
// scheduler builds it at dispatch), or "" when there is none or it cannot
// be read.
func serviceImageHost(wf *model.Workflow) string {
	if wf == nil || wf.RawCWL == "" || len(wf.Steps) != 1 {
		return ""
	}
	res, err := toolhash.DigestForStep(wf.RawCWL, wf.Steps[0].ID, nil)
	if err != nil || res == nil {
		return ""
	}
	spec, err := parser.ImageSpecFromTool(res.Tool)
	if err != nil || spec == nil {
		return ""
	}
	return spec.Host
}

// ServiceShockStaging refuses (a validation error, HTTP 400,
// model.ServiceShockStagingRefused) the submission of a service workflow by
// a service identity (serviceIdentity) whose inputs hold a shock://
// location or path (any letter case, at any depth) or whose output
// destination is shock://, with or without a storage_token: a service
// never stages through Shock with a service identity's credential (it
// fetches only its Shock image with it). The scheduler and the worker check
// it again. nil for any other submission.
func ServiceShockStaging(wf *model.Workflow, inputs map[string]any, outputDestination string, serviceIdentity bool) *model.APIError {
	if !serviceIdentity {
		return nil
	}
	if _, isService, _ := model.ValidateServiceWorkflow(wf); !isService {
		return nil
	}
	field := ""
	switch {
	case staging.IsShockLocation(outputDestination):
		field = "output_destination"
	case model.JobHasShockLocation(map[string]any(inputs)):
		field = "inputs"
	default:
		return nil
	}
	return model.NewValidationError(model.ServiceShockStagingRefused,
		model.FieldError{Field: field, Message: model.ServiceShockStagingRefused})
}

// ServiceShockImage refuses (a validation error, HTTP 400,
// model.ServiceShockImageRefused) the submission of a service workflow by a
// service identity (serviceIdentity) whose tool's container image is a
// Shock node when no storage_token came with it: a service identity has no
// other credential to fetch the image. The scheduler refuses it again at
// dispatch (authoritative). nil for any other submission, a user's service
// included (its own token fetches the image).
func ServiceShockImage(wf *model.Workflow, hasStorageToken, serviceIdentity bool) *model.APIError {
	if hasStorageToken || !serviceIdentity {
		return nil
	}
	if _, isService, _ := model.ValidateServiceWorkflow(wf); !isService {
		return nil
	}
	if serviceImageHost(wf) == "" {
		return nil
	}
	return model.NewValidationError(model.ServiceShockImageRefused,
		model.FieldError{Field: "storage_token", Message: model.ServiceShockImageRefused})
}

func hasCommandLineTool(graph *cwl.GraphDocument, id string) bool {
	for tid := range graph.Tools {
		if strings.TrimPrefix(tid, "#") == id || tid == id {
			return true
		}
	}
	return false
}

// stepImageSettings lists step-level image overrides: a DockerRequirement or
// gowe:Execution.docker_image under the step's requirements or hints.
func stepImageSettings(step cwl.Step) []string {
	var out []string
	for _, sect := range []struct {
		name string
		m    map[string]any
	}{{"requirements", step.Requirements}, {"hints", step.Hints}} {
		for class, body := range sect.m {
			if class == "DockerRequirement" {
				out = append(out, "DockerRequirement under "+sect.name)
			}
			if toolhash.IsExecutionClass(class) {
				if m, ok := body.(map[string]any); ok {
					if v, _ := m["docker_image"].(string); v != "" {
						out = append(out, "gowe:Execution.docker_image under "+sect.name)
					}
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// UnblessedToolWarnings returns registration-time warnings for tools in a
// freshly parsed document that request the token but have no active blessing.
// Non-fatal: blessing is checked again at submit and at dispatch.
func (c *Checker) UnblessedToolWarnings(ctx context.Context, rawCWL string) []string {
	ids, err := toolhash.ToolIDs(rawCWL)
	if err != nil {
		return nil
	}
	var out []string
	for _, id := range ids {
		res, err := toolhash.DigestStandalone(rawCWL, id)
		if err != nil || !toolhash.ToolRequestsToken(res.Tool) {
			continue
		}
		b, err := c.Store.GetActiveToolBlessingByHash(ctx, res.Hash)
		if err == nil && b != nil {
			continue
		}
		out = append(out, fmt.Sprintf("tool %q requests the user's token but is not blessed (tool_hash %s); submissions of workflows using it will be refused until an administrator blesses it",
			id, res.Hash))
	}
	return out
}
