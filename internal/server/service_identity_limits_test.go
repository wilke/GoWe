package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/me/gowe/pkg/model"
)

// svcLimitsRegister registers cwl under name as the caller of token, without
// force (dedup applies), and returns the answer's status and workflow id.
func svcLimitsRegister(t *testing.T, srv *Server, name, cwl, token string) (int, string, envelope) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"name": name, "cwl": cwl})
	w, env := mgDo(t, srv, "POST", "/api/v1/workflows", string(body), token)
	var wf struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(env.Data, &wf)
	return w.Code, wf.ID, env
}

// A service identity's submission follows the worker group rules like any
// signed-in user's: accepted with no rules at all, for a group without a rule
// and for the default group; refused (403) for a group whose rule does not
// list it (admins: true included) and, with default_deny, for a group
// without a rule; accepted for a group whose rule lists it. A human's is
// unchanged.
func TestServiceIdentity_SubmissionGroups(t *testing.T) {
	svcUser := model.ServiceUsername(svcTestName)
	svcDenied := func(group string) string {
		return `user "` + svcUser + `" may not use worker group "` + group + `"`
	}
	tests := []struct {
		name        string
		rules       map[string]string // group -> rule body, set by the admin
		defaultDeny bool
		hints       string
		labels      map[string]string
		human       bool
		wantCode    int
		wantMsg     string
	}{
		{name: "group with a rule not listing it refused", rules: map[string]string{"gpu": `{"users":["alice"]}`}, hints: gpStepHint,
			wantCode: http.StatusForbidden, wantMsg: svcDenied("gpu")},
		{name: "admins: true, not listed: refused", rules: map[string]string{"gpu": `{"users":["alice"],"admins":true}`},
			labels: map[string]string{"worker_group": "gpu"}, wantCode: http.StatusForbidden, wantMsg: svcDenied("gpu")},
		{name: "group without a rule accepted", rules: map[string]string{"gpu": `{"users":["alice"]}`},
			labels: map[string]string{"worker_group": "esmfold"}, wantCode: http.StatusCreated},
		{name: "default group without a rule accepted", rules: map[string]string{"gpu": `{"users":["alice"]}`},
			labels: map[string]string{"worker_group": "default"}, wantCode: http.StatusCreated},
		{name: "no rules at all accepted", labels: map[string]string{"worker_group": "gpu"},
			wantCode: http.StatusCreated},
		{name: "default_deny, group without a rule refused", defaultDeny: true,
			labels: map[string]string{"worker_group": "esmfold"}, wantCode: http.StatusForbidden, wantMsg: svcDenied("esmfold")},
		{name: "listed group accepted", rules: map[string]string{"gpu": `{"users":["alice","` + svcUser + `"]}`}, hints: gpStepHint,
			wantCode: http.StatusCreated},
		{name: "human, no rules at all: accepted", labels: map[string]string{"worker_group": "gpu"}, human: true,
			wantCode: http.StatusCreated},
		{name: "human, group without a rule: accepted", rules: map[string]string{"gpu": `{"users":["alice"]}`},
			labels: map[string]string{"worker_group": "esmfold"}, human: true, wantCode: http.StatusCreated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, st, _ := newWorkerGroupServer(t)
			for group, body := range tt.rules {
				if w, _ := wgDo(t, srv, "PUT", workerGroupsPath+"/"+group, body, adminAuthToken); w.Code != http.StatusOK {
					t.Fatalf("PUT %s: %d %s", group, w.Code, w.Body.String())
				}
			}
			if tt.defaultDeny {
				if w, _ := wgDo(t, srv, "PUT", workerGroupsPath+"-default-deny", `{"default_deny":true}`, adminAuthToken); w.Code != http.StatusOK {
					t.Fatalf("PUT default-deny: %d %s", w.Code, w.Body.String())
				}
			}
			svcRaw, _ := mintServiceToken(t, st, svcTestName, nil)
			token := svcRaw
			if tt.human {
				token = plainToken
			}
			code, wfID, env := svcLimitsRegister(t, srv, "svc-groups", gpDoc(tt.hints), token)
			if code != http.StatusCreated || wfID == "" {
				t.Fatalf("register: %d %+v", code, env.Error)
			}
			body, _ := json.Marshal(map[string]any{"workflow_id": wfID, "inputs": map[string]any{}, "labels": tt.labels})
			w, env := mgDo(t, srv, "POST", "/api/v1/submissions", string(body), token)
			if w.Code != tt.wantCode {
				t.Fatalf("submit: %d %s, want %d", w.Code, w.Body.String(), tt.wantCode)
			}
			if tt.wantMsg != "" && (env.Error == nil || env.Error.Message != tt.wantMsg) {
				t.Errorf("error = %+v, want %q", env.Error, tt.wantMsg)
			}
		})
	}
}

// Every PUT /api/v1/workflows/{id} by a service identity is 403 with the same
// answer whether the workflow exists (its own) or not; the human owner's
// replace still works.
func TestServiceIdentity_WorkflowReplace(t *testing.T) {
	srv, st, _ := newWorkerGroupServer(t)
	svcRaw, _ := mintServiceToken(t, st, svcTestName, nil)
	code, svcWF, env := svcLimitsRegister(t, srv, "svc-own", gpDoc(""), svcRaw)
	if code != http.StatusCreated {
		t.Fatalf("register as the service identity: %d %+v", code, env.Error)
	}
	code, humanWF, env := svcLimitsRegister(t, srv, "human-own", gpDoc(gpStepHint), plainToken)
	if code != http.StatusCreated {
		t.Fatalf("register as the human: %d %+v", code, env.Error)
	}
	body, _ := json.Marshal(map[string]any{"cwl": gpDoc(gpStepHint)})

	tests := []struct {
		name     string
		id       string
		token    string
		wantCode int
	}{
		{"service identity, its own workflow", svcWF, svcRaw, http.StatusForbidden},
		{"service identity, another's workflow", humanWF, svcRaw, http.StatusForbidden},
		{"service identity, missing id", "wf_does-not-exist", svcRaw, http.StatusForbidden},
		{"human owner", humanWF, plainToken, http.StatusOK},
		{"human, missing id", "wf_does-not-exist", plainToken, http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, env := mgDo(t, srv, "PUT", "/api/v1/workflows/"+tt.id, string(body), tt.token)
			if w.Code != tt.wantCode {
				t.Fatalf("PUT: %d %s, want %d", w.Code, w.Body.String(), tt.wantCode)
			}
			if tt.wantCode == http.StatusForbidden && (env.Error == nil || env.Error.Message != model.ServiceWorkflowReplaceDenied) {
				t.Errorf("error = %+v, want %q", env.Error, model.ServiceWorkflowReplaceDenied)
			}
		})
	}
	// The refused replace changed nothing.
	if wf, err := st.GetWorkflow(t.Context(), svcWF); err != nil || wf == nil || wf.RawCWL != gpDoc("") {
		t.Errorf("service identity's workflow changed: %v", err)
	}
}

// A service identity's registration under a name another creator's workflow
// has is 409; its own existing name (new content or dedup), a new name, and
// a human's registrations are unaffected.
func TestServiceIdentity_WorkflowNames(t *testing.T) {
	srv, st, _ := newWorkerGroupServer(t)
	svcRaw, _ := mintServiceToken(t, st, svcTestName, nil)
	if code, _, env := svcLimitsRegister(t, srv, "taken", gpDoc(""), plainToken); code != http.StatusCreated {
		t.Fatalf("human register: %d %+v", code, env.Error)
	}
	if code, _, env := svcLimitsRegister(t, srv, "mine", gpDoc(gpStepHint), svcRaw); code != http.StatusCreated {
		t.Fatalf("service register: %d %+v", code, env.Error)
	}

	tests := []struct {
		name     string
		wfName   string
		cwl      string
		token    string
		wantCode int
	}{
		{"service identity, another owner's name, other content", "taken", gpDoc(gpStepHint + "        label: x\n"), svcRaw, http.StatusConflict},
		{"service identity, another owner's name, same content", "taken", gpDoc(""), svcRaw, http.StatusConflict},
		{"service identity, its own name, same content (dedup)", "mine", gpDoc(gpStepHint), svcRaw, http.StatusOK},
		{"service identity, its own name, new content", "mine", gpDoc(gpStepHint + "        label: y\n"), svcRaw, http.StatusCreated},
		{"service identity, new name", "fresh", gpDoc(gpStepHint + "        label: z\n"), svcRaw, http.StatusCreated},
		{"human, the service identity's name", "mine", gpDoc(gpStepHint + "        label: h\n"), plainToken, http.StatusCreated},
		{"human, another owner's name", "taken", gpDoc(gpStepHint + "        label: h2\n"), mgrToken, http.StatusCreated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, _, env := svcLimitsRegister(t, srv, tt.wfName, tt.cwl, tt.token)
			if code != tt.wantCode {
				t.Fatalf("register: %d %+v, want %d", code, env.Error, tt.wantCode)
			}
			if tt.wantCode == http.StatusConflict {
				want := model.ServiceWorkflowNameTaken + `: "` + tt.wfName + `"`
				if env.Error == nil || env.Error.Code != model.ErrConflict || env.Error.Message != want {
					t.Errorf("error = %+v, want %s %q", env.Error, model.ErrConflict, want)
				}
			}
		})
	}
}

// A service identity deletes and relabels only rows it created: an
// ownerless row and a human's row are 403 and stay; its own row works as
// before. The ownerless row's name stays taken for it (409), and a by-name
// read prefers the human's row over a newer one of the service identity.
func TestServiceIdentity_WorkflowOwnership(t *testing.T) {
	ctx := t.Context()
	srv, st, _ := newWorkerGroupServer(t)
	svcRaw, _ := mintServiceToken(t, st, svcTestName, nil)
	old := time.Now().UTC().Add(-time.Hour)
	ownerless := &model.Workflow{ID: "wf_ownerless", Name: "ownerless", Class: "Workflow", CWLVersion: "v1.2",
		RawCWL: gpDoc(""), CreatedAt: old, UpdatedAt: old}
	if err := st.CreateWorkflow(ctx, ownerless); err != nil {
		t.Fatal(err)
	}
	code, humanWF, env := svcLimitsRegister(t, srv, "human-wf", gpDoc(""), plainToken)
	if code != http.StatusCreated {
		t.Fatalf("human register: %d %+v", code, env.Error)
	}
	labels := `{"labels":{}}`
	otherSvc := &model.Workflow{ID: "wf_other_svc", Name: "other-svc", CreatedBy: model.ServiceUsername("other-program"),
		Class: "Workflow", CWLVersion: "v1.2", RawCWL: gpDoc(""), CreatedAt: old, UpdatedAt: old}
	if err := st.CreateWorkflow(ctx, otherSvc); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		method   string
		path     string
		wantCode int
		gone     string // id deleted by the request
	}{
		{"PATCH labels of an ownerless row", "PATCH", "/api/v1/workflows/" + ownerless.ID + "/labels", http.StatusForbidden, ""},
		{"PATCH labels of a human's row", "PATCH", "/api/v1/workflows/" + humanWF + "/labels", http.StatusForbidden, ""},
		{"DELETE an ownerless row", "DELETE", "/api/v1/workflows/" + ownerless.ID, http.StatusForbidden, ""},
		{"DELETE a human's row", "DELETE", "/api/v1/workflows/" + humanWF, http.StatusForbidden, ""},
		{"PATCH labels of another service identity's row", "PATCH", "/api/v1/workflows/" + otherSvc.ID + "/labels", http.StatusForbidden, ""},
		{"DELETE another service identity's row", "DELETE", "/api/v1/workflows/" + otherSvc.ID, http.StatusForbidden, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := ""
			if tt.method == "PATCH" {
				body = labels
			}
			w, _ := mgDo(t, srv, tt.method, tt.path, body, svcRaw)
			if w.Code != tt.wantCode {
				t.Fatalf("%s %s: %d %s, want %d", tt.method, tt.path, w.Code, w.Body.String(), tt.wantCode)
			}
		})
	}
	for _, id := range []string{ownerless.ID, humanWF, otherSvc.ID} {
		if wf, err := st.GetWorkflow(ctx, id); err != nil || wf == nil {
			t.Errorf("workflow %s is gone after the refused requests: %v", id, err)
		}
	}

	// Its own row: relabel and delete work.
	code, own, env := svcLimitsRegister(t, srv, "svc-own-del", gpDoc(gpStepHint), svcRaw)
	if code != http.StatusCreated {
		t.Fatalf("service register: %d %+v", code, env.Error)
	}
	if w, _ := mgDo(t, srv, "PATCH", "/api/v1/workflows/"+own+"/labels", labels, svcRaw); w.Code != http.StatusOK {
		t.Errorf("PATCH own labels: %d %s", w.Code, w.Body.String())
	}
	if w, _ := mgDo(t, srv, "DELETE", "/api/v1/workflows/"+own, "", svcRaw); w.Code != http.StatusOK {
		t.Errorf("DELETE own: %d %s", w.Code, w.Body.String())
	}

	// The ownerless row's name stays taken for the service identity.
	if code, _, env := svcLimitsRegister(t, srv, "ownerless", gpDoc(gpStepHint), svcRaw); code != http.StatusConflict {
		t.Errorf("POST under the ownerless row's name: %d %+v, want 409", code, env.Error)
	}

	// A newer service row of a human's name (stored past the handler's
	// check) does not win a by-name read.
	now := time.Now().UTC()
	svcRow := &model.Workflow{ID: "wf_svc_newer", Name: "human-wf", CreatedBy: model.ServiceUsername(svcTestName),
		Class: "Workflow", CWLVersion: "v1.2", RawCWL: gpDoc(gpStepHint), CreatedAt: now.Add(time.Minute), UpdatedAt: now}
	if err := st.CreateWorkflow(ctx, svcRow); err != nil {
		t.Fatal(err)
	}
	w, env := mgDo(t, srv, "GET", "/api/v1/workflows/human-wf", "", plainToken)
	var got model.Workflow
	_ = json.Unmarshal(env.Data, &got)
	if w.Code != http.StatusOK || got.ID != humanWF {
		t.Errorf("GET by name: %d id %q, want the human's row %q", w.Code, got.ID, humanWF)
	}
}
