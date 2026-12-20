package server

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

// A registration stores artifact_fetch as sent and shock_hosts normalised
// and without duplicates; an older worker that sends neither is stored as
// not reported (nil: it cannot fetch).
func TestRegisterWorker_ArtifactFetch(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantFetch *bool
		wantHosts []string
	}{
		{"not sent", `{"name":"w","runtime":"apptainer"}`, nil, nil},
		{"false, empty list", `{"name":"w","runtime":"apptainer","artifact_fetch":false,"shock_hosts":[]}`, ptrTo(false), []string{}},
		{"true, normalised", `{"name":"w","runtime":"apptainer","artifact_fetch":true,` +
			`"shock_hosts":["Shock.Example.org:443","shock.example.org","127.0.0.1:7445","[::1]:7445"]}`,
			ptrTo(true), []string{"shock.example.org", "127.0.0.1:7445", "[::1]:7445"}},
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
			if !reflect.DeepEqual(stored.ArtifactFetch, tt.wantFetch) || !reflect.DeepEqual(stored.ShockHosts, tt.wantHosts) {
				t.Errorf("stored artifact_fetch %v shock_hosts %#v, want %v %#v",
					stored.ArtifactFetch, stored.ShockHosts, tt.wantFetch, tt.wantHosts)
			}
		})
	}
}

// An invalid shock_hosts list is refused (400, naming the field) and no
// worker is stored.
func TestRegisterWorker_ShockHostsInvalid(t *testing.T) {
	many := make([]string, maxWorkerShockHosts+1)
	for i := range many {
		many[i] = `"h` + strings.Repeat("x", i%3) + `.example.org"`
	}
	for name, hosts := range map[string]string{
		"scheme":      `["https://shock.example.org"]`,
		"path":        `["shock.example.org/node"]`,
		"userinfo":    `["u@shock.example.org"]`,
		"empty entry": `[""]`,
		"bad port":    `["shock.example.org:0"]`,
		"non-ASCII":   `["shöck.example.org"]`,
		"too long":    `["` + strings.Repeat("a", maxWorkerShockHostLength+1) + `"]`,
		"too many":    "[" + strings.Join(many, ",") + "]",
		"not strings": `[1]`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, st := testServerWithStore()
			w, _ := doPost(t, srv, "/api/v1/workers/", `{"name":"w","runtime":"apptainer","artifact_fetch":true,"shock_hosts":`+hosts+`}`)
			if w.Code != 400 {
				t.Fatalf("status=%d, want 400; body=%s", w.Code, w.Body.String())
			}
			if name != "not strings" && !strings.Contains(w.Body.String(), "shock_hosts") {
				t.Errorf("body does not name shock_hosts: %s", w.Body.String())
			}
			if ws, err := st.ListWorkers(context.Background()); err != nil || len(ws) != 0 {
				t.Errorf("workers stored: %v %v", ws, err)
			}
		})
	}
}
