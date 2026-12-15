package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/me/gowe/pkg/model"
)

// A registration stores host_tools as sent; an older worker that does not
// send it is stored as not reported (nil: allowed).
func TestRegisterWorker_HostTools(t *testing.T) {
	tests := []struct {
		name string
		body string
		want *bool
	}{
		{"not sent", `{"name":"w","runtime":"apptainer"}`, nil},
		{"false", `{"name":"w","runtime":"apptainer","host_tools":false}`, ptrTo(false)},
		{"true", `{"name":"w","runtime":"none","host_tools":true}`, ptrTo(true)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, st := testServerWithStore()
			w, env := doPost(t, srv, "/api/v1/workers/", tt.body)
			if w.Code != 201 {
				t.Fatalf("status=%d, body=%s", w.Code, w.Body.String())
			}
			var resp model.Worker
			if err := json.Unmarshal(env.Data, &resp); err != nil {
				t.Fatal(err)
			}
			stored, err := st.GetWorker(context.Background(), resp.ID)
			if err != nil || stored == nil {
				t.Fatalf("GetWorker: %v %v", stored, err)
			}
			for where, got := range map[string]*bool{"response": resp.HostTools, "stored": stored.HostTools} {
				if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
					t.Errorf("%s host_tools = %v, want %v", where, got, tt.want)
				}
			}
		})
	}
}
