package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/me/gowe/internal/loadcontents"
)

func markedFileJSON() map[string]any {
	return map[string]any{"class": "File", "location": "file:///elsewhere/a.txt", loadcontents.UnavailableKey: true}
}

func assertNoMarkIn(t *testing.T, what string, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), loadcontents.UnavailableKey) {
		t.Errorf("%s keeps the unavailable-contents mark: %s", what, data)
	}
}

// Submitted inputs never carry the unavailable-contents state: the create
// handler drops it before the submission is stored.
func TestCreateSubmission_StripsUnavailableMark(t *testing.T) {
	srv := testServer()
	wfID := createTestWorkflow(t, srv)
	body, _ := json.Marshal(map[string]any{
		"workflow_id": wfID,
		"inputs":      map[string]any{"reads_r1": markedFileJSON(), "extra": []any{markedFileJSON()}},
	})
	w, env := doPost(t, srv, "/api/v1/submissions/", string(body))
	if w.Code != http.StatusCreated {
		t.Fatalf("create submission: status=%d, body=%s", w.Code, w.Body.String())
	}
	var data map[string]any
	json.Unmarshal(env.Data, &data)
	subID, _ := data["id"].(string)
	sub, err := srv.store.GetSubmission(context.Background(), subID)
	if err != nil || sub == nil {
		t.Fatalf("get submission: %v", err)
	}
	if _, ok := sub.Inputs["reads_r1"].(map[string]any); !ok {
		t.Fatalf("inputs = %v", sub.Inputs)
	}
	assertNoMarkIn(t, "stored inputs", sub.Inputs)
}

// A worker's reported outputs never carry the unavailable-contents state.
func TestWorkerTaskComplete_StripsUnavailableMark(t *testing.T) {
	srv := testServer()
	workerID := registerTestWorker(t, srv)
	_, subID := createTestSubmission(t, srv)
	taskID := seedQueuedWorkerTask(t, srv, subID, "task_mark_1")
	if checked := checkoutTask(t, srv, workerID); checked.ID != taskID {
		t.Fatalf("checked out %s, want %s", checked.ID, taskID)
	}
	body, _ := json.Marshal(map[string]any{
		"state": "SUCCESS", "exit_code": 0,
		"outputs": map[string]any{"out": markedFileJSON(), "list": []any{markedFileJSON()}},
	})
	w, _ := doPut(t, srv, "/api/v1/workers/"+workerID+"/tasks/"+taskID+"/complete", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200, body=%s", w.Code, w.Body.String())
	}
	task, err := srv.store.GetTask(context.Background(), taskID)
	if err != nil || task == nil {
		t.Fatalf("get task: %v", err)
	}
	if _, ok := task.Outputs["out"].(map[string]any); !ok {
		t.Fatalf("outputs = %v", task.Outputs)
	}
	assertNoMarkIn(t, "stored outputs", task.Outputs)
}
