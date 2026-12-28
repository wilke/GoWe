// Package queuepause reads the queue pause switches (#458): the whole server,
// one worker group, and the acceptance of new submissions. They are server
// settings ("true" or "false"; no row = false), changed at runtime by server
// admins (GET/PUT /api/v1/admin/queue) and kept across a server restart.
//
// A paused server or group hands out no worker task (store.CheckoutTask);
// running tasks and services are not touched. A single worker is paused by
// its own row (workers.paused), not here.
package queuepause

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/me/gowe/internal/groupacl"
	"github.com/me/gowe/pkg/model"
)

// The server settings of the switches. All start with KeyPrefix.
const (
	KeyPrefix = "queue."
	// ServerKey pauses every worker group.
	ServerKey = "queue.paused"
	// GroupKeyPrefix + group pauses one worker group (GroupKey).
	GroupKeyPrefix = "queue.paused.group:"
	// SubmissionsKey stops the acceptance of new submissions.
	SubmissionsKey = "queue.submissions_stopped"
)

// SubmissionsStopped is the 503 message of a request that would create or
// restart a submission while submissions are stopped.
const SubmissionsStopped = "this server accepts no new submissions at the moment (stopped by an administrator); running submissions continue, try again later"

// NormalizeGroup folds the two spellings of the default group ("" and
// "default") into one.
func NormalizeGroup(group string) string {
	if group == "" {
		return groupacl.DefaultGroup
	}
	return group
}

// GroupKey is the setting that pauses group.
func GroupKey(group string) string {
	return GroupKeyPrefix + NormalizeGroup(group)
}

// State is the switches that are on.
type State struct {
	// Server: every worker group is paused.
	Server bool `json:"paused"`
	// Groups are the groups paused by name, sorted (never nil from Parse).
	Groups []string `json:"paused_groups"`
	// SubmissionsStopped: no submission is created or restarted.
	SubmissionsStopped bool `json:"submissions_stopped"`
}

// Covers reports whether no worker of group is given a task: the server or
// the group is paused.
func (s State) Covers(group string) bool {
	return s.Server || slices.Contains(s.Groups, NormalizeGroup(group))
}

// Source is where Load reads the switches from; store.Store satisfies it.
type Source interface {
	ListServerSettings(ctx context.Context, prefix string) ([]model.ServerSetting, error)
}

// Load reads the switches.
func Load(ctx context.Context, src Source) (State, error) {
	rows, err := src.ListServerSettings(ctx, KeyPrefix)
	if err != nil {
		return State{}, fmt.Errorf("read the queue pause settings: %w", err)
	}
	return Parse(rows), nil
}

// Parse builds the State of settings; other keys, and any value but "true"
// (CheckoutTask's rule), are ignored.
func Parse(rows []model.ServerSetting) State {
	st := State{Groups: []string{}}
	for _, row := range rows {
		if row.Value != "true" {
			continue
		}
		switch group, isGroup := strings.CutPrefix(row.Key, GroupKeyPrefix); {
		case row.Key == ServerKey:
			st.Server = true
		case row.Key == SubmissionsKey:
			st.SubmissionsStopped = true
		case isGroup:
			st.Groups = append(st.Groups, group)
		}
	}
	slices.Sort(st.Groups)
	return st
}

// CheckSubmissions refuses (UNAVAILABLE) a request that would create or
// restart a submission while submissions are stopped, server admins
// included. An unreadable switch is an internal error, not a yes.
//
// It is a plain read before the write: a request racing the stop may still
// get its submission in.
func CheckSubmissions(ctx context.Context, src Source) *model.APIError {
	st, err := Load(ctx, src)
	switch {
	case err != nil:
		return model.NewInternalError(err.Error())
	case st.SubmissionsStopped:
		return &model.APIError{Code: model.ErrUnavailable, Message: SubmissionsStopped}
	}
	return nil
}
