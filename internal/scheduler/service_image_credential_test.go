package scheduler

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// serviceImageCWL is a one-step service workflow (step s, group llm) whose
// tool runs image (a shock:// dockerPull gets its gowe:Image pin), with an
// int port and an optional File data input.
func serviceImageCWL(image string) string {
	pin := ""
	if strings.HasPrefix(image, "shock://") {
		pin = "      gowe:Image:\n        sha256: " + shockImgSHA + "\n        size_bytes: 1024\n"
	}
	return `cwlVersion: v1.2
$namespaces:
  gowe: https://github.com/wilke/GoWe#
$graph:
  - id: srv
    class: CommandLineTool
    baseCommand: [serve]
    inputs:
      port:
        type: int
      data:
        type: File?
    outputs: []
    requirements:
      DockerRequirement:
        dockerPull: "` + image + `"
    hints:
` + pin + `      gowe:Execution:
        worker_group: llm
      gowe:Service:
        port_input: port
  - id: main
    class: Workflow
    inputs:
      port: int
      data: File?
    outputs: []
    steps:
      s:
        run: "#srv"
        in:
          port: port
          data: data
        out: []
`
}

// A gowe:Service gets its submission's storage credential only to fetch its
// container image: a service identity's service whose image is a Shock node
// on the storage host, staging nothing else through Shock. Every neighbour
// fails before dispatch with a precise reason, and a user's service is
// unchanged (its token fetches the image).
func TestDispatch_ServiceImageCredential(t *testing.T) {
	onHost := "shock://" + storageTestHost + "/node/" + storageTestNode
	shockData := map[string]any{"class": "File", "location": onHost}
	tests := []struct {
		name     string
		image    string
		data     any
		dest     string
		mods     []func(*model.Submission)
		wantErr  string // "" = QUEUED
		wantCred bool   // storage credential attached
		wantTok  bool   // user token attached
	}{
		{name: "service identity, Shock image on the storage host", image: onHost,
			mods: []func(*model.Submission){serviceSubmission(storageTestToken)}, wantCred: true},
		{name: "service identity, Shock image on the storage host with :443", image: "shock://" + storageTestHost + ":443/node/" + storageTestNode,
			mods: []func(*model.Submission){serviceSubmission(storageTestToken)}, wantCred: true},
		{name: "service identity, Shock image on another host", image: "shock://other.example.org/node/" + storageTestNode,
			mods: []func(*model.Submission){serviceSubmission(storageTestToken)}, wantErr: model.ServiceStorageCredentialRefused},
		{name: "service identity, storage token, no Shock image", image: "vllm.sif",
			mods: []func(*model.Submission){serviceSubmission(storageTestToken)}, wantErr: model.ServiceStorageCredentialRefused},
		{name: "service identity, Shock image, no storage token", image: onHost,
			mods: []func(*model.Submission){serviceSubmission("")}, wantErr: model.ServiceShockImageRefused},
		{name: "service identity, Shock image, shock:// input", image: onHost, data: shockData,
			mods: []func(*model.Submission){serviceSubmission(storageTestToken)}, wantErr: model.ServiceShockStagingRefused},
		{name: "service identity, Shock image, shock:// destination", image: onHost, dest: shockDest,
			mods: []func(*model.Submission){serviceSubmission(storageTestToken)}, wantErr: model.ServiceShockStagingRefused},
		{name: "service identity, no storage token, shock:// input", image: "vllm.sif", data: shockData,
			mods: []func(*model.Submission){serviceSubmission("")}, wantErr: model.ServiceShockStagingRefused},
		{name: "service identity, no Shock at all", image: "vllm.sif",
			mods: []func(*model.Submission){serviceSubmission("")}},
		{name: "user, Shock image", image: onHost, wantTok: true},
		{name: "user, storage token (never accepted by the API)", image: onHost, wantErr: model.StorageTokenServiceOnly,
			mods: []func(*model.Submission){func(s *model.Submission) { s.StorageToken, s.StorageHost = storageTestToken, storageTestHost }}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputs := map[string]any{"port": 8000}
			if tt.data != nil {
				inputs["data"] = tt.data
			}
			mods := append([]func(*model.Submission){func(s *model.Submission) { s.Inputs = inputs }}, tt.mods...)
			e := newCredEnv(t, serviceImageCWL(tt.image), nil, tt.dest, mods...)
			task := e.run(t)
			if !task.IsService {
				t.Fatalf("task is not a service: %+v", task)
			}
			if tt.wantErr != "" {
				if task.State != model.TaskStateFailed || !strings.Contains(task.Stderr, tt.wantErr) {
					t.Fatalf("state = %s, stderr = %q; want FAILED with %q", task.State, task.Stderr, tt.wantErr)
				}
				if storageCred(task) != "" || hasCredential(task) || strings.Contains(task.Stderr, storageTestToken) {
					t.Errorf("a refused service carries or names a credential: %+v", task.RuntimeHints)
				}
				return
			}
			if task.State != model.TaskStateQueued {
				t.Fatalf("state = %s, stderr = %q; want QUEUED", task.State, task.Stderr)
			}
			if got := storageCred(task) == storageTestToken && storageCredHost(task) == storageTestHost; got != tt.wantCred {
				t.Errorf("storage credential attached = %v, want %v (%+v)", got, tt.wantCred, task.RuntimeHints.StagerOverrides)
			}
			if !tt.wantCred && storageCred(task) != "" {
				t.Error("unexpected storage credential")
			}
			if got := hasCredential(task); got != tt.wantTok {
				t.Errorf("user token attached = %v, want %v", got, tt.wantTok)
			}
			if task.RuntimeHints.InjectBVBRCToken {
				t.Error("token injection set on a service")
			}
		})
	}
}

// The scheduler's decision for a service task, unit by unit: the storage
// credential is attached exactly when serviceStorageCredentialRefusal lets
// it through with a storage token.
func TestServiceStorageCredential_Unit(t *testing.T) {
	svc := func(host string, job map[string]any) *model.Task {
		task := imageTask(model.ExecutorTypeWorker, host, true)
		if host == "" {
			task.RuntimeHints.Image = nil
		}
		task.Job = job
		return task
	}
	tests := []struct {
		name     string
		task     *model.Task
		sub      *model.Submission
		wantErr  string
		wantCred bool
	}{
		{"image on the storage host", svc(storageTestHost, nil),
			&model.Submission{SubmittedBy: storageTestService, StorageToken: storageTestToken, StorageHost: storageTestHost}, "", true},
		{"image on another host", svc("other.example.org", nil),
			&model.Submission{SubmittedBy: storageTestService, StorageToken: storageTestToken, StorageHost: storageTestHost}, `Shock host "other.example.org"`, false},
		{"no image", svc("", nil),
			&model.Submission{SubmittedBy: storageTestService, StorageToken: storageTestToken, StorageHost: storageTestHost}, model.ServiceStorageCredentialRefused, false},
		{"SHOCK:// path in the job", svc(storageTestHost, map[string]any{"d": map[string]any{"class": "File", "path": "SHOCK://" + storageTestHost + "/node/x"}}),
			&model.Submission{SubmittedBy: storageTestService, StorageToken: storageTestToken, StorageHost: storageTestHost}, model.ServiceShockStagingRefused, false},
		{"Shock destination", svc(storageTestHost, nil),
			&model.Submission{SubmittedBy: storageTestService, StorageToken: storageTestToken, StorageHost: storageTestHost, OutputDestination: "Shock://" + storageTestHost}, model.ServiceShockStagingRefused, false},
		{"anonymous with a storage token", svc(storageTestHost, nil),
			&model.Submission{SubmittedBy: "anonymous", StorageToken: storageTestToken, StorageHost: storageTestHost}, model.StorageTokenServiceOnly, false},
		{"user with a storage token", svc(storageTestHost, nil),
			&model.Submission{SubmittedBy: "alice@bvbrc", UserToken: credTestToken, StorageToken: storageTestToken, StorageHost: storageTestHost}, model.StorageTokenServiceOnly, false},
		{"user without a storage token", svc(storageTestHost, nil),
			&model.Submission{SubmittedBy: "alice@bvbrc", UserToken: credTestToken}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := storageCredentialRefusal(tt.task, tt.sub)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if strings.Contains(err.Error(), storageTestToken) {
					t.Errorf("refusal names the credential: %v", err)
				}
				if taskNeedsStorageCredential(tt.task, tt.sub) {
					t.Error("a refused service would get the credential")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			addStorageCredential(tt.task, tt.sub)
			if got := storageCred(tt.task) != ""; got != tt.wantCred {
				t.Errorf("credential attached = %v, want %v", got, tt.wantCred)
			}
		})
	}
}

// checkoutOnCreateStore checks the new task out to a service-mode worker
// right after CreateTask, before the scheduler writes its submit outcome:
// the race persistSubmitOutcome must survive.
type checkoutOnCreateStore struct {
	store.Store
	checkedOut *model.Task
}

func (s *checkoutOnCreateStore) CreateTask(ctx context.Context, task *model.Task) error {
	if err := s.Store.CreateTask(ctx, task); err != nil {
		return err
	}
	got, err := s.Store.CheckoutTask(ctx, "wrk_svc_img", "llm", model.RuntimeApptainer)
	if err != nil {
		return fmt.Errorf("test checkout: %w", err)
	}
	s.checkedOut = got
	return nil
}

// Dispatch, checkout and the scheduler's post-submit write, end to end: the
// worker's answer carries the storage credential, the scheduler's stale
// QUEUED write is discarded without an ERROR, and neither the task row nor
// the submission row holds the credential afterwards.
func TestDispatch_ServiceImageCredentialCheckout(t *testing.T) {
	ctx := context.Background()
	onHost := "shock://" + storageTestHost + "/node/" + storageTestNode
	e := newCredEnv(t, serviceImageCWL(onHost), nil, "",
		func(s *model.Submission) { s.Inputs = map[string]any{"port": 8000} }, serviceSubmission(storageTestToken))
	var logs bytes.Buffer
	e.loop.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	now := time.Now().UTC()
	fetch := true
	if err := e.st.CreateWorker(ctx, &model.Worker{ID: "wrk_svc_img", Name: "svc", Group: "llm", State: model.WorkerStateOnline,
		Runtime: model.RuntimeApptainer, Labels: map[string]string{}, LastSeen: now, RegisteredAt: now, ServiceMode: true,
		ArtifactFetch: &fetch, ShockHosts: []string{storageTestHost}}); err != nil {
		t.Fatal(err)
	}
	wrap := &checkoutOnCreateStore{Store: e.st}
	e.loop.store = wrap

	task := e.run(t)
	if wrap.checkedOut == nil || wrap.checkedOut.ID != task.ID {
		t.Fatalf("checkout answer = %+v, want task %s", wrap.checkedOut, task.ID)
	}
	if storageCred(wrap.checkedOut) != storageTestToken || storageCredHost(wrap.checkedOut) != storageTestHost {
		t.Errorf("checkout answer without the storage credential: %+v", wrap.checkedOut.RuntimeHints.StagerOverrides)
	}
	if task.State != model.TaskStateRunning || task.ExternalID != "wrk_svc_img" {
		t.Errorf("task = %s on %q, want RUNNING on the worker", task.State, task.ExternalID)
	}
	if storageCred(task) != "" || storageCredHost(task) != "" {
		t.Errorf("task row holds the storage credential: %+v", task.RuntimeHints.StagerOverrides)
	}
	sub, err := e.st.GetSubmission(ctx, e.subID)
	if err != nil || sub == nil {
		t.Fatalf("GetSubmission: %v", err)
	}
	if sub.StorageToken != "" || sub.StorageHost != "" || sub.StorageTokenPurgedAt == nil {
		t.Errorf("submission storage token kept (%v), host %q, purged_at %v", sub.StorageToken != "", sub.StorageHost, sub.StorageTokenPurgedAt)
	}
	if strings.Contains(logs.String(), "persist submit outcome") || strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("the scheduler logged an error:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), storageTestToken) {
		t.Error("the scheduler log contains the storage credential")
	}
}

// storageGuardStore refuses every CreateTask with err, as the store's
// storage-credential guard does when it disagrees with attachCredentials.
type storageGuardStore struct {
	store.Store
	err   error
	calls int
}

func (s *storageGuardStore) CreateTask(_ context.Context, task *model.Task) error {
	s.calls++
	return fmt.Errorf("task %s: %w", task.ID, s.err)
}

// A store guard refusal of the task's storage credential fails the step
// once with a clear message instead of an error on every tick.
func TestDispatch_StorageCredentialGuardFailsStep(t *testing.T) {
	onHost := "shock://" + storageTestHost + "/node/" + storageTestNode
	for _, guardErr := range []error{store.ErrStorageCredentialNotServiceImage, store.ErrStorageCredentialNotService, store.ErrStorageCredentialNotSubmissions} {
		t.Run(guardErr.Error(), func(t *testing.T) {
			ctx := context.Background()
			e := newCredEnv(t, serviceImageCWL(onHost), nil, "",
				func(s *model.Submission) { s.Inputs = map[string]any{"port": 8000} }, serviceSubmission(storageTestToken))
			guard := &storageGuardStore{Store: e.st, err: guardErr}
			e.loop.store = guard
			for i := 0; i < 4; i++ {
				if err := e.loop.Tick(ctx); err != nil {
					t.Fatalf("tick %d: %v", i, err)
				}
			}
			sis, err := e.st.ListStepsBySubmission(ctx, e.subID)
			if err != nil || len(sis) != 1 {
				t.Fatalf("step instances = %v, %v", sis, err)
			}
			if si := sis[0]; si.State != model.StepStateFailed || !strings.Contains(si.Error, "storage credential was refused") ||
				!strings.Contains(si.Error, guardErr.Error()) || strings.Contains(si.Error, storageTestToken) {
				t.Errorf("step = %s %q, want FAILED naming the refusal", si.State, si.Error)
			}
			if guard.calls != 1 {
				t.Errorf("CreateTask calls = %d, want 1 (not dispatched again)", guard.calls)
			}
			if sub, _ := e.st.GetSubmission(ctx, e.subID); sub == nil || sub.State != model.SubmissionStateFailed {
				t.Errorf("submission = %+v, want FAILED", sub)
			}
		})
	}
}
