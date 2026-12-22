package scheduler

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// recordHandler records the messages and levels of the log records it gets.
type recordHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r)
	return nil
}
func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordHandler) WithGroup(string) slog.Handler      { return h }

// count returns how many records with msg were logged at level.
func (h *recordHandler) count(level slog.Level, msg string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level == level && r.Message == msg {
			n++
		}
	}
	return n
}

const (
	msgNoCapable   = "stuck tasks: no capable worker"
	msgNotPickedUp = "stuck tasks: queued but not being picked up"
	msgWaiting     = "tasks waiting for a free worker slot"
)

// stuckLogSetup returns a scheduler logging to a recordHandler, threshold 2,
// with one QUEUED worker task of group "g1".
func stuckLogSetup(t *testing.T) (*Loop, *recordHandler, *model.Task) {
	t.Helper()
	sched, st := testSetup(t)
	h := &recordHandler{}
	sched.logger = slog.New(h)
	sched.config.StuckTaskThreshold = 2
	task := &model.Task{
		ID:           "task_stuck_log",
		SubmissionID: "sub_test",
		StepID:       "step1",
		State:        model.TaskStateQueued,
		ExecutorType: model.ExecutorTypeWorker,
		RuntimeHints: &model.RuntimeHints{DockerImage: "alpine", WorkerGroup: "g1"},
		Inputs:       map[string]any{},
		Outputs:      map[string]any{},
		CreatedAt:    time.Now().UTC(),
	}
	if err := st.CreateTask(context.Background(), task); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	return sched, h, task
}

// addStuckWorker registers an online worker of group "g1" with slots slots
// and running RUNNING worker tasks.
func addStuckWorker(t *testing.T, sched *Loop, id string, slots, running int) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	w := &model.Worker{ID: id, Name: id, Group: "g1", State: model.WorkerStateOnline,
		Runtime: model.RuntimeDocker, Labels: map[string]string{}, LastSeen: now, RegisteredAt: now, Slots: &slots}
	if err := sched.store.CreateWorker(ctx, w); err != nil {
		t.Fatalf("CreateWorker: %v", err)
	}
	for i := 0; i < running; i++ {
		started := now
		rt := &model.Task{
			ID:           id + "_running_" + string(rune('a'+i)),
			SubmissionID: "sub_other",
			StepID:       "step1",
			State:        model.TaskStateRunning,
			ExecutorType: model.ExecutorTypeWorker,
			ExternalID:   id,
			RuntimeHints: &model.RuntimeHints{DockerImage: "alpine", WorkerGroup: "g1"},
			Inputs:       map[string]any{},
			Outputs:      map[string]any{},
			CreatedAt:    now,
			StartedAt:    &started,
		}
		if err := sched.store.CreateTask(ctx, rt); err != nil {
			t.Fatalf("CreateTask(running): %v", err)
		}
	}
}

func detectTicks(t *testing.T, sched *Loop, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		sched.cachedWorkerCaps = nil // as Tick does
		if err := sched.detectStuckTasks(context.Background(), map[string]bool{}); err != nil {
			t.Fatalf("detectStuckTasks: %v", err)
		}
	}
}

func TestDetectStuckTasks_LogRateLimit(t *testing.T) {
	tests := []struct {
		name    string
		workers func(t *testing.T, sched *Loop)
		level   slog.Level
		msg     string
	}{
		{"no capable worker", func(*testing.T, *Loop) {}, slog.LevelError, msgNoCapable},
		{"capable worker with a free slot", func(t *testing.T, s *Loop) {
			addStuckWorker(t, s, "w_free", 2, 1)
			addStuckWorker(t, s, "w_busy", 1, 1)
		}, slog.LevelWarn, msgNotPickedUp},
		{"capable workers all busy", func(t *testing.T, s *Loop) {
			addStuckWorker(t, s, "w_busy1", 1, 1)
			addStuckWorker(t, s, "w_busy2", 2, 2)
		}, slog.LevelInfo, msgWaiting},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sched, h, task := stuckLogSetup(t)
			tt.workers(t, sched)
			key := requirementKeyForTask(task)
			others := map[string]bool{msgNoCapable: true, msgNotPickedUp: true, msgWaiting: true}
			delete(others, tt.msg)
			checkOthers := func() {
				t.Helper()
				for m := range others {
					for _, lv := range []slog.Level{slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
						if n := h.count(lv, m); n != 0 {
							t.Errorf("%q logged %d times at %v, want never", m, n, lv)
						}
					}
				}
			}

			// Baseline + 1 stale tick: below the threshold, nothing.
			detectTicks(t, sched, 2)
			if n := h.count(tt.level, tt.msg); n != 0 {
				t.Fatalf("before threshold: %d logs, want 0", n)
			}
			// Threshold reached: logged at once.
			detectTicks(t, sched, 1)
			if n := h.count(tt.level, tt.msg); n != 1 {
				t.Fatalf("at threshold: %d logs, want 1", n)
			}
			// Following ticks: not again.
			detectTicks(t, sched, 5)
			if n := h.count(tt.level, tt.msg); n != 1 {
				t.Fatalf("after threshold: %d logs, want 1", n)
			}
			// The interval passed: logged again, once.
			sched.stuck.loggedAt[key] = sched.stuck.loggedAt[key].Add(-stuckLogInterval)
			detectTicks(t, sched, 3)
			if n := h.count(tt.level, tt.msg); n != 2 {
				t.Fatalf("after interval: %d logs, want 2", n)
			}
			// Progress (stale ticks reset) resets the limiter: the next
			// episode logs as soon as it reaches the threshold.
			sched.stuck.lastCounts[key] = 2
			detectTicks(t, sched, 1)
			if _, ok := sched.stuck.loggedAt[key]; ok {
				t.Fatal("limiter not reset by progress")
			}
			detectTicks(t, sched, 2)
			if n := h.count(tt.level, tt.msg); n != 3 {
				t.Fatalf("after progress: %d logs, want 3", n)
			}
			checkOthers()
		})
	}
}

// TestDetectStuckTasks_LogStateCleanedUp checks that a key with no queued
// task left loses its limiter state with its counters.
func TestDetectStuckTasks_LogStateCleanedUp(t *testing.T) {
	sched, h, task := stuckLogSetup(t)
	detectTicks(t, sched, 3)
	if h.count(slog.LevelError, msgNoCapable) != 1 {
		t.Fatal("expected one stuck log")
	}
	task.State = model.TaskStateRunning
	if err := sched.store.UpdateTask(context.Background(), task); err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	detectTicks(t, sched, 1)
	key := requirementKeyForTask(task)
	if _, ok := sched.stuck.loggedAt[key]; ok {
		t.Error("loggedAt kept for a key without queued tasks")
	}
	if _, ok := sched.stuck.lastCounts[key]; ok {
		t.Error("lastCounts kept for a key without queued tasks")
	}
}

// TestDetectStuckTasks_FailActionNotRateLimited checks that the fail action
// still fails the oldest task on every qualifying tick while the stuck log
// is rate limited: a new task arrives each tick, so the count never drops.
func TestDetectStuckTasks_FailActionNotRateLimited(t *testing.T) {
	sched, h, _ := stuckLogSetup(t)
	sched.config.StuckTaskAction = "fail"
	ctx := context.Background()
	start := time.Now().UTC()

	failed := func() int {
		tasks, err := sched.store.GetTasksByState(ctx, model.TaskStateFailed)
		if err != nil {
			t.Fatalf("GetTasksByState: %v", err)
		}
		return len(tasks)
	}
	// Baseline, stale 1, stale 2 (threshold): first failure.
	detectTicks(t, sched, 3)
	if n := failed(); n != 1 {
		t.Fatalf("at threshold: %d failed, want 1", n)
	}
	for i := 0; i < 4; i++ {
		more := &model.Task{
			ID:           "task_more_" + string(rune('a'+i)),
			SubmissionID: "sub_test",
			StepID:       "step1",
			State:        model.TaskStateQueued,
			ExecutorType: model.ExecutorTypeWorker,
			RuntimeHints: &model.RuntimeHints{DockerImage: "alpine", WorkerGroup: "g1"},
			Inputs:       map[string]any{},
			Outputs:      map[string]any{},
			CreatedAt:    start.Add(time.Duration(i+1) * time.Second),
		}
		if err := sched.store.CreateTask(ctx, more); err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		detectTicks(t, sched, 1)
		if n := failed(); n != i+2 {
			t.Fatalf("tick %d: %d failed, want %d", i, n, i+2)
		}
	}
	if n := h.count(slog.LevelInfo, "failed stuck task"); n != 5 {
		t.Errorf("failed stuck task logged %d times, want 5", n)
	}
	if n := h.count(slog.LevelError, msgNoCapable); n != 1 {
		t.Errorf("%q logged %d times, want 1 (rate limited)", msgNoCapable, n)
	}
}
