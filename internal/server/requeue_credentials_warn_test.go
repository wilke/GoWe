package server

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/me/gowe/internal/config"
	"github.com/me/gowe/internal/scheduler"
	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// plainScheduler is a scheduler without the UI requeue credential policy.
type plainScheduler struct{}

func (plainScheduler) Start(context.Context) error { return nil }
func (plainScheduler) Stop() error                 { return nil }
func (plainScheduler) Tick(context.Context) error  { return nil }
func (plainScheduler) State() string               { return scheduler.StateNotStarted }

// SetHostExecutorPolicy: New refuses a scheduler without it.
func (plainScheduler) SetHostExecutorPolicy(func(string, model.ExecutorType) bool) {}

// requeueScheduler has the policy.
type requeueScheduler struct{ plainScheduler }

func (requeueScheduler) AttachRequeueCredentials(context.Context, *model.Task, *model.Submission) error {
	return nil
}

// A scheduler without AttachRequeueCredentials is reported once, with a WARN
// at start, instead of being dropped silently.
func TestNew_WarnsWithoutRequeueCredentials(t *testing.T) {
	tests := []struct {
		name     string
		sched    scheduler.Scheduler
		wantWarn int
	}{
		{"scheduler without the policy", plainScheduler{}, 1},
		{"scheduler with the policy", requeueScheduler{}, 0},
		{"no scheduler", nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			st, err := store.NewSQLiteStore(":memory:", slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			if err := st.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			New(config.DefaultServerConfig(), st, tt.sched, logger)
			got := 0
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, "level=WARN") && strings.Contains(line, "AttachRequeueCredentials") {
					got++
				}
			}
			if got != tt.wantWarn {
				t.Errorf("WARN lines = %d, want %d; log:\n%s", got, tt.wantWarn, logs.String())
			}
		})
	}
}
