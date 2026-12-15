package server

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

// A submission made with the web form keeps its declared secret inputs out
// of its inputs exactly as the REST API does: the value goes to the secrets,
// the inputs hold the placeholder, and the server's default retention
// applies.
func TestUISubmissionForm_SecretInputsStripped(t *testing.T) {
	srv, st := secretsTestServerWithStore(WithSecretsRetention(model.SecretsRetentionPolicy{Kind: model.SecretsRetentionOnTerminal}))
	wfID := registerSecretInputWorkflow(t, srv)
	cookie := uiCookie(t, st, "alice", false)

	form := url.Values{
		"workflow_id":      {wfID},
		"inputs[password]": {"hunter2"},
		"inputs[reads_r1]": {"test.fastq"},
	}
	w := uiDo(t, srv, http.MethodPost, "/submissions/", form, cookie)
	loc := w.Header().Get("Location")
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "/submissions/sub_") {
		t.Fatalf("status %d, Location %q; want the new submission", w.Code, loc)
	}
	subID := strings.TrimPrefix(strings.SplitN(loc, "?", 2)[0], "/submissions/")

	sub, err := st.GetSubmission(context.Background(), subID)
	if err != nil || sub == nil {
		t.Fatalf("get submission: %v, %v", sub, err)
	}
	if sub.Inputs["password"] != model.SecretInputPlaceholder {
		t.Errorf("inputs[password] = %v, want the placeholder", sub.Inputs["password"])
	}
	if sub.SubmittedInputs["password"] != model.SecretInputPlaceholder {
		t.Errorf("submitted_inputs[password] = %v, want the placeholder", sub.SubmittedInputs["password"])
	}
	name := model.SecretNameForInput("password")
	if sub.Secrets[name] != "hunter2" || len(sub.SecretNames) != 1 || sub.SecretNames[0] != name {
		t.Errorf("secrets = %v, names %v; want the value under %q", sub.Secrets, sub.SecretNames, name)
	}
	if sub.SecretsRetention != srv.secretsRetention.String() || sub.SecretsRetention == "" {
		t.Errorf("secrets_retention = %q, want the server default %q", sub.SecretsRetention, srv.secretsRetention.String())
	}

	// The detail page never shows the value.
	page := uiDo(t, srv, http.MethodGet, "/submissions/"+subID+"/", nil, cookie)
	if page.Code != http.StatusOK || strings.Contains(page.Body.String(), "hunter2") {
		t.Errorf("detail page: status %d, value shown %v", page.Code, strings.Contains(page.Body.String(), "hunter2"))
	}
}

// The web form refuses what the REST API refuses for declared secret
// inputs (here two inputs deriving the same secret name), creating nothing.
func TestUISubmissionForm_SecretInputCollisionRefused(t *testing.T) {
	srv, st := secretsTestServerWithStore()
	wfID := registerCollidingSecretInputsWorkflow(t, srv)
	cookie := uiCookie(t, st, "alice", false)

	form := url.Values{"workflow_id": {wfID}, "inputs[pw-1]": {"a"}, "inputs[pw_1]": {"b"}}
	w := uiDo(t, srv, http.MethodPost, "/submissions/", form, cookie)
	if loc := w.Header().Get("Location"); w.Code != http.StatusSeeOther || !strings.Contains(loc, "/submissions/new?") || !strings.Contains(loc, "error=") {
		t.Fatalf("status %d, Location %q; want the form with an error", w.Code, loc)
	}
	subs, _, err := st.ListSubmissions(context.Background(), model.ListOptions{})
	if err != nil || len(subs) != 0 {
		t.Errorf("submissions = %d, %v; want none", len(subs), err)
	}
}
