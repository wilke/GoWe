package server

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// GET /api/v1/services: who sees which services (ListServices).

const servicesPath = "/api/v1/services"

type serviceListBody struct {
	Services []model.ServiceListEntry `json:"services"`
}

// seedListedService stores a RUNNING submission subID by owner and a QUEUED
// service task id of it in group (stderr as given).
func seedListedService(t *testing.T, st store.Store, subID, id, owner, group, stderr string, hints *model.RuntimeHints) {
	t.Helper()
	ctx := context.Background()
	sub := &model.Submission{
		ID: subID, WorkflowID: "wf_" + subID, WorkflowName: "wf-" + subID, State: model.SubmissionStateRunning,
		Inputs: map[string]any{}, Outputs: map[string]any{}, Labels: map[string]string{"project": subID},
		SubmittedBy: owner, CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateSubmission(ctx, sub); err != nil {
		t.Fatal(err)
	}
	if hints == nil {
		hints = &model.RuntimeHints{}
	}
	hints.WorkerGroup = group
	hints.Service = &model.ServiceSpec{PortInput: "port"}
	tk := &model.Task{
		ID: id, SubmissionID: subID, StepID: "s", State: model.TaskStateQueued,
		ExecutorType: model.ExecutorTypeWorker, Stderr: stderr,
		Inputs: map[string]any{}, Outputs: map[string]any{}, Job: map[string]any{}, ScatterIndex: -1,
		RuntimeHints: hints, CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}
}

func serviceIDs(t *testing.T, env envelope) string {
	t.Helper()
	body := decode[serviceListBody](t, env)
	ids := make([]string, len(body.Services))
	for i, e := range body.Services {
		ids[i] = e.TaskID
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

// The visibility matrix: admin all; a user their own submissions' services
// plus those of the groups they manage; a service identity only its own;
// anonymous 401.
func TestListServices_Visibility(t *testing.T) {
	srv, st, _ := newManagedGroupServer(t) // g: manager mgr; h: no manager
	robotToken, _ := mintServiceToken(t, st, "robot", nil)
	robot := model.ServiceUsername("robot")
	seedListedService(t, st, "sub_own", "svc_own", "plain", "h", "", nil)
	seedListedService(t, st, "sub_g", "svc_g", "alice", "g", "", nil)
	seedListedService(t, st, "sub_robot", "svc_robot", robot, "g", "", nil)
	seedListedService(t, st, "sub_other", "svc_other", "bob", "h", "", nil)
	seedListedService(t, st, "sub_mgr", "svc_mgr", "mgr", "h", "", nil) // the manager's own, in a group mgr does not manage

	tests := []struct {
		name  string
		token string
		code  int
		want  string
	}{
		{"admin", adminAuthToken, http.StatusOK, "svc_g,svc_mgr,svc_other,svc_own,svc_robot"},
		{"owner", plainToken, http.StatusOK, "svc_own"},
		{"group manager who also owns one elsewhere", mgrToken, http.StatusOK, "svc_g,svc_mgr,svc_robot"},
		{"other user", "un=carol|tokenid=t-carol|expiry=4102444800|sig=c", http.StatusOK, ""},
		{"service identity", robotToken, http.StatusOK, "svc_robot"},
		{"anonymous", "", http.StatusUnauthorized, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, env := mgDo(t, srv, "GET", servicesPath, "", tt.token)
			if w.Code != tt.code {
				t.Fatalf("GET = %d %s, want %d", w.Code, w.Body.String(), tt.code)
			}
			if tt.code != http.StatusOK {
				return
			}
			if !strings.Contains(string(env.Data), `"services":[`) {
				t.Errorf("services must be a list, got %s", env.Data)
			}
			if got := serviceIDs(t, env); got != tt.want {
				t.Errorf("services = %q, want %q", got, tt.want)
			}
		})
	}
}

// The reason masks the task's credential and secrets, is cut to 300
// characters, and no secret field reaches the answer.
func TestListServices_ReasonScrubbed(t *testing.T) {
	srv, st, _ := newManagedGroupServer(t)
	const token = "bearer-secret-token-0123456789"
	const secret = "hf-secret-value-98765"
	hints := &model.RuntimeHints{
		StagerOverrides: &model.StagerOverrides{HTTPCredential: &model.HTTPCredential{Type: "bearer", Token: token}},
		Secrets:         map[string]string{"HF_TOKEN": secret},
	}
	stderr := "INFO starting\nlogin failed for " + token + " / " + secret + " " + strings.Repeat("y", 500) + "\n\n"
	seedListedService(t, st, "sub_own", "svc_own", "plain", "h", stderr, hints)

	w, env := mgDo(t, srv, "GET", servicesPath, "", plainToken)
	if w.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", w.Code, w.Body.String())
	}
	raw := string(env.Data)
	for _, s := range []string{token, secret, "secrets", "http_credential", "runtime_hints", "INFO starting"} {
		if strings.Contains(raw, s) {
			t.Errorf("answer contains %q: %s", s, raw)
		}
	}
	body := decode[serviceListBody](t, env)
	if len(body.Services) != 1 {
		t.Fatalf("services = %+v", body.Services)
	}
	r := body.Services[0].Reason
	if !strings.HasPrefix(r, "login failed for [REDACTED] / [REDACTED] y") {
		t.Errorf("reason = %q", r)
	}
	if n := len([]rune(r)); n != model.MaxServiceReasonRunes {
		t.Errorf("reason has %d characters, want %d", n, model.MaxServiceReasonRunes)
	}
}

// A service whose submission row is gone is seen by a server admin only:
// not by its former owner, not by a manager of its group.
func TestListServices_SubmissionRowGone(t *testing.T) {
	srv, st, raw := newFileManagedGroupServer(t) // g: manager mgr
	seedListedService(t, st, "sub_gone", "svc_gone", "plain", "g", "", nil)
	if _, err := raw.ExecContext(context.Background(), `DELETE FROM submissions WHERE id = ?`, "sub_gone"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, token, want string
	}{
		{"admin", adminAuthToken, "svc_gone"},
		{"former owner", plainToken, ""},
		{"manager of its group", mgrToken, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, env := mgDo(t, srv, "GET", servicesPath, "", c.token)
			if w.Code != http.StatusOK {
				t.Fatalf("GET = %d %s", w.Code, w.Body.String())
			}
			if got := serviceIDs(t, env); got != c.want {
				t.Errorf("services = %q, want %q", got, c.want)
			}
		})
	}
}

func TestListServices_Query(t *testing.T) {
	srv, st, _ := newManagedGroupServer(t)
	seedListedService(t, st, "sub_a", "svc_a", "plain", "h", "", nil)
	seedListedService(t, st, "sub_b", "svc_b", "plain", "h", "", nil)
	seedListedService(t, st, "sub_e", "svc_ended", "plain", "h", "exited", nil)
	ended, err := st.GetTask(context.Background(), "svc_ended")
	if err != nil || ended == nil {
		t.Fatalf("GetTask: %v %v", ended, err)
	}
	done := time.Now().UTC()
	ended.State, ended.CompletedAt = model.TaskStateFailed, &done
	if err := st.UpdateTask(context.Background(), ended); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name  string
		query string
		code  int
		want  string
	}{
		{"default: active only", "", http.StatusOK, "svc_a,svc_b"},
		{"all", "?all=true", http.StatusOK, "svc_a,svc_b,svc_ended"},
		{"all=false", "?all=false", http.StatusOK, "svc_a,svc_b"},
		{"label", "?label=project:sub_a", http.StatusOK, "svc_a"},
		{"label value", "?label=sub_b", http.StatusOK, "svc_b"},
		{"limit", "?limit=1", http.StatusOK, "svc_b"},
		{"limit zero", "?limit=0", http.StatusBadRequest, ""},
		{"limit too large", "?limit=501", http.StatusBadRequest, ""},
		{"limit not a number", "?limit=ten", http.StatusBadRequest, ""},
		{"all not a bool", "?all=maybe", http.StatusBadRequest, ""},
		{"empty label", "?label=", http.StatusBadRequest, ""},
		{"label without value", "?label=project:", http.StatusBadRequest, ""},
		{"label without key", "?label=:x", http.StatusBadRequest, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, env := mgDo(t, srv, "GET", servicesPath+tt.query, "", plainToken)
			if w.Code != tt.code {
				t.Fatalf("GET %s = %d %s, want %d", tt.query, w.Code, w.Body.String(), tt.code)
			}
			if tt.code == http.StatusOK {
				if got := serviceIDs(t, env); got != tt.want {
					t.Errorf("services = %q, want %q", got, tt.want)
				}
			} else if env.Error == nil || env.Error.Code != model.ErrValidation {
				t.Errorf("error = %+v, want %s", env.Error, model.ErrValidation)
			}
		})
	}
}
