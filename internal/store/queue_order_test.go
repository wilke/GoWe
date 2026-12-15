package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// Queue order (#419): worker tasks are handed out by the priority of their
// top-level submission, their own priority, the age of their top-level
// submission, then their own age. These tests run on PostgreSQL too when
// GOWE_TEST_POSTGRES_URL is set (testStore).

// qSub stores a top-level submission id created age ago.
func qSub(t *testing.T, st *SQLStore, id string, age time.Duration) {
	t.Helper()
	sub := sampleSubmission("wf_q")
	sub.ID, sub.State = id, model.SubmissionStateRunning
	sub.CreatedAt = time.Now().UTC().Add(-age).Truncate(time.Millisecond)
	if err := st.CreateSubmission(context.Background(), sub); err != nil {
		t.Fatalf("create submission %s: %v", id, err)
	}
}

// qChild stores a sub-workflow proxy task proxyID in submission parent and
// its child submission childID, created age ago.
func qChild(t *testing.T, st *SQLStore, parent, proxyID, childID string, age time.Duration) {
	t.Helper()
	proxy := capTask(proxyID, 0, 0, age)
	proxy.SubmissionID = parent
	proxy.ExecutorType = model.ExecutorTypeSubworkflow
	proxy.State = model.TaskStateRunning
	proxy.RuntimeHints = nil
	mustCreateTask(t, st, proxy)
	sub := sampleSubmission("wf_q")
	sub.ID, sub.State, sub.ParentTaskID = childID, model.SubmissionStateRunning, proxyID
	sub.CreatedAt = time.Now().UTC().Add(-age).Truncate(time.Millisecond)
	if err := st.CreateSubmission(context.Background(), sub); err != nil {
		t.Fatalf("create child submission %s: %v", childID, err)
	}
}

// qTask stores a QUEUED worker task of submission sub created age ago.
func qTask(t *testing.T, st *SQLStore, id, sub string, age time.Duration, mod func(*model.Task)) {
	t.Helper()
	tk := capTask(id, 0, 0, age)
	tk.SubmissionID = sub
	if mod != nil {
		mod(tk)
	}
	mustCreateTask(t, st, tk)
}

// drain checks out tasks for workerID until none is left and returns their
// ids in order.
func drain(t *testing.T, st *SQLStore, workerID string) []string {
	t.Helper()
	var got []string
	for i := 0; i < 50; i++ {
		id := checkoutID(t, st, workerID)
		if id == "" {
			return got
		}
		got = append(got, id)
	}
	t.Fatal("drain: too many checkouts")
	return nil
}

func sameIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The acceptance scenario: A is older than B; B's tasks were created before
// A's later stages and A's sub-workflow. Every task of A (its child's
// included) goes first, each submission's tasks oldest first.
func TestCheckoutTask_QueueOrderByTopLevelSubmission(t *testing.T) {
	st := testStore(t)
	mustCreateWorker(t, st, chargeWorker("wrk_q", nil))
	qSub(t, st, "sub_A", 60*time.Minute)
	qSub(t, st, "sub_B", 50*time.Minute)
	qTask(t, st, "b1", "sub_B", 40*time.Minute, nil)
	qTask(t, st, "b2", "sub_B", 39*time.Minute, nil)
	qTask(t, st, "a1", "sub_A", 30*time.Minute, nil)
	qChild(t, st, "sub_A", "a_proxy", "sub_A_child", 20*time.Minute)
	qTask(t, st, "a_child1", "sub_A_child", 10*time.Minute, nil)
	qTask(t, st, "a2", "sub_A", 5*time.Minute, nil)

	want := []string{"a1", "a_child1", "a2", "b1", "b2"}
	if got := drain(t, st, "wrk_q"); !sameIDs(got, want) {
		t.Errorf("checkout order = %v, want %v", got, want)
	}
}

// Task priority keeps its meaning within a submission priority; submission
// priority (set by SetSubmissionPriority) wins over both, also for tasks
// already queued and for a child created afterwards.
func TestCheckoutTask_QueueOrderPriorities(t *testing.T) {
	ctx := context.Background()
	t.Run("task priority", func(t *testing.T) {
		st := testStore(t)
		mustCreateWorker(t, st, chargeWorker("wrk_q", nil))
		qSub(t, st, "sub_A", 60*time.Minute)
		qSub(t, st, "sub_B", 50*time.Minute)
		qTask(t, st, "a1", "sub_A", 30*time.Minute, nil)
		qTask(t, st, "b_hi", "sub_B", 5*time.Minute, func(tk *model.Task) { tk.Priority = 5 })
		qTask(t, st, "b1", "sub_B", 40*time.Minute, nil)
		want := []string{"b_hi", "a1", "b1"}
		if got := drain(t, st, "wrk_q"); !sameIDs(got, want) {
			t.Errorf("checkout order = %v, want %v", got, want)
		}
	})
	t.Run("submission priority", func(t *testing.T) {
		st := testStore(t)
		mustCreateWorker(t, st, chargeWorker("wrk_q", nil))
		qSub(t, st, "sub_A", 60*time.Minute)
		qSub(t, st, "sub_B", 50*time.Minute)
		qSub(t, st, "sub_C", 40*time.Minute)
		qTask(t, st, "a1", "sub_A", 30*time.Minute, func(tk *model.Task) { tk.Priority = 9 })
		qTask(t, st, "b1", "sub_B", 20*time.Minute, nil)
		qTask(t, st, "c1", "sub_C", 20*time.Minute, nil)
		old, err := st.SetSubmissionPriority(ctx, "sub_B", 10)
		if err != nil || old != 0 {
			t.Fatalf("SetSubmissionPriority(sub_B, 10) = %d, %v", old, err)
		}
		if _, err := st.SetSubmissionPriority(ctx, "sub_C", -5); err != nil {
			t.Fatal(err)
		}
		// Created after the change: the child and its task inherit it.
		qChild(t, st, "sub_B", "b_proxy", "sub_B_child", 10*time.Minute)
		qTask(t, st, "b_child1", "sub_B_child", time.Minute, nil)

		want := []string{"b1", "b_child1", "a1", "c1"}
		if got := drain(t, st, "wrk_q"); !sameIDs(got, want) {
			t.Errorf("checkout order = %v, want %v", got, want)
		}
		for id, p := range map[string]int{"sub_A": 0, "sub_B": 10, "sub_B_child": 10, "sub_C": -5} {
			sub, err := st.GetSubmission(ctx, id)
			if err != nil || sub == nil || sub.Priority != p {
				t.Errorf("GetSubmission(%s).Priority = %+v, %v; want %d", id, sub, err, p)
			}
		}
		if tk := mustGetTask(t, st, "b_child1"); tk.SubmissionPriority != 10 {
			t.Errorf("child task submission_priority = %d, want 10", tk.SubmissionPriority)
		}
		subs, _, err := st.ListSubmissions(ctx, model.ListOptions{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		for _, sub := range subs {
			if sub.ID == "sub_B" && sub.Priority != 10 {
				t.Errorf("ListSubmissions: sub_B priority = %d, want 10", sub.Priority)
			}
		}
	})
}

// SetSubmissionPriority refuses a child (naming its top-level submission),
// an unknown id and a value out of range, changing nothing.
func TestSetSubmissionPriority_Refusals(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	qSub(t, st, "sub_A", time.Hour)
	qChild(t, st, "sub_A", "a_proxy", "sub_A_child", 30*time.Minute)
	qChild(t, st, "sub_A_child", "a_proxy2", "sub_A_grandchild", 20*time.Minute)

	var nt *NotTopLevelError
	if _, err := st.SetSubmissionPriority(ctx, "sub_A_grandchild", 5); !errors.As(err, &nt) || nt.RootID != "sub_A" {
		t.Errorf("grandchild: err = %v, want NotTopLevelError naming sub_A", err)
	}
	if _, err := st.SetSubmissionPriority(ctx, "sub_nope", 5); !errors.Is(err, ErrSubmissionNotFound) {
		t.Errorf("unknown: err = %v, want ErrSubmissionNotFound", err)
	}
	for _, p := range []int{-101, 101} {
		if _, err := st.SetSubmissionPriority(ctx, "sub_A", p); err == nil {
			t.Errorf("priority %d accepted", p)
		}
	}
	for _, id := range []string{"sub_A", "sub_A_child", "sub_A_grandchild"} {
		if sub, err := st.GetSubmission(ctx, id); err != nil || sub.Priority != 0 {
			t.Errorf("%s priority = %v, %v; want 0 (unchanged)", id, sub, err)
		}
	}
	old, err := st.SetSubmissionPriority(ctx, "sub_A", 100)
	if err != nil || old != 0 {
		t.Fatalf("set 100: %d, %v", old, err)
	}
	if old, err := st.SetSubmissionPriority(ctx, "sub_A", -100); err != nil || old != 100 {
		t.Errorf("set -100: old = %d, %v; want 100", old, err)
	}
	if sub, _ := st.GetSubmission(ctx, "sub_A_grandchild"); sub.Priority != -100 {
		t.Errorf("grandchild priority = %d, want -100", sub.Priority)
	}
}

// The cache preference applies among tasks of the same queue rank only: a
// newer submission's cache match does not pass an older submission's task.
func TestCheckoutTask_QueueOrderCacheWithinRank(t *testing.T) {
	st := testStore(t)
	mustCreateWorker(t, st, chargeWorker("wrk_q", func(w *model.Worker) { w.Datasets = map[string]string{"db": "/data/db"} }))
	cached := func(tk *model.Task) {
		tk.RuntimeHints.RequiredDatasets = []model.DatasetRequirement{{ID: "db", Mode: "cache"}}
	}
	qSub(t, st, "sub_A", 60*time.Minute)
	qSub(t, st, "sub_B", 50*time.Minute)
	qTask(t, st, "a1", "sub_A", 30*time.Minute, nil)
	qTask(t, st, "a_cached", "sub_A", 20*time.Minute, cached)
	qTask(t, st, "b_cached", "sub_B", 40*time.Minute, cached)
	want := []string{"a_cached", "a1", "b_cached"}
	if got := drain(t, st, "wrk_q"); !sameIDs(got, want) {
		t.Errorf("checkout order = %v, want %v", got, want)
	}
}

// The hold rule's "behind the holder" follows the queue order: a task of a
// newer submission is behind an older submission's holder even when the
// task itself is older.
func TestCheckoutTask_HoldFollowsQueueOrder(t *testing.T) {
	st := holdStore(t, 10*time.Minute, nil)
	qSub(t, st, "sub_A", 60*time.Minute)
	qSub(t, st, "sub_B", 50*time.Minute)
	seedRunning(t, st, "run1", "wrk_a", intP(6), int64P(0))
	big := capTask("big", 8, 0, 30*time.Minute)
	big.SubmissionID = "sub_A"
	mustCreateTask(t, st, big)
	small := capTask("small", 2, 0, 40*time.Minute)
	small.SubmissionID = "sub_B"
	mustCreateTask(t, st, small)

	if got := checkoutID(t, st, "wrk_a"); got != "" {
		t.Errorf("checked out %q, want nothing (small is behind the held big task)", got)
	}
}

// A service-mode worker keeps the order by task priority and age: the
// submission priority and age do not apply to services.
func TestCheckoutTask_QueueOrderServicesUnaffected(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	mustCreateWorker(t, st, svcWorker("wrk_s", true, nil))
	qSub(t, st, "sub_old", 60*time.Minute)
	qSub(t, st, "sub_new", 50*time.Minute)
	for _, c := range []struct {
		id, sub string
		age     time.Duration
	}{{"svc_new", "sub_new", 40 * time.Minute}, {"svc_old", "sub_old", 30 * time.Minute}} {
		tk := svcQueued(c.id, true, 0, 0, c.age)
		tk.SubmissionID = c.sub
		mustCreateTask(t, st, tk)
	}
	if _, err := st.SetSubmissionPriority(ctx, "sub_old", 50); err != nil {
		t.Fatal(err)
	}
	got, err := st.CheckoutTask(ctx, "wrk_s", svcGroup, model.RuntimeApptainer)
	if err != nil || got == nil || got.ID != "svc_new" {
		t.Errorf("service checkout = %+v, %v; want svc_new (oldest task)", got, err)
	}
}

// The active tasks list follows the queue order and shows the submission
// priority.
func TestListActiveTasks_QueueOrder(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	qSub(t, st, "sub_A", 60*time.Minute)
	qSub(t, st, "sub_B", 50*time.Minute)
	qTask(t, st, "b1", "sub_B", 40*time.Minute, nil)
	qTask(t, st, "a1", "sub_A", 30*time.Minute, nil)
	qTask(t, st, "b2", "sub_B", 20*time.Minute, nil)

	ids := func() ([]string, []int) {
		out, err := st.ListActiveTasks(ctx, model.ActiveTaskListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		var prios []int
		for _, e := range out.Tasks {
			ids = append(ids, e.TaskID)
			prios = append(prios, e.SubmissionPriority)
		}
		return ids, prios
	}
	if got, _ := ids(); !sameIDs(got, []string{"a1", "b1", "b2"}) {
		t.Errorf("active order = %v, want [a1 b1 b2]", got)
	}
	if _, err := st.SetSubmissionPriority(ctx, "sub_B", 3); err != nil {
		t.Fatal(err)
	}
	got, prios := ids()
	if !sameIDs(got, []string{"b1", "b2", "a1"}) || prios[0] != 3 || prios[2] != 0 {
		t.Errorf("active order = %v (submission priorities %v), want [b1 b2 a1] with 3, 3, 0", got, prios)
	}
}

// Migrate backfills the queue order columns of rows written before they
// existed (or by an older server): roots through any nesting depth, the
// children's priority, and the tasks' keys (a task whose submission is gone
// sorts by its own creation time).
func TestMigrate_BackfillsQueueOrder(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	for _, c := range []struct{ table, col string }{
		{"submissions", "priority"}, {"submissions", "root_submission_id"},
		{"tasks", "submission_priority"}, {"tasks", "root_created_at"},
	} {
		if !hasColumn(t, st, c.table, c.col) {
			t.Errorf("column %s.%s missing", c.table, c.col)
		}
	}
	for _, idx := range []string{"idx_tasks_queue", "idx_submissions_root"} {
		if !hasIndex(t, st, idx) {
			t.Errorf("index %s missing", idx)
		}
	}

	qSub(t, st, "sub_A", time.Hour)
	qChild(t, st, "sub_A", "a_proxy", "sub_A_child", 30*time.Minute)
	qChild(t, st, "sub_A_child", "a_proxy2", "sub_A_grandchild", 20*time.Minute)
	qTask(t, st, "g1", "sub_A_grandchild", 10*time.Minute, nil)
	qTask(t, st, "orphan", "sub_gone", 5*time.Minute, nil)
	if _, err := st.SetSubmissionPriority(ctx, "sub_A", 7); err != nil {
		t.Fatal(err)
	}
	var rootCreated string
	if err := st.db.QueryRowContext(ctx, `SELECT created_at FROM submissions WHERE id = 'sub_A'`).Scan(&rootCreated); err != nil {
		t.Fatal(err)
	}
	var orphanCreated string
	if err := st.db.QueryRowContext(ctx, `SELECT created_at FROM tasks WHERE id = 'orphan'`).Scan(&orphanCreated); err != nil {
		t.Fatal(err)
	}

	// As an older server leaves them.
	for _, q := range []string{
		`UPDATE submissions SET root_submission_id = ''`,
		`UPDATE submissions SET priority = 0 WHERE id != 'sub_A'`,
		`UPDATE tasks SET root_created_at = '', submission_priority = 0`,
	} {
		if _, err := st.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	for id, want := range map[string]string{"sub_A": "sub_A", "sub_A_child": "sub_A", "sub_A_grandchild": "sub_A"} {
		var root string
		var prio int
		if err := st.db.QueryRowContext(ctx, `SELECT root_submission_id, priority FROM submissions WHERE id = ?`, id).Scan(&root, &prio); err != nil {
			t.Fatal(err)
		}
		if root != want || prio != 7 {
			t.Errorf("%s: root %q priority %d, want %q 7", id, root, prio, want)
		}
	}
	for id, want := range map[string]struct {
		prio    int
		created string
	}{"g1": {7, rootCreated}, "orphan": {0, orphanCreated}} {
		var prio int
		var rc string
		if err := st.db.QueryRowContext(ctx, `SELECT submission_priority, root_created_at FROM tasks WHERE id = ?`, id).Scan(&prio, &rc); err != nil {
			t.Fatal(err)
		}
		if prio != want.prio || rc != want.created {
			t.Errorf("task %s: submission_priority %d root_created_at %q, want %d %q", id, prio, rc, want.prio, want.created)
		}
	}
}

// Rows written before the fixed timestamp layout keep RFC3339Nano text in
// created_at (and, copied from it, root_created_at). The hold rule compares
// the holder's keys with those columns as text, so a task ahead of the holder
// in the same submission must not count as behind it.
func TestCheckoutTask_HoldLegacyTimestamps(t *testing.T) {
	ctx := context.Background()
	st := holdStore(t, 10*time.Minute, nil)
	legacy := func(age time.Duration) string {
		return time.Now().UTC().Add(-age).Truncate(time.Second).Add(500 * time.Millisecond).Format(time.RFC3339Nano)
	}
	qSub(t, st, "sub_L", 60*time.Minute)
	seedRunning(t, st, "run1", "wrk_a", intP(6), int64P(0))
	big := capTask("big", 8, 0, 30*time.Minute)
	big.SubmissionID = "sub_L"
	mustCreateTask(t, st, big)
	small := capTask("small", 2, 0, 40*time.Minute)
	small.SubmissionID = "sub_L"
	mustCreateTask(t, st, small)

	root := legacy(60 * time.Minute)
	for _, u := range []struct {
		query string
		args  []any
	}{
		{`UPDATE submissions SET created_at = ? WHERE id = ?`, []any{root, "sub_L"}},
		{`UPDATE tasks SET root_created_at = ?, created_at = ? WHERE id = ?`, []any{root, legacy(30 * time.Minute), "big"}},
		{`UPDATE tasks SET root_created_at = ?, created_at = ? WHERE id = ?`, []any{root, legacy(40 * time.Minute), "small"}},
	} {
		if _, err := st.db.ExecContext(ctx, u.query, u.args...); err != nil {
			t.Fatalf("set legacy timestamps: %v", err)
		}
	}

	if got := checkoutID(t, st, "wrk_a"); got != "small" {
		t.Errorf("checked out %q, want small (it is ahead of the held big task)", got)
	}
}
