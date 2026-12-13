package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/me/gowe/internal/config"
	"github.com/me/gowe/internal/executor"
	"github.com/me/gowe/internal/scheduler"
	"github.com/me/gowe/pkg/model"
)

// Server host executors (local, container, apptainer, unknown types) are for
// server admins and, as --anonymous-executors allows, the anonymous user.

func TestHostExecutorPolicy(t *testing.T) {
	const svcUser = "model-router@service.gowe"
	admins := NewAdminConfig(nil, "GOWE_TEST_ADMINS_UNSET_VAR", "")
	admins.WithCLIAdmins([]string{"admin", svcUser}) // a service identity is never an admin, even listed
	anonLocal := &AnonymousConfig{Enabled: true, AllowedExecutors: []model.ExecutorType{model.ExecutorTypeLocal, model.ExecutorTypeWorker}}
	anonOff := &AnonymousConfig{Enabled: false, AllowedExecutors: []model.ExecutorType{model.ExecutorTypeLocal}}

	tests := []struct {
		name   string
		admins *AdminConfig
		anon   *AnonymousConfig
		user   string
		exec   model.ExecutorType
		want   bool
	}{
		{"admin, local", admins, anonLocal, "admin", model.ExecutorTypeLocal, true},
		{"admin, apptainer", admins, anonLocal, "admin", model.ExecutorTypeApptainer, true},
		{"plain user, local", admins, anonLocal, "tester", model.ExecutorTypeLocal, false},
		{"plain user, container", admins, anonLocal, "tester", model.ExecutorTypeContainer, false},
		{"plain user, unknown type", admins, anonLocal, "tester", "no-such-executor", false},
		{"plain user, worker", admins, anonLocal, "tester", model.ExecutorTypeWorker, true},
		{"plain user, bvbrc", admins, anonLocal, "tester", model.ExecutorTypeBVBRC, true},
		{"plain user, subworkflow", admins, anonLocal, "tester", model.ExecutorTypeSubworkflow, true},
		{"empty username, local", admins, anonLocal, "", model.ExecutorTypeLocal, false},
		{"service identity listed as admin, local", admins, anonLocal, svcUser, model.ExecutorTypeLocal, false},
		{"anonymous, listed type", admins, anonLocal, "anonymous", model.ExecutorTypeLocal, true},
		{"anonymous, unlisted type", admins, anonLocal, "anonymous", model.ExecutorTypeApptainer, false},
		{"anonymous, access disabled", admins, anonOff, "anonymous", model.ExecutorTypeLocal, false},
		{"anonymous, no anonymous config", admins, nil, "anonymous", model.ExecutorTypeLocal, false},
		{"no admin config: nobody is admin", nil, anonLocal, "admin", model.ExecutorTypeLocal, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hostExecutorPolicy(tt.admins, tt.anon)(tt.user, tt.exec); got != tt.want {
				t.Errorf("allowed(%q, %q) = %v, want %v", tt.user, tt.exec, got, tt.want)
			}
		})
	}
}

// New gives the scheduler the same decision the handlers use, built from the
// server's admin and anonymous options: cmd/server cannot leave the
// authoritative dispatch check unwired.
func TestNew_WiresHostExecutorPolicyIntoScheduler(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	_, st := testServerWithStore()
	loop := scheduler.NewLoop(st, executor.NewRegistry(logger), scheduler.DefaultConfig(), logger)
	if !loop.HostExecutorAllowed("tester", model.ExecutorTypeLocal) {
		t.Fatal("setup: an unwired loop must allow everything")
	}
	admins := NewAdminConfig(nil, "GOWE_TEST_ADMINS_UNSET_VAR", "")
	admins.WithCLIAdmins([]string{"admin"})
	New(config.DefaultServerConfig(), st, loop, logger, WithAdminConfig(admins))

	if loop.HostExecutorAllowed("tester", model.ExecutorTypeLocal) {
		t.Error("after New, a plain user may still use the local executor")
	}
	if !loop.HostExecutorAllowed("admin", model.ExecutorTypeLocal) {
		t.Error("after New, an admin may not use the local executor")
	}
	if !loop.HostExecutorAllowed("tester", model.ExecutorTypeWorker) {
		t.Error("after New, a plain user may not use the worker executor")
	}
}

// exprOnlyCWL's only step is an ExpressionTool (run by the scheduler).
const exprOnlyCWL = `cwlVersion: v1.2
$graph:
  - id: expr
    class: ExpressionTool
    requirements:
      - class: InlineJavascriptRequirement
    inputs: {}
    outputs:
      out: string
    expression: "${return {'out': 'x'};}"
  - id: main
    class: Workflow
    requirements:
      - class: InlineJavascriptRequirement
    inputs: {}
    outputs: {}
    steps:
      s:
        run: "#expr"
        in: {}
        out: [out]
`

func TestCreateSubmission_HostExecutor(t *testing.T) {
	admins := NewAdminConfig(nil, "GOWE_TEST_ADMINS_UNSET_VAR", "")
	admins.WithCLIAdmins([]string{"admin"})
	srv := testServer(WithAdminConfig(admins))
	localWF := createTestWorkflow(t, srv) // steps with executor: local
	exprWF, _ := tcRegister(t, srv, exprOnlyCWL)

	tests := []struct {
		name     string
		wfID     string
		token    string // "" = anonymous
		wantCode int
	}{
		{"plain user, local steps: 403", localWF, userAuthToken, http.StatusForbidden},
		{"admin, local steps: accepted", localWF, adminAuthToken, http.StatusCreated},
		{"anonymous, local listed: accepted", localWF, "", http.StatusCreated},
		{"plain user, expression tool: accepted", exprWF, userAuthToken, http.StatusCreated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{"workflow_id": tt.wfID, "inputs": map[string]any{"reads_r1": "test.fastq"}})
			var code int
			var env envelope
			if tt.token == "" {
				w, e := doPost(t, srv, "/api/v1/submissions/", string(body))
				code, env = w.Code, e
			} else {
				w, e := doPostAs(t, srv, "/api/v1/submissions/", string(body), tt.token)
				code, env = w.Code, e
			}
			if code != tt.wantCode {
				t.Fatalf("status = %d, want %d: %+v", code, tt.wantCode, env.Error)
			}
			if tt.wantCode == http.StatusForbidden &&
				(env.Error == nil || env.Error.Code != model.ErrForbidden || env.Error.Message != model.HostExecutorDenied) {
				t.Errorf("error = %+v, want %s %q", env.Error, model.ErrForbidden, model.HostExecutorDenied)
			}
		})
	}
}
