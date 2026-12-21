package server

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/model"
)

// A registration stores artifact_formats checked, without duplicates and
// sorted; an older worker that sends none is stored as not reported (nil:
// [sif] with artifact_fetch), and so is a list without artifact_fetch true.
// Never echoed.
func TestRegisterWorker_ArtifactFormats(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []string
	}{
		{"not sent", `{"name":"w","runtime":"apptainer","artifact_fetch":true,"shock_hosts":["shock.example.org"]}`, nil},
		{"empty with fetch", `{"name":"w","runtime":"apptainer","artifact_fetch":true,"shock_hosts":["shock.example.org"],"artifact_formats":[]}`, []string{}},
		{"without artifact_fetch: not reported", `{"name":"w","runtime":"apptainer","artifact_formats":["squashfs"]}`, nil},
		{"artifact_fetch false: not reported", `{"name":"w","runtime":"apptainer","artifact_fetch":false,"artifact_formats":["sif"]}`, nil},
		{"empty without fetch: not reported", `{"name":"w","runtime":"apptainer","artifact_formats":[]}`, nil},
		{"sorted, deduplicated", `{"name":"w","runtime":"apptainer","artifact_fetch":true,"shock_hosts":["shock.example.org"],` +
			`"artifact_formats":["squashfs","sif","squashfs","tar"]}`, []string{"sif", "squashfs", "tar"}},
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
			if !reflect.DeepEqual(stored.ArtifactFormats, tt.want) {
				t.Errorf("stored artifact_formats %#v, want %#v", stored.ArtifactFormats, tt.want)
			}
			var raw map[string]any
			if err := json.Unmarshal(env.Data, &raw); err != nil {
				t.Fatal(err)
			}
			if v, ok := raw["artifact_formats"]; ok {
				t.Errorf("registration answer echoes artifact_formats = %v", v)
			}
		})
	}
}

// An invalid artifact_formats list is refused (400, naming the field), with
// or without artifact_fetch, and no worker is stored.
func TestRegisterWorker_ArtifactFormatsInvalid(t *testing.T) {
	many := make([]string, maxWorkerArtifactFormats+1)
	for i := range many {
		many[i] = `"f` + strings.Repeat("x", i) + `"`
	}
	fetch := `"artifact_fetch":true,"shock_hosts":["shock.example.org"],`
	for name, body := range map[string]string{
		"upper case":               `{"name":"w","runtime":"apptainer",` + fetch + `"artifact_formats":["SIF"]}`,
		"empty name":               `{"name":"w","runtime":"apptainer",` + fetch + `"artifact_formats":[""]}`,
		"leading dot":              `{"name":"w","runtime":"apptainer",` + fetch + `"artifact_formats":[".sif"]}`,
		"too long":                 `{"name":"w","runtime":"apptainer",` + fetch + `"artifact_formats":["` + strings.Repeat("a", 33) + `"]}`,
		"too many":                 `{"name":"w","runtime":"apptainer",` + fetch + `"artifact_formats":[` + strings.Join(many, ",") + `]}`,
		"malformed, without fetch": `{"name":"w","runtime":"apptainer","artifact_formats":["SIF"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, st := testServerWithStore()
			w, _ := doPost(t, srv, "/api/v1/workers/", body)
			if w.Code != 400 {
				t.Fatalf("status=%d, want 400; body=%s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "artifact_formats") {
				t.Errorf("body does not name artifact_formats: %s", w.Body.String())
			}
			if ws, err := st.ListWorkers(context.Background()); err != nil || len(ws) != 0 {
				t.Errorf("workers stored: %v %v", ws, err)
			}
		})
	}
}
