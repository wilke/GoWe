package scheduler

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/me/gowe/internal/parser"
	"github.com/me/gowe/pkg/model"
)

const (
	storageTestToken   = "shocksvc_scheduler-test-secret"
	storageTestService = "model-router@service.gowe"
	storageTestHost    = "shock.example.org" // the host of shockDest
	storageTestNode    = "2b1c6f0e-8a52-4c1e-9f0a-3d5e7b9c1a20"
)

func storageCred(task *model.Task) string {
	if task == nil || task.RuntimeHints == nil || task.RuntimeHints.StagerOverrides == nil {
		return ""
	}
	return task.RuntimeHints.StagerOverrides.StorageCredential
}

func storageCredHost(task *model.Task) string {
	if task == nil || task.RuntimeHints == nil || task.RuntimeHints.StagerOverrides == nil {
		return ""
	}
	return task.RuntimeHints.StagerOverrides.StorageCredentialHost
}

// shockJob is a job with one shock:// File input on host.
func shockJob(host string) map[string]any {
	return map[string]any{
		"in": map[string]any{"class": "File", "location": "shock://" + host + "/node/" + storageTestNode},
	}
}

// serviceSubmission makes newCredEnv's submission one by a service identity
// with a storage token (bound to storageTestHost) and no provider token.
func serviceSubmission(storageToken string) func(*model.Submission) {
	return func(s *model.Submission) {
		s.SubmittedBy = storageTestService
		s.UserToken = ""
		s.AuthProvider = string(model.ProviderService)
		s.StorageToken = storageToken
		s.StorageHost = ""
		if storageToken != "" {
			s.StorageHost = storageTestHost
		}
	}
}

// The storage credential is attached only to worker tasks that stage
// through Shock, of a service identity's submission carrying a storage
// token; never to another executor's task or a gowe:Service task, never
// without a shock:// location or destination, never for a user's
// submission. Its host comes with it.
func TestAddStorageCredential(t *testing.T) {
	tests := []struct {
		name        string
		exec        model.ExecutorType
		job         map[string]any
		dest        string
		submittedBy string
		storageTok  string
		service     bool // the task is a gowe:Service
		want        bool
	}{
		{name: "worker, shock destination", exec: model.ExecutorTypeWorker, dest: shockDest, submittedBy: storageTestService, storageTok: storageTestToken, want: true},
		{name: "worker, shock input", exec: model.ExecutorTypeWorker, job: shockJob(storageTestHost), submittedBy: storageTestService, storageTok: storageTestToken, want: true},
		{name: "worker, shock input and destination", exec: model.ExecutorTypeWorker, job: shockJob(storageTestHost), dest: shockDest, submittedBy: storageTestService, storageTok: storageTestToken, want: true},
		{name: "worker, ws input only", exec: model.ExecutorTypeWorker, job: remoteJob("ws:"), submittedBy: storageTestService, storageTok: storageTestToken},
		{name: "worker, ws destination only", exec: model.ExecutorTypeWorker, dest: "ws:///x@bvbrc/home/out/", submittedBy: storageTestService, storageTok: storageTestToken},
		{name: "worker, http input only", exec: model.ExecutorTypeWorker, job: remoteJob("https:"), submittedBy: storageTestService, storageTok: storageTestToken},
		{name: "worker, nothing to stage", exec: model.ExecutorTypeWorker, submittedBy: storageTestService, storageTok: storageTestToken},
		{name: "worker, SHOCK:// input (not lower case)", exec: model.ExecutorTypeWorker, job: remoteJob("SHOCK:"), submittedBy: storageTestService, storageTok: storageTestToken},
		{name: "worker, shock destination, no storage token", exec: model.ExecutorTypeWorker, dest: shockDest, submittedBy: storageTestService},
		{name: "worker, shock destination, user submission", exec: model.ExecutorTypeWorker, dest: shockDest, submittedBy: "alice@bvbrc", storageTok: storageTestToken},
		{name: "worker, shock destination, anonymous", exec: model.ExecutorTypeWorker, dest: shockDest, submittedBy: "anonymous", storageTok: storageTestToken},
		{name: "bvbrc, shock destination", exec: model.ExecutorTypeBVBRC, dest: shockDest, submittedBy: storageTestService, storageTok: storageTestToken},
		{name: "local, shock input", exec: model.ExecutorTypeLocal, job: shockJob(storageTestHost), submittedBy: storageTestService, storageTok: storageTestToken},
		{name: "container, shock destination", exec: model.ExecutorTypeContainer, dest: shockDest, submittedBy: storageTestService, storageTok: storageTestToken},
		{name: "subworkflow proxy, shock destination", exec: model.ExecutorTypeSubworkflow, dest: shockDest, submittedBy: storageTestService, storageTok: storageTestToken},
		{name: "worker service task, shock input: never", exec: model.ExecutorTypeWorker, job: shockJob(storageTestHost), submittedBy: storageTestService, storageTok: storageTestToken, service: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &model.Task{ExecutorType: tt.exec, Job: tt.job, RuntimeHints: &model.RuntimeHints{}}
			if tt.service {
				task.RuntimeHints.Service = &model.ServiceSpec{PortInput: "port"}
			}
			sub := &model.Submission{SubmittedBy: tt.submittedBy, StorageToken: tt.storageTok, OutputDestination: tt.dest}
			if tt.storageTok != "" {
				sub.StorageHost = storageTestHost
			}
			addStorageCredential(task, sub)
			got := storageCred(task)
			if tt.want && (got != storageTestToken || storageCredHost(task) != storageTestHost) {
				t.Fatalf("storage credential = %q for %q, want it attached for %q", got, storageCredHost(task), storageTestHost)
			}
			if !tt.want && (got != "" || storageCredHost(task) != "") {
				t.Fatalf("storage credential attached, want none")
			}
			if h := task.RuntimeHints; h.InjectBVBRCToken || h.TokenBlessingID != "" ||
				(h.StagerOverrides != nil && h.StagerOverrides.HTTPCredential != nil) {
				t.Errorf("addStorageCredential touched another credential field: %+v", h)
			}
		})
	}

	t.Run("a requeue decides afresh: a stale credential is cleared", func(t *testing.T) {
		task := &model.Task{ExecutorType: model.ExecutorTypeWorker, RuntimeHints: &model.RuntimeHints{
			StagerOverrides: &model.StagerOverrides{StorageCredential: "stale-credential", StorageCredentialHost: storageTestHost},
		}}
		addStorageCredential(task, &model.Submission{SubmittedBy: storageTestService, StorageToken: storageTestToken, StorageHost: storageTestHost})
		if storageCred(task) != "" || storageCredHost(task) != "" {
			t.Errorf("storage credential = %q, want cleared (nothing to stage)", storageCred(task))
		}
	})
}

// storageCredentialRefusal: a service task of a submission with a storage
// token, a service identity's Shock task without one, and a task whose
// Shock locations or destination name another host than the storage host
// fail before dispatch; the default port and the letter case do not make
// another host.
func TestStorageCredentialRefusal(t *testing.T) {
	const other = "other.example.org"
	tests := []struct {
		name        string
		job         map[string]any
		dest        string
		submittedBy string
		storageTok  string
		service     bool
		wantErr     string // "" = no refusal
	}{
		{name: "destination on the storage host", dest: shockDest, submittedBy: storageTestService, storageTok: storageTestToken},
		{name: "destination with the default port and upper case", dest: "shock://SHOCK.example.org:443/", submittedBy: storageTestService, storageTok: storageTestToken},
		{name: "input on the storage host", job: shockJob(storageTestHost), submittedBy: storageTestService, storageTok: storageTestToken},
		{name: "destination on another host", dest: "shock://" + other, submittedBy: storageTestService, storageTok: storageTestToken, wantErr: `Shock host "` + other + `"`},
		{name: "destination on another port", dest: "shock://" + storageTestHost + ":7445", submittedBy: storageTestService, storageTok: storageTestToken, wantErr: storageTestHost + ":7445"},
		{name: "input on another host", job: shockJob(other), dest: shockDest, submittedBy: storageTestService, storageTok: storageTestToken, wantErr: `Shock host "` + other + `"`},
		{name: "input without a host", job: map[string]any{"in": map[string]any{"class": "File", "location": "shock://" + storageTestNode}},
			submittedBy: storageTestService, storageTok: storageTestToken, wantErr: "does not name the storage host"},
		{name: "SHOCK:// input on another host", job: map[string]any{"in": map[string]any{"class": "File", "location": "SHOCK://" + other + "/node/" + storageTestNode}},
			dest: shockDest, submittedBy: storageTestService, storageTok: storageTestToken, wantErr: other},
		{name: "service task, storage token", job: shockJob(storageTestHost), submittedBy: storageTestService, storageTok: storageTestToken, service: true, wantErr: model.ServiceStorageCredentialRefused},
		{name: "service task, storage token, no Shock", submittedBy: storageTestService, storageTok: storageTestToken, service: true, wantErr: model.ServiceStorageCredentialRefused},
		{name: "service identity, Shock destination, no storage token", dest: shockDest, submittedBy: storageTestService, wantErr: model.StorageCredentialMissing},
		{name: "service identity, SHOCK:// input, no storage token", job: remoteJob("SHOCK:"), submittedBy: storageTestService, wantErr: model.StorageCredentialMissing},
		{name: "service task, service identity, Shock destination, no storage token", dest: shockDest, submittedBy: storageTestService, service: true, wantErr: model.ServiceShockStagingRefused},
		{name: "service task, service identity, shock:// input, no storage token", job: shockJob(storageTestHost), submittedBy: storageTestService, service: true, wantErr: model.ServiceShockStagingRefused},
		{name: "service identity, no Shock, no storage token", job: remoteJob("ws:"), submittedBy: storageTestService},
		{name: "user, Shock destination on another host", dest: "shock://" + other, submittedBy: "alice@bvbrc"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &model.Task{ExecutorType: model.ExecutorTypeWorker, Job: tt.job, RuntimeHints: &model.RuntimeHints{}}
			if tt.service {
				task.RuntimeHints.Service = &model.ServiceSpec{PortInput: "port"}
			}
			sub := &model.Submission{SubmittedBy: tt.submittedBy, StorageToken: tt.storageTok, OutputDestination: tt.dest}
			if tt.storageTok != "" {
				sub.StorageHost = storageTestHost
			}
			err := storageCredentialRefusal(task, sub)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected refusal: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), storageTestToken) {
				t.Errorf("refusal contains the credential: %v", err)
			}
		})
	}
}

// attachCredentials (the single entry point) attaches the storage
// credential next to, and independently of, the submitter's token, and the
// token grant never looks at it; a host mismatch fails it and attaches
// nothing.
func TestAttachCredentials_StorageCredential(t *testing.T) {
	l := &Loop{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	newTask := func(job map[string]any) *model.Task {
		return &model.Task{ExecutorType: model.ExecutorTypeWorker, Job: job, Tool: map[string]any{"class": "CommandLineTool"}}
	}
	ctx := context.Background()

	// A service identity: storage credential only, no HTTP credential.
	task := newTask(shockJob(storageTestHost))
	sub := &model.Submission{SubmittedBy: storageTestService, StorageToken: storageTestToken, StorageHost: storageTestHost}
	if err := l.attachCredentials(ctx, task, &model.Step{ID: "s"}, &model.Workflow{}, sub); err != nil {
		t.Fatalf("attachCredentials: %v", err)
	}
	if storageCred(task) != storageTestToken || storageCredHost(task) != storageTestHost ||
		task.RuntimeHints.StagerOverrides.HTTPCredential != nil || task.RuntimeHints.InjectBVBRCToken {
		t.Errorf("hints = %+v", task.RuntimeHints)
	}

	// An input on another host: refused, nothing attached.
	task = newTask(shockJob("other.example.org"))
	if err := l.attachCredentials(ctx, task, &model.Step{ID: "s"}, &model.Workflow{}, sub); err == nil ||
		!strings.Contains(err.Error(), "other.example.org") {
		t.Fatalf("attachCredentials with an input on another host: err = %v", err)
	}
	if storageCred(task) != "" {
		t.Error("a refused task got the storage credential")
	}

	// The BV-BRC executor never gets it (and fails without a user token).
	task = &model.Task{ExecutorType: model.ExecutorTypeBVBRC, Tool: map[string]any{"class": "CommandLineTool"}}
	sub = &model.Submission{SubmittedBy: storageTestService, StorageToken: storageTestToken, StorageHost: storageTestHost, OutputDestination: shockDest}
	if err := l.attachCredentials(ctx, task, &model.Step{ID: "s"}, &model.Workflow{}, sub); err == nil {
		t.Error("a BV-BRC task without a user token was not refused")
	}
	if storageCred(task) != "" {
		t.Error("a BV-BRC task got the storage credential")
	}
}

// End to end through the tick: a service identity's submission with a
// shock:// destination and a storage token gives its worker task the
// storage credential and its host (accepted by the store guard), and the UI
// requeue gives a scrubbed task it again, but refuses it once the storage
// token was purged.
func TestDispatch_StorageCredential(t *testing.T) {
	ctx := context.Background()
	e := newCredEnv(t, plainToolCWL, nil, shockDest, serviceSubmission(storageTestToken))
	task := e.run(t)
	if task.State != model.TaskStateQueued {
		t.Fatalf("state = %s, stderr = %q", task.State, task.Stderr)
	}
	if storageCred(task) != storageTestToken || storageCredHost(task) != storageTestHost || hasCredential(task) {
		t.Fatalf("hints = %+v", task.RuntimeHints)
	}

	stored, err := e.st.GetTask(ctx, task.ID)
	if err != nil || storageCred(stored) != storageTestToken || storageCredHost(stored) != storageTestHost {
		t.Fatalf("stored task: %+v %v", stored, err)
	}

	task.RuntimeHints.ScrubSecrets()
	sub, err := e.st.GetSubmission(ctx, e.subID)
	if err != nil {
		t.Fatal(err)
	}
	cp := *task
	if err := e.loop.AttachRequeueCredentials(ctx, &cp, sub); err != nil {
		t.Fatalf("AttachRequeueCredentials: %v", err)
	}
	if storageCred(&cp) != storageTestToken || storageCredHost(&cp) != storageTestHost {
		t.Errorf("requeued task has no storage credential: %+v", cp.RuntimeHints)
	}
	if storageCred(task) != "" {
		t.Error("the caller's hints were changed in place")
	}

	// After a purge (manual or retention) the requeue is refused.
	if err := e.st.PurgeSubmissionSecrets(ctx, e.subID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if sub, err = e.st.GetSubmission(ctx, e.subID); err != nil {
		t.Fatal(err)
	}
	cp = *task
	if err := e.loop.AttachRequeueCredentials(ctx, &cp, sub); err == nil || err.Error() != model.StorageCredentialMissing {
		t.Fatalf("requeue after the purge: err = %v, want %q", err, model.StorageCredentialMissing)
	}
	if storageCred(&cp) != "" {
		t.Error("a refused requeue keeps a storage credential")
	}
}

// Without a shock:// location or destination nothing is attached; a user's
// submission is unchanged.
func TestDispatch_StorageCredentialNotNeeded(t *testing.T) {
	tests := []struct {
		name string
		dest string
		mods []func(*model.Submission)
	}{
		{"service, no shock destination", "", []func(*model.Submission){serviceSubmission(storageTestToken)}},
		{"user, shock destination", shockDest, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newCredEnv(t, plainToolCWL, nil, tt.dest, tt.mods...)
			task := e.run(t)
			if task.State != model.TaskStateQueued {
				t.Fatalf("state = %s, stderr = %q", task.State, task.Stderr)
			}
			if storageCred(task) != "" {
				t.Errorf("storage credential attached: %+v", task.RuntimeHints)
			}
		})
	}
}

// A service identity's Shock task fails before dispatch when the submission
// carries no storage token, and when the destination names another host.
func TestDispatch_StorageCredentialRefused(t *testing.T) {
	tests := []struct {
		name    string
		dest    string
		mods    []func(*model.Submission)
		wantErr string
	}{
		{"service, shock destination, no storage token", shockDest, []func(*model.Submission){serviceSubmission("")}, model.StorageCredentialMissing},
		{"service, shock destination on another host", "shock://other.example.org", []func(*model.Submission){serviceSubmission(storageTestToken)}, `"other.example.org"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newCredEnv(t, plainToolCWL, nil, tt.dest, tt.mods...)
			task := e.run(t)
			if task.State != model.TaskStateFailed || !strings.Contains(task.Stderr, tt.wantErr) {
				t.Fatalf("state = %s, stderr = %q; want FAILED with %q", task.State, task.Stderr, tt.wantErr)
			}
			if storageCred(task) != "" || hasCredential(task) {
				t.Errorf("a refused task carries a credential: %+v", task.RuntimeHints)
			}
		})
	}
}

// The retry re-attach (reattachCredentialsForRetry) gives the storage
// credential back to a task scrubbed at its failure, and fails the retry
// with the missing-credential message once the storage token was purged.
func TestRetry_ReattachesStorageCredential(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*credEnv, *model.Task) {
		e := newCredEnv(t, plainToolCWL, nil, shockDest, serviceSubmission(storageTestToken))
		task := e.run(t)
		if task.State != model.TaskStateQueued || storageCred(task) != storageTestToken {
			t.Fatalf("dispatch: state=%s stderr=%q", task.State, task.Stderr)
		}
		// The terminal scrub + RETRYING that follows a failed attempt.
		task.RuntimeHints.ScrubSecrets()
		task.State = model.TaskStateRetrying
		if err := e.st.UpdateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		task, err := e.st.GetTask(ctx, task.ID)
		if err != nil || storageCred(task) != "" {
			t.Fatalf("scrubbed task: %+v %v", task, err)
		}
		task.State = model.TaskStateScheduled // as claimed by resubmitRetrying
		e.loop.cache = newTickCache()
		return e, task
	}

	t.Run("storage token present", func(t *testing.T) {
		e, task := setup(t)
		if failed := e.loop.reattachCredentialsForRetry(ctx, task); failed {
			t.Fatalf("retry failed: %s", task.Stderr)
		}
		if storageCred(task) != storageTestToken || storageCredHost(task) != storageTestHost {
			t.Errorf("retry did not re-attach: %+v", task.RuntimeHints)
		}
	})
	t.Run("storage token purged", func(t *testing.T) {
		e, task := setup(t)
		if err := e.st.PurgeSubmissionSecrets(ctx, e.subID, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if failed := e.loop.reattachCredentialsForRetry(ctx, task); !failed {
			t.Fatal("a retry without the storage token was not refused")
		}
		got, err := e.st.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != model.TaskStateFailed || got.Stderr != model.StorageCredentialMissing || storageCred(got) != "" {
			t.Errorf("state=%s stderr=%q credential set %v", got.State, got.Stderr, storageCred(got) != "")
		}
	})
}

// storageScatterCWL: a scatter step over Files run on the worker executor.
const storageScatterCWL = `
cwlVersion: v1.2
$graph:
  - id: main
    class: Workflow
    requirements:
      - class: ScatterFeatureRequirement
    inputs:
      files: File[]
    outputs: []
    steps:
      s1:
        run: "#cat-tool"
        scatter: f
        in:
          f: files
        out: [out]
  - id: cat-tool
    class: CommandLineTool
    baseCommand: cat
    hints:
      "gowe:Execution":
        executor: worker
    inputs:
      f:
        type: File
        inputBinding:
          position: 1
    outputs:
      out:
        type: string
`

// Scatter dispatch (dispatchScatterStep) attaches the storage credential to
// every iteration, and fails an iteration whose input names another host.
func TestDispatch_ScatterStorageCredential(t *testing.T) {
	ctx := context.Background()
	shockFile := func(host, node string) map[string]any {
		return map[string]any{"class": "File", "location": "shock://" + host + "/node/" + node}
	}
	withFiles := func(files ...any) func(*model.Submission) {
		return func(s *model.Submission) { s.Inputs = map[string]any{"files": files} }
	}
	const node2 = "7d0e5a4b-1c2f-4e3d-8b9a-0f1e2d3c4b5a"

	t.Run("every iteration on the storage host", func(t *testing.T) {
		e := newCredEnv(t, storageScatterCWL, nil, shockDest, serviceSubmission(storageTestToken),
			withFiles(shockFile(storageTestHost, storageTestNode), shockFile(storageTestHost, node2)))
		e.run(t)
		tasks, err := e.st.ListTasksBySubmission(ctx, e.subID)
		if err != nil {
			t.Fatal(err)
		}
		if len(tasks) != 2 {
			t.Fatalf("tasks = %d, want 2 iterations", len(tasks))
		}
		for _, task := range tasks {
			if task.State != model.TaskStateQueued || storageCred(task) != storageTestToken || storageCredHost(task) != storageTestHost {
				t.Errorf("iteration %d: state=%s stderr=%q credential set %v host %q",
					task.ScatterIndex, task.State, task.Stderr, storageCred(task) != "", storageCredHost(task))
			}
		}
	})

	t.Run("iterations on another host", func(t *testing.T) {
		e := newCredEnv(t, storageScatterCWL, nil, shockDest, serviceSubmission(storageTestToken),
			withFiles(shockFile("other.example.org", storageTestNode), shockFile("other.example.org", node2)))
		e.run(t)
		si := getStepInstancesByStep(t, e.st, e.subID)["s1"]
		if si == nil || si.State != model.StepStateFailed || !strings.Contains(si.Error, "other.example.org") {
			t.Fatalf("step = %+v, want FAILED naming the other host", si)
		}
		tasks, err := e.st.ListTasksBySubmission(ctx, e.subID)
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range tasks {
			if task.State != model.TaskStateFailed || storageCred(task) != "" {
				t.Errorf("iteration %d: state=%s credential set %v", task.ScatterIndex, task.State, storageCred(task) != "")
			}
		}
	})
}

// The retention sweep clears a storage token by the submission's secrets
// policy, also when it is the submission's only secret, with the tasks'
// copies. Under "keep" it clears only the storage token, after
// StorageTokenKeepTTL, without marking the secrets purged.
func TestSweepSecretsRetention_StorageToken(t *testing.T) {
	sched, st := testSetup(t)
	sched.config.StorageTokenKeepTTL = time.Hour
	ctx := context.Background()
	now := time.Now().UTC()
	mk := func(id, policy string, ended time.Time) {
		t.Helper()
		sub := &model.Submission{ID: id, WorkflowID: "wf_x", WorkflowName: "x", State: model.SubmissionStateCompleted,
			Inputs: map[string]any{}, Outputs: map[string]any{}, Labels: map[string]string{},
			SubmittedBy: storageTestService, StorageToken: storageTestToken, StorageHost: storageTestHost, SecretsRetention: policy,
			Secrets: map[string]string{"API_KEY": "kept"}, SecretNames: []string{"API_KEY"},
			CreatedAt: ended, CompletedAt: &ended}
		if err := st.CreateSubmission(ctx, sub); err != nil {
			t.Fatal(err)
		}
		task := &model.Task{ID: "task_" + id, SubmissionID: id, StepID: "s", State: model.TaskStateSuccess,
			ExecutorType: model.ExecutorTypeWorker, Inputs: map[string]any{}, Outputs: map[string]any{}, ScatterIndex: -1, CreatedAt: ended,
			RuntimeHints: &model.RuntimeHints{StagerOverrides: &model.StagerOverrides{StorageCredential: storageTestToken, StorageCredentialHost: storageTestHost}}}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	mk("sub_ret_terminal", "on_terminal", now)
	mk("sub_ret_keep", "keep", now)
	mk("sub_ret_keep_old", "keep", now.Add(-2*time.Hour))

	sched.sweepSecretsRetention(ctx, now)

	tests := []struct {
		id              string
		wantKept        bool // the storage token
		wantSecretsKept bool
	}{
		{"sub_ret_terminal", false, false},
		{"sub_ret_keep", true, true},
		{"sub_ret_keep_old", false, true},
	}
	for _, tt := range tests {
		sub, err := st.GetSubmission(ctx, tt.id)
		if err != nil || sub == nil {
			t.Fatalf("%s: %v", tt.id, err)
		}
		if (sub.StorageToken != "") != tt.wantKept || (sub.StorageHost != "") != tt.wantKept {
			t.Errorf("%s: storage token kept = %v (host %q), want %v", tt.id, sub.StorageToken != "", sub.StorageHost, tt.wantKept)
		}
		if !tt.wantKept && sub.StorageTokenPurgedAt == nil {
			t.Errorf("%s: the cleared storage token is not recorded", tt.id)
		}
		if (sub.SecretsState() == "present") != tt.wantSecretsKept {
			t.Errorf("%s: secrets state %s, want kept %v", tt.id, sub.SecretsState(), tt.wantSecretsKept)
		}
		task, err := st.GetTask(ctx, "task_"+tt.id)
		if err != nil || task == nil {
			t.Fatalf("task of %s: %v", tt.id, err)
		}
		if (storageCred(task) != "") != tt.wantKept {
			t.Errorf("task of %s: storage credential kept = %v, want %v", tt.id, storageCred(task) != "", tt.wantKept)
		}
	}

	// Without a configured TTL, "keep" keeps the storage token for 720h.
	if got := (&Loop{}).storageTokenKeepTTL(); got != 720*time.Hour {
		t.Errorf("default storage token keep TTL = %s, want 720h", got)
	}
}

// A child submission inherits the storage token and its host, like the
// user's token.
func TestCreateChildSubmission_InheritsStorageToken(t *testing.T) {
	sched, st := testSetup(t)
	sched.cache = newTickCache()
	ctx := context.Background()
	graph, err := parser.New(sched.logger).ParseGraph([]byte(serviceSubwfCWL("")))
	if err != nil {
		t.Fatal(err)
	}
	subGraph := graph.SubWorkflows["svc-wf"]
	if subGraph == nil {
		t.Fatal("sub-workflow svc-wf not found")
	}
	parentTask := &model.Task{ID: "task_" + uuid.New().String(), StepID: "subwf_step"}
	parentSub := &model.Submission{ID: "sub_parent", Labels: map[string]string{}, OutputDestination: shockDest,
		SubmittedBy: storageTestService, StorageToken: storageTestToken, StorageHost: storageTestHost}
	child, err := sched.createChildSubmission(ctx, parentTask, subGraph, map[string]any{"port": 1}, parentSub,
		&model.Workflow{ID: "wf_parent", RawCWL: serviceSubwfCWL("")})
	if err != nil {
		t.Fatal(err)
	}
	if child.StorageToken != storageTestToken || child.StorageHost != storageTestHost || child.SubmittedBy != storageTestService {
		t.Errorf("child: storage token set %v, host %q, submitted_by %q", child.StorageToken != "", child.StorageHost, child.SubmittedBy)
	}
	stored, err := st.GetSubmission(ctx, child.ID)
	if err != nil || stored == nil || stored.StorageToken != storageTestToken || stored.StorageHost != storageTestHost {
		t.Fatalf("stored child: %v %v", stored, err)
	}
}
