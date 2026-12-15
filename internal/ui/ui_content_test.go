package ui

import (
	"context"
	"encoding/csv"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/me/gowe/internal/store"
	"github.com/me/gowe/pkg/model"
)

// seedNamedSubmission creates a workflow and a submission of it with the
// given workflow name, state and owner.
func seedNamedSubmission(t *testing.T, st *store.SQLiteStore, id, wfName string, state model.SubmissionState, owner string) {
	t.Helper()
	ctx := context.Background()
	wf := &model.Workflow{ID: "wf_" + id, Name: wfName, CWLVersion: "v1.2", RawCWL: "cwlVersion: v1.2\n"}
	if err := st.CreateWorkflow(ctx, wf); err != nil {
		t.Fatalf("create workflow: %v", err)
	}
	sub := &model.Submission{
		ID: id, WorkflowID: wf.ID, WorkflowName: wfName, State: state,
		Inputs: map[string]any{}, SubmittedBy: owner, CreatedAt: time.Now().UTC().Add(-time.Minute),
	}
	if err := st.CreateSubmission(ctx, sub); err != nil {
		t.Fatalf("create submission: %v", err)
	}
}

// The dashboard lists and counts only the user's own submissions; a server
// admin sees every user's.
func TestHandleDashboard_OwnSubmissionsOnly(t *testing.T) {
	st := setupTestStore(t)
	defer st.Close()
	seedNamedSubmission(t, st, "sub_dash_own", "dash-wf-a", model.SubmissionStateRunning, testWSUser)
	seedNamedSubmission(t, st, "sub_dash_other1", "dash-wf-b", model.SubmissionStateRunning, otherUIUser)
	seedNamedSubmission(t, st, "sub_dash_other2", "dash-wf-c", model.SubmissionStateRunning, otherUIUser)
	u := newTestUI(st)

	tests := []struct {
		name        string
		sess        *model.Session
		wantOther   bool
		wantRunning string
	}{
		{"user", testSession(), false, ">1</dd>"},
		{"admin", adminUISession(), true, ">3</dd>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			u.HandleDashboard(w, withSession(httptest.NewRequest(http.MethodGet, "/", nil), tt.sess))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
			}
			body := w.Body.String()
			if !strings.Contains(body, `/submissions/sub_dash_own"`) {
				t.Error("the user's own submission is missing")
			}
			if got := strings.Contains(body, `/submissions/sub_dash_other1"`); got != tt.wantOther {
				t.Errorf("another user's submission shown = %v, want %v", got, tt.wantOther)
			}
			running := regexp.MustCompile(`text-blue-600">\d+</dd>`).FindString(body)
			if !strings.HasSuffix(running, tt.wantRunning) {
				t.Errorf("running count = %q, want suffix %q", running, tt.wantRunning)
			}
		})
	}
}

// Non-admins see the workers page through the fleet roster's projection:
// no hostname, GPU device or submission of the current task, and the
// search does not match on hidden fields.
func TestHandleWorkerList_FleetViewForNonAdmins(t *testing.T) {
	st := setupTestStore(t)
	defer st.Close()
	ctx := context.Background()
	seedNamedSubmission(t, st, "sub_fleet_task", "fleet-wf", model.SubmissionStateRunning, otherUIUser)
	if err := st.CreateTask(ctx, &model.Task{
		ID: "task_fleet_cur", SubmissionID: "sub_fleet_task", StepID: "s", State: model.TaskStateRunning,
		ExecutorType: model.ExecutorTypeWorker, Inputs: map[string]any{}, Outputs: map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := st.CreateWorker(ctx, &model.Worker{
		ID: "wrk_fleet", Name: "fleet-worker", Hostname: "node-hidden-17", Group: "gpu",
		State: model.WorkerStateOnline, Runtime: model.RuntimeNone, GPUEnabled: true, GPUDevice: "gpudev-5",
		CurrentTask: "task_fleet_cur", LastSeen: now, RegisteredAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	u := newTestUI(st)

	for _, tt := range []struct {
		name  string
		sess  *model.Session
		admin bool
	}{
		{"user", testSession(), false},
		{"admin", adminUISession(), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			u.HandleWorkerList(w, withSession(httptest.NewRequest(http.MethodGet, "/workers", nil), tt.sess))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d", w.Code)
			}
			body := w.Body.String()
			if !strings.Contains(body, "fleet-worker") || !strings.Contains(body, "task_fleet_c") {
				t.Error("the roster fields (name, current task) are missing")
			}
			for _, hidden := range []string{"node-hidden-17", "gpudev-5", "sub_fleet_task"} {
				if got := strings.Contains(body, hidden); got != tt.admin {
					t.Errorf("%s shown = %v, want %v", hidden, got, tt.admin)
				}
			}

			w = httptest.NewRecorder()
			u.HandleWorkerList(w, withSession(httptest.NewRequest(http.MethodGet, "/workers?search=hidden-17", nil), tt.sess))
			if got := strings.Contains(w.Body.String(), `id="worker-wrk_fleet"`); got != tt.admin {
				t.Errorf("search on the hostname matched = %v, want %v", got, tt.admin)
			}
		})
	}
}

func TestCSVCell(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"plain", "plain"},
		{"=1+1", "'=1+1"},
		{"+1", "'+1"},
		{"-1", "'-1"},
		{"@SUM(A1)", "'@SUM(A1)"},
		{"\tx", "'\tx"},
		{"\rx", "'\rx"},
		{"a=b", "a=b"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := csvCell(tt.in); got != tt.want {
				t.Errorf("csvCell(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// The export is valid CSV (quotes and commas in a name stay in one cell) and
// a cell that a spreadsheet would read as a formula starts with a quote.
func TestHandleSubmissionExport_CSV(t *testing.T) {
	st := setupTestStore(t)
	defer st.Close()
	seedNamedSubmission(t, st, "sub_csv_formula", `=HYPERLINK("x","y")`, model.SubmissionStateCompleted, testWSUser)
	seedNamedSubmission(t, st, "sub_csv_comma", `a,b "c"`, model.SubmissionStateCompleted, testWSUser)
	u := newTestUI(st)

	w := httptest.NewRecorder()
	u.HandleSubmissionExport(w, withSession(httptest.NewRequest(http.MethodGet, "/submissions/export", nil), testSession()))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	records, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("export is not valid CSV: %v\n%s", err, w.Body.String())
	}
	names := map[string]string{}
	for _, rec := range records[1:] {
		if len(rec) != len(records[0]) {
			t.Fatalf("row %v has %d cells, header has %d", rec, len(rec), len(records[0]))
		}
		names[rec[0]] = rec[2]
	}
	if got := names["sub_csv_formula"]; got != `'=HYPERLINK("x","y")` {
		t.Errorf("formula name exported as %q", got)
	}
	if got := names["sub_csv_comma"]; got != `a,b "c"` {
		t.Errorf("comma name exported as %q", got)
	}
}

// Every UI response carries the Content-Security-Policy, and the policy
// allows exactly the external scripts the layout loads.
func TestContentSecurityPolicy_Header(t *testing.T) {
	st := setupTestStore(t)
	defer st.Close()
	r := chi.NewRouter()
	newTestUI(st).RegisterRoutes(r)
	for _, path := range []string{"/login", "/", "/workers", "/workflows/", "/submissions/sub_x", "/admin/fleet", "/worker-groups/g"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		csp := w.Header().Get("Content-Security-Policy")
		if csp != contentSecurityPolicy {
			t.Errorf("%s: Content-Security-Policy = %q", path, csp)
		}
	}
	for _, want := range []string{"default-src 'self'", "object-src 'none'", "base-uri 'self'"} {
		if !strings.Contains(contentSecurityPolicy, want) {
			t.Errorf("policy lacks %q", want)
		}
	}
	scriptSrc := regexp.MustCompile(`script-src ([^;]*)`).FindStringSubmatch(contentSecurityPolicy)
	if scriptSrc == nil || strings.Contains(scriptSrc[1], "'unsafe-inline'") {
		t.Fatalf("script-src must exist and refuse inline scripts: %q", contentSecurityPolicy)
	}
	allowed := strings.Fields(scriptSrc[1])
	for _, m := range regexp.MustCompile(`<script[^>]*src="(https?://[^"]+)"`).FindAllStringSubmatch(templates["layout"], -1) {
		found := false
		for _, a := range allowed {
			if a == m[1] {
				found = true
			}
		}
		if !found {
			t.Errorf("layout loads %s, which script-src does not list", m[1])
		}
	}
}

var (
	inlineHandlerRE = regexp.MustCompile(`(?i)\son[a-z]+\s*=`)
	scriptTagRE     = regexp.MustCompile(`(?is)<script([^>]*)>(.*?)</script>`)
)

// No template or static script relies on what the policy refuses: inline
// event handler attributes, javascript: URLs and executable inline scripts
// (a script element must load a file or hold JSON data).
func TestTemplates_CSPCompatible(t *testing.T) {
	sources := map[string]string{}
	for name, content := range templates {
		sources["template "+name] = content
	}
	for _, f := range []string{"app.js", "dag-editor.js"} {
		b, err := os.ReadFile("../../ui/assets/js/" + f)
		if err != nil {
			t.Fatal(err)
		}
		sources[f] = string(b)
	}
	for name, src := range sources {
		if loc := inlineHandlerRE.FindStringIndex(src); loc != nil {
			t.Errorf("%s: inline event handler near %q", name, src[loc[0]:min(len(src), loc[1]+40)])
		}
		if strings.Contains(strings.ToLower(src), "javascript:") {
			t.Errorf("%s: javascript: URL", name)
		}
		if !strings.HasPrefix(name, "template ") {
			continue
		}
		for _, m := range scriptTagRE.FindAllStringSubmatch(src, -1) {
			attrs, body := m[1], strings.TrimSpace(m[2])
			if strings.Contains(attrs, "src=") || strings.Contains(attrs, `type="application/json"`) {
				continue
			}
			if body != "" {
				t.Errorf("%s: inline script %q", name, body[:min(len(body), 60)])
			}
		}
	}
}

// The workspace picker builds its rows with DOM calls, never by parsing
// HTML assembled from listing data.
func TestAppJS_NoHTMLStringSinks(t *testing.T) {
	for _, f := range []string{"app.js", "dag-editor.js"} {
		b, err := os.ReadFile("../../ui/assets/js/" + f)
		if err != nil {
			t.Fatal(err)
		}
		for _, sink := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "v-html"} {
			if strings.Contains(string(b), sink) {
				t.Errorf("%s uses %s", f, sink)
			}
		}
	}
}
