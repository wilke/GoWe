package server

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/me/gowe/internal/groupacl"
	"github.com/me/gowe/internal/queuepause"
	"github.com/me/gowe/internal/ui"
	"github.com/me/gowe/pkg/model"
)

// The queue pause operations (#458), used by GET/PUT /api/v1/admin/queue and
// the admin fleet page (ui.GroupAdmin). Server admins only.

// QueueStatus implements ui.GroupAdmin: the pause switches with their last
// change, the paused groups and workers, and the running tasks.
func (s *Server) QueueStatus(ctx context.Context, actor ui.GroupActor) (*model.QueueStatus, error) {
	if e := requireAdminActor(actor); e != nil {
		return nil, e
	}
	out, err := s.queueStatus(ctx)
	if err != nil {
		return nil, s.internalErrFor(actor, "", err)
	}
	return out, nil
}

func (s *Server) queueStatus(ctx context.Context) (*model.QueueStatus, error) {
	settings, err := s.store.ListServerSettings(ctx, queuepause.KeyPrefix)
	if err != nil {
		return nil, err
	}
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		return nil, err
	}
	running, err := s.store.CountRunningTasks(ctx)
	if err != nil {
		return nil, err
	}
	out := &model.QueueStatus{
		Groups:  []model.QueuePausedGroup{},
		Workers: []model.QueuePausedWorker{},
		Running: model.QueueRunning{Total: running.Total, Groups: running.ByGroup, OtherExecutors: running.Other},
	}
	for _, row := range settings {
		at := row.UpdatedAt
		sw := model.QueueSwitch{Paused: row.Value == "true", ChangedBy: row.UpdatedBy, ChangedAt: &at}
		switch group, isGroup := strings.CutPrefix(row.Key, queuepause.GroupKeyPrefix); {
		case row.Key == queuepause.ServerKey:
			out.Server = sw
		case row.Key == queuepause.SubmissionsKey:
			out.Submissions = sw
		case isGroup && sw.Paused:
			out.Groups = append(out.Groups, model.QueuePausedGroup{Group: group, QueueSwitch: sw, Running: running.ByGroup[group]})
		}
	}
	for _, wk := range workers {
		if !wk.Paused {
			continue
		}
		out.Workers = append(out.Workers, model.QueuePausedWorker{
			ID: wk.ID, Name: wk.Name, Group: queuepause.NormalizeGroup(wk.Group), State: wk.State,
			QueueSwitch: model.QueueSwitch{Paused: true, ChangedBy: wk.PausedBy, ChangedAt: wk.PausedAt},
			Running:     running.ByWorker[wk.ID],
		})
	}
	sort.SliceStable(out.Workers, func(i, j int) bool { return out.Workers[i].Name < out.Workers[j].Name })
	return out, nil
}

// SetQueuePause implements ui.GroupAdmin: it sets one switch and returns the
// status read after the change. Logged with the admin. A resume of the server
// or a group is refused (conflict) while no worker is online for it
// (resumeRefusal), unless forced. A switch that is not on is not resumed:
// nothing is checked, written or logged.
func (s *Server) SetQueuePause(ctx context.Context, actor ui.GroupActor, req model.QueuePauseRequest) (*model.QueueStatus, error) {
	if e := requireAdminActor(actor); e != nil {
		return nil, e
	}
	name := req.Name
	key := ""
	switch req.Scope {
	case model.QueueScopeServer, model.QueueScopeSubmissions:
		if name != "" {
			return nil, groupErr(ui.GroupErrInvalid, "scope "+req.Scope+" takes no name")
		}
		key = queuepause.ServerKey
		if req.Scope == model.QueueScopeSubmissions {
			key = queuepause.SubmissionsKey
		}
	case model.QueueScopeGroup:
		if err := groupacl.ValidateGroupName(name); err != nil {
			return nil, groupErr(ui.GroupErrInvalid, err.Error())
		}
		key = queuepause.GroupKey(name)
	case model.QueueScopeWorker:
		if name == "" {
			return nil, groupErr(ui.GroupErrInvalid, "scope worker needs the worker id as name")
		}
	default:
		return nil, groupErr(ui.GroupErrInvalid, "scope must be server, group, worker or submissions")
	}

	wctx, cancel := writeContextFrom(ctx)
	defer cancel()
	changed := true
	if req.Scope == model.QueueScopeWorker {
		found, err := s.store.SetWorkerPaused(wctx, name, req.Paused, actor.Username)
		if err != nil {
			return nil, s.internalErrFor(actor, "", err)
		}
		if !found {
			return nil, groupErr(ui.GroupErrNotFound, model.NewNotFoundError("worker", name).Message)
		}
	} else {
		if !req.Paused {
			value, _, err := s.store.GetServerSetting(wctx, key)
			if err != nil {
				return nil, s.internalErrFor(actor, "", err)
			}
			changed = value == "true"
		}
		if changed && !req.Paused && !req.Force && req.Scope != model.QueueScopeSubmissions {
			workers, err := s.store.ListWorkers(wctx)
			if err != nil {
				return nil, s.internalErrFor(actor, "", err)
			}
			if msg := resumeRefusal(workers, name); msg != "" {
				return nil, groupErr(ui.GroupErrConflict, msg)
			}
		}
		if changed {
			if err := s.store.SetServerSetting(wctx, key, strconv.FormatBool(req.Paused), actor.Username); err != nil {
				return nil, s.internalErrFor(actor, "", err)
			}
		}
	}
	if changed {
		s.logger.Info("queue pause changed", "admin", actor.Username, "scope", req.Scope, "name", name, "paused", req.Paused)
	}

	out, err := s.queueStatus(wctx)
	if err == nil && (req.Scope == model.QueueScopeServer || req.Scope == model.QueueScopeGroup) {
		out.OnlineBatchWorkers, err = s.onlineBatchWorkers(wctx, name)
	}
	if err != nil {
		s.logger.Error("queue pause changed, but its status could not be read", "admin", actor.Username, "error", err)
		return nil, groupErr(ui.GroupErrInternal, "the change was stored, but the queue status could not be read: "+err.Error())
	}
	return out, nil
}

// resumeRefusal says why the server (group "") or group should not be resumed
// yet, "" when it may: without a batch worker online anywhere the scheduler
// no longer sends container steps to the workers, and a group without any
// online worker runs nothing. Paused workers count as online.
func resumeRefusal(workers []*model.Worker, group string) string {
	const force = ` Start the workers first, or resume without them: "force": true, gowe admin queue resume --force, or the box "resume without workers" on the fleet page.`
	if !slices.ContainsFunc(workers, (*model.Worker).IsBatchCapacity) {
		return "not resumed: no batch worker is online on this server. Waiting steps with a container image would at once run on the server's default executor, or fail where the submitter may not use it; other waiting steps and tasks may be failed for missing workers." + force
	}
	if group != "" && !slices.ContainsFunc(workers, func(wk *model.Worker) bool {
		return wk.State == model.WorkerStateOnline && queuepause.NormalizeGroup(wk.Group) == group
	}) {
		return fmt.Sprintf("not resumed: no worker of group %q is online. Its waiting steps and tasks would find no worker and may be failed for that.", group) + force
	}
	return ""
}

// onlineBatchWorkers counts the online batch workers of group ("": of every
// group) that are not paused themselves.
func (s *Server) onlineBatchWorkers(ctx context.Context, group string) (*int, error) {
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		return nil, err
	}
	n := 0
	for _, wk := range workers {
		if wk.State == model.WorkerStateOnline && !wk.ServiceMode && !wk.Paused &&
			(group == "" || queuepause.NormalizeGroup(wk.Group) == group) {
			n++
		}
	}
	return &n, nil
}
