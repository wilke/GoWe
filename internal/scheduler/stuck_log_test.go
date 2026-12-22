package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/me/gowe/internal/store"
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

// countAttr returns how many records with msg carry attribute key = value.
func (h *recordHandler) countAttr(msg, key, value string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Message != msg {
			continue
		}
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == key && a.Value.String() == value {
				n++
				return false
			}
			return true
		})
	}
	return n
}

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
		addRunningTask(t, sched, id, string(rune('a'+i)))
	}
}

// addRunningTask adds a RUNNING worker task held by workerID.
func addRunningTask(t *testing.T, sched *Loop, workerID, suffix string) *model.Task {
	t.Helper()
	now := time.Now().UTC()
	rt := &model.Task{
		ID:           workerID + "_running_" + suffix,
		SubmissionID: "sub_other",
		StepID:       "step1",
		State:        model.TaskStateRunning,
		ExecutorType: model.ExecutorTypeWorker,
		ExternalID:   workerID,
		RuntimeHints: &model.RuntimeHints{DockerImage: "alpine", WorkerGroup: "g1"},
		Inputs:       map[string]any{},
		Outputs:      map[string]any{},
		CreatedAt:    now,
		StartedAt:    &now,
	}
	if err := sched.store.CreateTask(context.Background(), rt); err != nil {
		t.Fatalf("CreateTask(running): %v", err)
	}
	return rt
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
		// The WARN (free slot) is covered by TestDetectStuckTasks_FreeSlotDebounce:
		// it is reached only after stuckFreeSlotTicks ticks.
		{"no capable worker", func(*testing.T, *Loop) {}, slog.LevelError, msgNoCapable},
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
			rewindStuckLog(sched, key)
			detectTicks(t, sched, 3)
			if n := h.count(tt.level, tt.msg); n != 2 {
				t.Fatalf("after interval: %d logs, want 2", n)
			}
			// Progress resets the stale ticks but not the limiter: the
			// next episode does not log within the interval.
			sched.stuck.lastCounts[key] = 2
			detectTicks(t, sched, 1)
			if sched.stuck.staleTicks[key] != 0 {
				t.Fatalf("stale ticks = %d after progress, want 0", sched.stuck.staleTicks[key])
			}
			if _, ok := sched.stuck.loggedAt[key]; !ok {
				t.Fatal("limiter reset by progress")
			}
			detectTicks(t, sched, 5)
			if n := h.count(tt.level, tt.msg); n != 2 {
				t.Fatalf("after progress: %d logs, want 2", n)
			}
			checkOthers()
		})
	}
}

// rewindStuckLog makes the last stuck log of key one interval older.
func rewindStuckLog(sched *Loop, key taskRequirementKey) {
	last := sched.stuck.loggedAt[key]
	last.at = last.at.Add(-stuckLogInterval)
	sched.stuck.loggedAt[key] = last
}

// TestDetectStuckTasks_LogSeverityChange checks that a more severe kind is
// logged at once within the interval, a less severe one is not.
func TestDetectStuckTasks_LogSeverityChange(t *testing.T) {
	tests := []struct {
		name              string
		first             func(t *testing.T, s *Loop)
		then              func(t *testing.T, s *Loop)
		firstLevel, level slog.Level
		firstMsg, msg     string
		wantLogsOfSecond  int
	}{
		{
			name:       "INFO then WARN logs the WARN at once",
			first:      func(t *testing.T, s *Loop) { addStuckWorker(t, s, "w_busy", 1, 1) },
			then:       func(t *testing.T, s *Loop) { addStuckWorker(t, s, "w_free", 1, 0) },
			firstLevel: slog.LevelInfo, firstMsg: msgWaiting,
			level: slog.LevelWarn, msg: msgNotPickedUp,
			wantLogsOfSecond: 1,
		},
		{
			name:  "WARN then ERROR logs the ERROR at once",
			first: func(t *testing.T, s *Loop) { addStuckWorker(t, s, "w_free", 1, 0) },
			then: func(t *testing.T, s *Loop) {
				if err := s.store.DeleteWorker(context.Background(), "w_free"); err != nil {
					t.Fatalf("DeleteWorker: %v", err)
				}
			},
			firstLevel: slog.LevelWarn, firstMsg: msgNotPickedUp,
			level: slog.LevelError, msg: msgNoCapable,
			wantLogsOfSecond: 1,
		},
		{
			name:       "WARN then INFO does not log within the interval",
			first:      func(t *testing.T, s *Loop) { addStuckWorker(t, s, "w_free", 1, 0) },
			then:       func(t *testing.T, s *Loop) { addRunningTask(t, s, "w_free", "late") },
			firstLevel: slog.LevelWarn, firstMsg: msgNotPickedUp,
			level: slog.LevelInfo, msg: msgWaiting,
			wantLogsOfSecond: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sched, h, task := stuckLogSetup(t)
			tt.first(t, sched)
			// Baseline, one stale tick, then long enough for the free
			// slot debounce.
			detectTicks(t, sched, 2+stuckFreeSlotTicks)
			if n := h.count(tt.firstLevel, tt.firstMsg); n != 1 {
				t.Fatalf("first kind: %d logs, want 1", n)
			}
			before := h.count(tt.level, tt.msg)
			tt.then(t, sched)
			detectTicks(t, sched, stuckFreeSlotTicks)
			if n := h.count(tt.level, tt.msg) - before; n != tt.wantLogsOfSecond {
				t.Fatalf("second kind within the interval: %d logs, want %d", n, tt.wantLogsOfSecond)
			}
			if n := h.count(tt.firstLevel, tt.firstMsg); n != 1 {
				t.Errorf("first kind logged %d times, want 1", n)
			}
			// After the interval the current kind is logged.
			rewindStuckLog(sched, requirementKeyForTask(task))
			detectTicks(t, sched, 1)
			if n := h.count(tt.level, tt.msg) - before; n != tt.wantLogsOfSecond+1 {
				t.Errorf("second kind after the interval: %d logs, want %d", n, tt.wantLogsOfSecond+1)
			}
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

// TestDetectStuckTasks_FreeSlotDebounce checks that a free slot makes the
// kind WARN only once seen on stuckFreeSlotTicks ticks in a row, that the
// WARN is then logged at once (more severe than the INFO before it), and
// that it is rate limited after.
func TestDetectStuckTasks_FreeSlotDebounce(t *testing.T) {
	sched, h, task := stuckLogSetup(t)
	key := requirementKeyForTask(task)
	addStuckWorker(t, sched, "w_free", 2, 1)

	// Baseline, stale 1, then threshold: free slot seen once, INFO.
	detectTicks(t, sched, 3)
	if n := h.count(slog.LevelInfo, msgWaiting); n != 1 {
		t.Fatalf("at threshold: %d INFO, want 1", n)
	}
	// Up to stuckFreeSlotTicks-1 free ticks in a row: no WARN.
	detectTicks(t, sched, stuckFreeSlotTicks-2)
	if n := h.count(slog.LevelWarn, msgNotPickedUp); n != 0 {
		t.Fatalf("after %d free ticks: %d WARN, want 0", stuckFreeSlotTicks-1, n)
	}
	// A busy tick resets the count.
	rt := addRunningTask(t, sched, "w_free", "x")
	detectTicks(t, sched, 1)
	if sched.stuck.freeSlotTicks[key] != 0 {
		t.Fatalf("freeSlotTicks = %d after a busy tick, want 0", sched.stuck.freeSlotTicks[key])
	}
	// Free again: WARN only on the stuckFreeSlotTicks-th tick in a row.
	rt.State = model.TaskStateSuccess
	if err := sched.store.UpdateTask(context.Background(), rt); err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	detectTicks(t, sched, stuckFreeSlotTicks-1)
	if n := h.count(slog.LevelWarn, msgNotPickedUp); n != 0 {
		t.Fatalf("after %d free ticks: %d WARN, want 0", stuckFreeSlotTicks-1, n)
	}
	detectTicks(t, sched, 1)
	if n := h.count(slog.LevelWarn, msgNotPickedUp); n != 1 {
		t.Fatalf("after %d free ticks: %d WARN, want 1", stuckFreeSlotTicks, n)
	}
	// Then rate limited.
	detectTicks(t, sched, 5)
	if n := h.count(slog.LevelWarn, msgNotPickedUp); n != 1 {
		t.Fatalf("after the WARN: %d WARN, want 1", n)
	}
	if n := h.count(slog.LevelInfo, msgWaiting); n != 1 {
		t.Errorf("INFO logged %d times, want 1", n)
	}
}

// TestAnyFreeSlot_SlotsUnset checks that a worker that reported no slots
// counts as one slot.
func TestAnyFreeSlot_SlotsUnset(t *testing.T) {
	w := &model.Worker{ID: "w", Group: "g1", State: model.WorkerStateOnline, Runtime: model.RuntimeDocker}
	caps := &WorkerCapabilities{OnlineCount: 1, HasContainer: true, Workers: []*model.Worker{w},
		Groups: map[string]int{"g1": 1}}
	hints := &model.RuntimeHints{WorkerGroup: "g1"}
	tests := []struct {
		name    string
		running int
		want    bool
	}{
		{"idle", 0, true},
		{"one running", 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := anyFreeSlot(caps, hints, false, map[string]int{"w": tt.running}); got != tt.want {
				t.Errorf("anyFreeSlot = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestCanMatchTask_FastPathEmptyWorkers checks that a capability snapshot
// whose OnlineCount disagrees with an empty Workers list matches an
// unconstrained task as on main, without a panic.
func TestCanMatchTask_FastPathEmptyWorkers(t *testing.T) {
	caps := &WorkerCapabilities{OnlineCount: 1}
	ok, reason := canMatchTask(caps, &model.RuntimeHints{}, false)
	if !ok || reason != "" {
		t.Errorf("canMatchTask = %v, %q; want true, \"\"", ok, reason)
	}
	if anyFreeSlot(caps, &model.RuntimeHints{}, false, map[string]int{}) {
		t.Error("anyFreeSlot = true with no worker")
	}
}

// runningCountErrStore fails CountRunningTasksByWorker.
type runningCountErrStore struct {
	store.Store
}

func (runningCountErrStore) CountRunningTasksByWorker(context.Context) (map[string]int, error) {
	return nil, errors.New("boom")
}

// TestDetectStuckTasks_RunningCountErrorWarns checks the fallback: when the
// running counts cannot be read the kind is WARN at once, although every
// capable worker is busy.
func TestDetectStuckTasks_RunningCountErrorWarns(t *testing.T) {
	sched, h, _ := stuckLogSetup(t)
	addStuckWorker(t, sched, "w_busy", 1, 1)
	sched.store = runningCountErrStore{sched.store}
	detectTicks(t, sched, 3)
	if n := h.count(slog.LevelWarn, msgNotPickedUp); n != 1 {
		t.Errorf("WARN logged %d times, want 1", n)
	}
	if n := h.count(slog.LevelInfo, msgWaiting); n != 0 {
		t.Errorf("INFO logged %d times, want 0", n)
	}
}

// TestDetectStuckTasks_KeysLimitedIndependently checks that two keys in one
// tick each log at the threshold and each have their own interval.
func TestDetectStuckTasks_KeysLimitedIndependently(t *testing.T) {
	sched, h, task := stuckLogSetup(t)
	other := &model.Task{
		ID:           "task_stuck_log_g2",
		SubmissionID: "sub_test",
		StepID:       "step1",
		State:        model.TaskStateQueued,
		ExecutorType: model.ExecutorTypeWorker,
		RuntimeHints: &model.RuntimeHints{DockerImage: "alpine", WorkerGroup: "g2"},
		Inputs:       map[string]any{},
		Outputs:      map[string]any{},
		CreatedAt:    time.Now().UTC(),
	}
	if err := sched.store.CreateTask(context.Background(), other); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	detectTicks(t, sched, 3)
	if g1, g2 := h.countAttr(msgNoCapable, "group", "g1"), h.countAttr(msgNoCapable, "group", "g2"); g1 != 1 || g2 != 1 {
		t.Fatalf("at threshold: g1 %d, g2 %d logs, want 1 each", g1, g2)
	}
	// Only the first key's interval has passed.
	rewindStuckLog(sched, requirementKeyForTask(task))
	detectTicks(t, sched, 3)
	if g1, g2 := h.countAttr(msgNoCapable, "group", "g1"), h.countAttr(msgNoCapable, "group", "g2"); g1 != 2 || g2 != 1 {
		t.Errorf("after g1's interval: g1 %d, g2 %d logs, want 2 and 1", g1, g2)
	}
}

// TestDetectStuckTasks_LabelledNeverFailedPastInterval checks that a key
// with labels and the fail action is never failed, also when its rate
// limited log comes again.
func TestDetectStuckTasks_LabelledNeverFailedPastInterval(t *testing.T) {
	sched, h, _ := stuckLogSetup(t)
	sched.config.StuckTaskAction = "fail"
	labelled := &model.Task{
		ID:           "task_stuck_labels",
		SubmissionID: "sub_test",
		StepID:       "step1",
		State:        model.TaskStateQueued,
		ExecutorType: model.ExecutorTypeWorker,
		RuntimeHints: &model.RuntimeHints{DockerImage: "alpine", WorkerGroup: "g1", Labels: "role=a"},
		Inputs:       map[string]any{},
		Outputs:      map[string]any{},
		MaxRetries:   3,
		CreatedAt:    time.Now().UTC(),
	}
	if err := sched.store.CreateTask(context.Background(), labelled); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	detectTicks(t, sched, 5)
	rewindStuckLog(sched, requirementKeyForTask(labelled))
	detectTicks(t, sched, 5)
	got, err := sched.store.GetTask(context.Background(), labelled.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.State != model.TaskStateQueued {
		t.Errorf("labelled task = %s, want QUEUED (never failed as stuck)", got.State)
	}
	if n := h.countAttr(msgNoCapable, "labels", "role=a"); n != 2 {
		t.Errorf("labelled key logged %d times, want 2 (threshold, then after the interval)", n)
	}
}
