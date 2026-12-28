package ui

import (
	"context"
	"time"

	"github.com/me/gowe/pkg/model"
)

// fakeGroupAdmin is a GroupAdmin answering fixed data, so the worker group
// templates can be rendered in this package (the real implementation, and
// the tests of who may do what, are in internal/server, which this package
// cannot import). RemoveGroupWorker refuses, to render an operation error.
type fakeGroupAdmin struct{}

var _ GroupAdmin = fakeGroupAdmin{}

var fakeGroupTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func fakeGroupRule() *model.WorkerGroupPolicy {
	return &model.WorkerGroupPolicy{
		Group: "g", Users: []string{"alice", "svc/robot"}, Managers: []string{"mgr"}, Admins: true,
		UpdatedBy: "admin", CreatedAt: fakeGroupTime, UpdatedAt: fakeGroupTime,
	}
}

func fakeGroupKey() *model.WorkerKey {
	exp := fakeGroupTime.Add(24 * time.Hour)
	return &model.WorkerKey{
		ID: "wk_fake", Label: "node-1", KeyPrefix: "gwk_abcdef", Groups: []string{"g"},
		Description: "fake key", CreatedBy: "mgr", CreatedAt: fakeGroupTime, ExpiresAt: &exp,
	}
}

func (fakeGroupAdmin) ListRules(_ context.Context, actor GroupActor) (*RuleList, error) {
	return &RuleList{DefaultDeny: true, DefaultDenyKnown: actor.IsAdmin, Rules: []*model.WorkerGroupPolicy{fakeGroupRule()}}, nil
}

func (fakeGroupAdmin) GetRule(context.Context, GroupActor, string) (*model.WorkerGroupPolicy, error) {
	return fakeGroupRule(), nil
}

func (fakeGroupAdmin) PutRule(context.Context, GroupActor, string, PutRuleInput) (*PutRuleResult, error) {
	ids := []string{"wk_fake"}
	return &PutRuleResult{Rule: fakeGroupRule(), GroupKeyIDs: &ids}, nil
}

func (fakeGroupAdmin) DeleteRule(_ context.Context, _ GroupActor, group string) (*DeleteRuleResult, error) {
	ids := []string{"wk_fake"}
	return &DeleteRuleResult{Group: group, GroupKeyIDs: &ids}, nil
}

func (fakeGroupAdmin) SetDefaultDeny(context.Context, GroupActor, bool) error { return nil }

func (fakeGroupAdmin) AddGroupUser(context.Context, GroupActor, string, string) (*model.WorkerGroupPolicy, error) {
	return fakeGroupRule(), nil
}

func (fakeGroupAdmin) RemoveGroupUser(context.Context, GroupActor, string, string) (*model.WorkerGroupPolicy, error) {
	return fakeGroupRule(), nil
}

func (fakeGroupAdmin) ListGroupKeys(context.Context, GroupActor, string) ([]*model.WorkerKey, error) {
	return []*model.WorkerKey{fakeGroupKey()}, nil
}

func (fakeGroupAdmin) CreateGroupKey(context.Context, GroupActor, string, GroupKeyInput) (*CreatedGroupKey, error) {
	return &CreatedGroupKey{Key: fakeGroupKey(), Raw: "gwk_fake-raw-secret"}, nil
}

func (fakeGroupAdmin) RevokeGroupKey(context.Context, GroupActor, string, string) error { return nil }

// ListServices answers two services (a ready one with an endpoint and GPUs,
// an ended one with a reason and a GPU share) to every signed-in actor, and refuses no user.
// The ready one's group is "g-admin" for a server admin, to show that the
// page passes the live role.
func (fakeGroupAdmin) ListServices(_ context.Context, actor GroupActor, q ServiceQuery) ([]model.ServiceListEntry, error) {
	if actor.Username == "" {
		return nil, &GroupError{Kind: GroupErrUnauthorized, Message: "authentication required"}
	}
	cores, ram, gpus := 8, int64(32768), 2
	ready := fakeGroupTime.Add(time.Minute)
	group := "g"
	if actor.IsAdmin {
		group = "g-admin"
	}
	out := []model.ServiceListEntry{{
		SubmissionID: "sub_svc", TaskID: "task_svc", WorkflowID: "wf_svc", WorkflowName: "llm-service",
		Owner: actor.Username, WorkerGroup: group, TaskState: model.TaskStateRunning, ServiceState: model.ServiceStateReady,
		Host: "node1.example", Port: 20000, Scheme: "http", URL: "http://node1.example:20000",
		GPUs: []model.ServiceGPU{{UUID: "GPU-a", Index: 3}, {UUID: "GPU-b", Index: 5}}, WorkerID: "wrk_on", WorkerName: "on-node",
		ChargedCores: &cores, ChargedRamMB: &ram, ChargedGPUs: &gpus, QueuedSince: fakeGroupTime, ReadyAt: &ready,
	}}
	if q.IncludeEnded {
		out = append(out, model.ServiceListEntry{
			SubmissionID: "sub_old", TaskID: "task_old", WorkflowName: "old-service", Owner: actor.Username,
			WorkerGroup: "g", TaskState: model.TaskStateFailed, ServiceState: model.ServiceStateStopped,
			QueuedSince: fakeGroupTime, EndedAt: &ready, Reason: "exit code 1: <boom>",
			GPUs: []model.ServiceGPU{{UUID: "GPU-c", Index: 7, MemBudgetMB: 8192}},
		})
	}
	return out, nil
}

func (fakeGroupAdmin) ListGroupWorkers(context.Context, GroupActor, string) ([]GroupWorker, error) {
	return []GroupWorker{
		{ID: "wrk_off", Name: "off-node", Hostname: "off.example", PeerAddr: "192.0.2.7", State: model.WorkerStateOffline,
			LastSeen: fakeGroupTime, RegisteredAt: fakeGroupTime, Version: "v1", Runtime: model.RuntimeNone, Removable: true},
		{ID: "wrk_on", Name: "on-node", Hostname: "on.example", PeerAddr: "192.0.2.8", State: model.WorkerStateOnline,
			LastSeen: time.Now().UTC(), RegisteredAt: fakeGroupTime, Version: "v1", Runtime: model.RuntimeNone, KeyID: "wk_fake"},
	}, nil
}

func (fakeGroupAdmin) MayChangeWorkflow(context.Context, GroupActor, *model.Workflow) error {
	return nil
}

// SetSubmissionPriority accepts any admin's change (the rule is tested in
// internal/server).
func (fakeGroupAdmin) SetSubmissionPriority(_ context.Context, actor GroupActor, id string, priority int) (*SubmissionPriorityChange, error) {
	if !actor.IsAdmin {
		return nil, &GroupError{Kind: GroupErrForbidden, Message: "admin access required"}
	}
	return &SubmissionPriorityChange{SubmissionID: id, Priority: priority}, nil
}

// QueueStatus and SetQueuePause answer an admin only (the rule is tested in
// internal/server).
func (fakeGroupAdmin) QueueStatus(_ context.Context, actor GroupActor) (*model.QueueStatus, error) {
	if !actor.IsAdmin {
		return nil, &GroupError{Kind: GroupErrForbidden, Message: "admin access required"}
	}
	return &model.QueueStatus{}, nil
}

func (g fakeGroupAdmin) SetQueuePause(ctx context.Context, actor GroupActor, _ model.QueuePauseRequest) (*model.QueueStatus, error) {
	return g.QueueStatus(ctx, actor)
}

func (fakeGroupAdmin) RemoveGroupWorker(_ context.Context, _ GroupActor, _ string, id string) error {
	return &GroupError{Kind: GroupErrConflict, Message: "worker " + id + " is online: stop it first"}
}

// ListActiveTasks answers one RUNNING task of the actor's own (on worker
// "on-node") and one QUEUED task to every signed-in actor; a real filter is
// in storeTasksGroupAdmin (tasks_test.go).
func (fakeGroupAdmin) ListActiveTasks(_ context.Context, actor GroupActor, q ActiveTaskQuery) (*model.ActiveTaskList, error) {
	if actor.Username == "" {
		return nil, &GroupError{Kind: GroupErrUnauthorized, Message: "authentication required"}
	}
	started := time.Now().UTC().Add(-90 * time.Second)
	out := &model.ActiveTaskList{
		Counts: map[model.TaskState]int{model.TaskStateRunning: 1, model.TaskStateQueued: 1},
	}
	if q.State != model.ActiveTaskFilterQueued {
		out.Tasks = append(out.Tasks, model.ActiveTaskEntry{
			TaskID: "task_run", SubmissionID: "sub_run", StepID: "fold", ScatterIndex: -1, State: model.TaskStateRunning,
			ExecutorType: model.ExecutorTypeWorker, WorkerGroup: "g", CreatedAt: fakeGroupTime, StartedAt: &started,
			Owner: actor.Username, WorkflowName: "fold-wf", WorkerName: "on-node",
		})
	}
	if q.State != model.ActiveTaskFilterRunning {
		out.Tasks = append(out.Tasks, model.ActiveTaskEntry{
			TaskID: "task_wait", SubmissionID: "sub_wait", StepID: "align", ScatterIndex: -1, State: model.TaskStateQueued,
			ExecutorType: model.ExecutorTypeWorker, WorkerGroup: "g", CreatedAt: fakeGroupTime,
			Owner: actor.Username, WorkflowName: "align-wf",
		})
	}
	out.Total = len(out.Tasks)
	return out, nil
}
