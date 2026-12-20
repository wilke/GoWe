package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/me/gowe/internal/tokencheck"
)

// A cwl:requirements entry of class gowe:Image is refused at submission
// with 400 for any workflow: the Shock image pin is part of the tool.
func TestCreateSubmission_RefusesJobImageRequirement(t *testing.T) {
	srv := testServer()
	wfID := createEnumWorkflow(t, srv)
	for _, tt := range []struct {
		name string
		reqs []any
		want int
	}{
		{"gowe:Image", []any{map[string]any{"class": "gowe:Image", "sha256": "ab"}}, http.StatusBadRequest},
		{"other class", []any{map[string]any{"class": "ResourceRequirement", "coresMin": 1}}, http.StatusCreated},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{"workflow_id": wfID, "inputs": map[string]any{
				"chunk_method": "fixed", "cwl:requirements": tt.reqs,
			}})
			if err != nil {
				t.Fatal(err)
			}
			w, env := doPost(t, srv, "/api/v1/submissions/", string(body))
			if w.Code != tt.want {
				t.Fatalf("submit: %d %s, want %d", w.Code, w.Body.String(), tt.want)
			}
			if tt.want == http.StatusBadRequest && (env.Error == nil || env.Error.Message != tokencheck.JobImageRequirementRefused) {
				t.Errorf("error = %+v, want %q", env.Error, tokencheck.JobImageRequirementRefused)
			}
		})
	}
}
