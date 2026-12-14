package worker

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/internal/execution"
	"github.com/me/gowe/pkg/model"
)

// A Directory rebuilt from its listing never writes through a link the
// rebuild itself made: an entry that would land on an existing name (a
// duplicate, or a name planted by an earlier entry) is refused, and a
// stager's temporary file never meets an earlier entry. Victims outside
// the task stay untouched.
func TestStageRemoteInputs_RebuiltDirectoryNoWriteThroughLinks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = rw.Write([]byte("remote"))
	}))
	defer srv.Close()
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	stager := execution.NewHTTPStager(execution.HTTPStagerConfig{MaxRetries: 1, Logger: lg}, nil)

	dirEntry := func(name, loc string) map[string]any {
		return map[string]any{"class": "Directory", "basename": name, "location": loc}
	}
	tests := []struct {
		name    string
		wantErr bool
		input   func(victimDir, victimFile, readable string) map[string]any
	}{
		{"linked Directory then a rebuilt one of the same name", true, func(victimDir, _, _ string) map[string]any {
			return map[string]any{"class": "Directory", "basename": "d", "listing": []any{
				dirEntry("sub", "file://"+victimDir),
				map[string]any{"class": "Directory", "basename": "sub", "listing": []any{
					map[string]any{"class": "File", "basename": "k", "location": srv.URL + "/k"},
				}},
			}}
		}},
		{"linked entry named like a remote entry's temporary file", false, func(_, victimFile, _ string) map[string]any {
			return map[string]any{"class": "Directory", "basename": "d", "listing": []any{
				dirEntry("x.tmp", "file://"+victimFile),
				map[string]any{"class": "File", "basename": "x", "location": srv.URL + "/x"},
			}}
		}},
		{"linked entry then a copied File of the same name", true, func(_, victimFile, readable string) map[string]any {
			return map[string]any{"class": "Directory", "basename": "d", "listing": []any{
				dirEntry("y", "file://"+victimFile),
				map[string]any{"class": "File", "basename": "y", "path": readable},
			}}
		}},
		{"linked entry then an empty Directory of the same name", true, func(victimDir, _, _ string) map[string]any {
			return map[string]any{"class": "Directory", "basename": "d", "listing": []any{
				dirEntry("e", "file://"+victimDir),
				map[string]any{"class": "Directory", "basename": "e"},
			}}
		}},
		{"duplicate remote File entries", true, func(_, _, _ string) map[string]any {
			return map[string]any{"class": "Directory", "basename": "d", "listing": []any{
				map[string]any{"class": "File", "basename": "z", "location": srv.URL + "/z1"},
				map[string]any{"class": "File", "basename": "z", "location": srv.URL + "/z2"},
			}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			victimDir := filepath.Join(root, "victim")
			victimFile := filepath.Join(root, "victim.txt")
			readable := filepath.Join(root, "readable.txt")
			for p, c := range map[string]string{filepath.Join(victimDir, "keep"): "original", victimFile: "original", readable: "other"} {
				writeOut(t, p, c)
			}
			before := dirSnapshot(t, root)
			workDir := filepath.Join(root, "w", "task")
			err := stageRemoteInputs(context.Background(), stager, map[string]any{"in": tt.input(victimDir, victimFile, readable)}, workDir, lg)
			after := dirSnapshot(t, root)
			for k, v := range before {
				if k == "." {
					continue
				}
				if after[k] != v {
					t.Errorf("%s changed: %q -> %q", k, v, after[k])
				}
			}
			for k := range after {
				if _, ok := before[k]; !ok && k != "w" && !strings.HasPrefix(k, "w"+string(filepath.Separator)) {
					t.Errorf("%s written outside the task's directories", k)
				}
			}
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("err = %v, want the rebuild to succeed", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "already") {
				t.Fatalf("err = %v, want an entry refused as already present", err)
			}
		})
	}
}

// Two top-level Directories with the same basename are each rebuilt in a
// directory of their own: neither meets the other's entries.
func TestStageRemoteInputs_TopLevelRebuildsDoNotMeet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = rw.Write([]byte("remote"))
	}))
	defer srv.Close()
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	stager := execution.NewHTTPStager(execution.HTTPStagerConfig{MaxRetries: 1, Logger: lg}, nil)

	root := t.TempDir()
	victimDir := filepath.Join(root, "victim")
	writeOut(t, filepath.Join(victimDir, "keep"), "original")
	before := dirSnapshot(t, victimDir)
	a := map[string]any{"class": "Directory", "basename": "d", "listing": []any{
		map[string]any{"class": "Directory", "basename": "sub", "location": "file://" + victimDir},
	}}
	b := map[string]any{"class": "Directory", "basename": "d", "listing": []any{
		map[string]any{"class": "Directory", "basename": "sub", "listing": []any{
			map[string]any{"class": "File", "basename": "k", "location": srv.URL + "/k"},
		}},
	}}
	workDir := filepath.Join(root, "w", "task")
	if err := stageRemoteInputs(context.Background(), stager, map[string]any{"a": a, "b": b}, workDir, lg); err != nil {
		t.Fatal(err)
	}
	if after := dirSnapshot(t, victimDir); !sameSnapshot(before, after) {
		t.Fatalf("victim dir changed: %v -> %v", snapshotKeys(before), snapshotKeys(after))
	}
	pa, _ := a["path"].(string)
	pb, _ := b["path"].(string)
	if pa == pb || filepath.Base(pa) != "d" || filepath.Base(pb) != "d" {
		t.Fatalf("paths %q, %q: want two distinct directories named d", pa, pb)
	}
	if got, err := os.ReadFile(filepath.Join(pb, "sub", "k")); err != nil || string(got) != "remote" {
		t.Errorf("b/sub/k = %q (%v)", got, err)
	}
}

// A File or Directory basename anywhere in the job that is not a plain file
// name fails the task before anything is staged or written.
func TestPrepareCWLJob_RefusesNonPlainBasename(t *testing.T) {
	tests := []struct {
		name string
		job  map[string]any
	}{
		{"top-level File", map[string]any{"in": map[string]any{"class": "File", "path": "/tmp/x/submitted.txt", "basename": "../../victim.txt"}}},
		{"secondaryFile", map[string]any{"in": map[string]any{"class": "File", "path": "/tmp/x/a",
			"secondaryFiles": []any{map[string]any{"class": "File", "path": "/tmp/x/b", "basename": "a/b"}}}}},
		{"listing entry in a record array", map[string]any{"r": map[string]any{"xs": []any{map[string]any{"class": "Directory", "basename": "d",
			"listing": []any{map[string]any{"class": "File", "location": "http://x.example/f", "basename": ".."}}}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := quietWorker(t)
			taskDir := filepath.Join(w.workDir, "task_1")
			// A file literal that would be written if preparation went on.
			tt.job["lit"] = map[string]any{"class": "File", "contents": "x", "basename": "lit.txt", "path": "/nonexistent/lit.txt"}
			task := &model.Task{ID: "task_1", Job: tt.job}
			_, err := w.prepareCWLJob(context.Background(), task, taskDir, GPUConfig{})
			if err == nil || !strings.Contains(err.Error(), "basename") {
				t.Fatalf("err = %v, want a refused basename", err)
			}
			if entries, _ := os.ReadDir(w.workDir); len(entries) != 0 {
				t.Errorf("work dir has %d entries, want nothing written", len(entries))
			}
		})
	}
}
