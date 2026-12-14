package worker

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/me/gowe/internal/execution"
)

// dirSnapshot maps every entry below dir (relative path) to its contents
// ("<dir>" for a directory, "<link>" for a symbolic link, not followed).
func dirSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if fi.IsDir() {
			snap[rel] = "<dir>"
			return nil
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			snap[rel] = "<link>"
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		snap[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func sameSnapshot(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func snapshotKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// A remote secondaryFile (or a reconstructed secondary Directory, or a
// remote secondary of a listing entry) of a primary whose path names a
// directory outside the task is staged below the task's staging dir: nothing
// is written into that directory, an existing file there keeps its contents,
// and the job object points at the staged copy, beside the primary.
func TestStageRemoteInputs_SecondaryNeverBesideSubmittedPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = rw.Write([]byte("remote " + r.URL.Path))
	}))
	defer srv.Close()
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	stager := execution.NewHTTPStager(execution.HTTPStagerConfig{MaxRetries: 1, Logger: lg}, nil)

	tests := []struct {
		name          string
		primaryExists bool
		input         func(outside string) map[string]any
		sec           func(in map[string]any) map[string]any // the staged secondary File
	}{
		{
			name: "missing primary, http secondary",
			input: func(outside string) map[string]any {
				return map[string]any{"class": "File", "path": filepath.Join(outside, "x"),
					"secondaryFiles": []any{map[string]any{"class": "File", "location": srv.URL + "/idx"}}}
			},
			sec: func(in map[string]any) map[string]any { return in["secondaryFiles"].([]any)[0].(map[string]any) },
		},
		{
			name:          "existing primary, http secondary",
			primaryExists: true,
			input: func(outside string) map[string]any {
				return map[string]any{"class": "File", "path": filepath.Join(outside, "x"),
					"secondaryFiles": []any{map[string]any{"class": "File", "location": srv.URL + "/idx"}}}
			},
			sec: func(in map[string]any) map[string]any { return in["secondaryFiles"].([]any)[0].(map[string]any) },
		},
		{
			name: "secondary Directory rebuilt from a listing",
			input: func(outside string) map[string]any {
				return map[string]any{"class": "File", "path": filepath.Join(outside, "x"),
					"secondaryFiles": []any{map[string]any{"class": "Directory", "basename": "sub", "listing": []any{
						map[string]any{"class": "File", "basename": "idx", "location": srv.URL + "/idx"},
					}}}}
			},
			sec: func(in map[string]any) map[string]any {
				d := in["secondaryFiles"].([]any)[0].(map[string]any)
				return d["listing"].([]any)[0].(map[string]any)
			},
		},
		{
			name:          "listing entry of an accessible Directory with an http secondary",
			primaryExists: true,
			input: func(outside string) map[string]any {
				return map[string]any{"class": "Directory", "location": "file://" + outside, "listing": []any{
					map[string]any{"class": "File", "path": filepath.Join(outside, "x"),
						"secondaryFiles": []any{map[string]any{"class": "File", "location": srv.URL + "/idx"}}},
				}}
			},
			sec: func(in map[string]any) map[string]any {
				f := in["listing"].([]any)[0].(map[string]any)
				return f["secondaryFiles"].([]any)[0].(map[string]any)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outside := t.TempDir()
			if err := os.WriteFile(filepath.Join(outside, "idx"), []byte("original"), 0o644); err != nil {
				t.Fatal(err)
			}
			if tt.primaryExists {
				if err := os.WriteFile(filepath.Join(outside, "x"), []byte("primary"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			before := dirSnapshot(t, outside)
			workDir := filepath.Join(t.TempDir(), "task")
			in := tt.input(outside)
			if err := stageRemoteInputs(context.Background(), stager, map[string]any{"in": in}, workDir, lg); err != nil {
				t.Fatal(err)
			}
			if after := dirSnapshot(t, outside); !sameSnapshot(before, after) {
				t.Fatalf("outside dir changed: %v -> %v", snapshotKeys(before), snapshotKeys(after))
			}
			sec := tt.sec(in)
			sp, _ := sec["path"].(string)
			stagingPrefix := taskStagingDir(workDir) + string(filepath.Separator)
			if !strings.HasPrefix(sp, stagingPrefix) {
				t.Fatalf("secondary staged at %q, want below %s", sp, stagingPrefix)
			}
			if got, err := os.ReadFile(sp); err != nil || string(got) != "remote /idx" {
				t.Errorf("secondary = %q (%v), want the remote data", got, err)
			}
			if loc, _ := sec["location"].(string); loc != "file://"+sp {
				t.Errorf("secondary location = %q, want file://%s", loc, sp)
			}
		})
	}
}

// The primary of a remote secondary sits beside it after stage-in (CWL
// secondaryFiles semantics): a local primary outside the task is linked
// next to the staged secondary.
func TestStageRemoteInputs_SecondaryColocatedWithLocalPrimary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = rw.Write([]byte("index"))
	}))
	defer srv.Close()
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	stager := execution.NewHTTPStager(execution.HTTPStagerConfig{MaxRetries: 1, Logger: lg}, nil)

	outside := t.TempDir()
	primaryPath := filepath.Join(outside, "ref.fa")
	if err := os.WriteFile(primaryPath, []byte("primary"), 0o644); err != nil {
		t.Fatal(err)
	}
	in := map[string]any{"class": "File", "path": primaryPath,
		"secondaryFiles": []any{map[string]any{"class": "File", "location": srv.URL + "/ref.fa.fai"}}}
	workDir := filepath.Join(t.TempDir(), "task")
	if err := stageRemoteInputs(context.Background(), stager, map[string]any{"in": in}, workDir, lg); err != nil {
		t.Fatal(err)
	}
	p, _ := in["path"].(string)
	sp, _ := in["secondaryFiles"].([]any)[0].(map[string]any)["path"].(string)
	if sp != filepath.Join(filepath.Dir(p), "ref.fa.fai") {
		t.Fatalf("primary %s, secondary %s: want them side by side", p, sp)
	}
	if got, err := os.ReadFile(p); err != nil || string(got) != "primary" {
		t.Errorf("primary through %s = %q (%v)", p, got, err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "ref.fa.fai")); err == nil {
		t.Error("secondary written beside the submitted path")
	}
}

// An ordinary remote primary and its remote secondary are staged into one
// fresh directory below the task's staging dir, side by side; two inputs
// with the same name never meet.
func TestStageRemoteInputs_RemotePrimaryAndSecondary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = rw.Write([]byte(r.URL.Path))
	}))
	defer srv.Close()
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	stager := execution.NewHTTPStager(execution.HTTPStagerConfig{MaxRetries: 1, Logger: lg}, nil)

	mk := func(dir string) map[string]any {
		return map[string]any{"class": "File", "location": srv.URL + "/" + dir + "/x.bam",
			"secondaryFiles": []any{map[string]any{"class": "File", "location": srv.URL + "/" + dir + "/x.bam.bai"}}}
	}
	a, b := mk("a"), mk("b")
	workDir := filepath.Join(t.TempDir(), "task")
	if err := stageRemoteInputs(context.Background(), stager, map[string]any{"a": a, "b": b}, workDir, lg); err != nil {
		t.Fatal(err)
	}
	stagingPrefix := taskStagingDir(workDir) + string(filepath.Separator)
	for dir, f := range map[string]map[string]any{"a": a, "b": b} {
		p, _ := f["path"].(string)
		sp, _ := f["secondaryFiles"].([]any)[0].(map[string]any)["path"].(string)
		if !strings.HasPrefix(p, stagingPrefix) || filepath.Base(p) != "x.bam" || sp != filepath.Join(filepath.Dir(p), "x.bam.bai") {
			t.Errorf("%s: primary %s, secondary %s; want x.bam.bai beside x.bam below %s", dir, p, sp, stagingPrefix)
			continue
		}
		for path, want := range map[string]string{p: "/" + dir + "/x.bam", sp: "/" + dir + "/x.bam.bai"} {
			if got, err := os.ReadFile(path); err != nil || string(got) != want {
				t.Errorf("%s = %q (%v), want %q", path, got, err, want)
			}
		}
	}
	if a["path"] == b["path"] {
		t.Errorf("two inputs staged at the same path %v", a["path"])
	}
}

// A name a remote File would be staged under must be a plain file name.
func TestStageRemoteInputs_RemoteNameRefused(t *testing.T) {
	tests := []struct {
		name    string
		input   map[string]any
		wantErr string
	}{
		{"primary named ..", map[string]any{"class": "File", "location": "http://x.example/a/.."}, "not a file name"},
		{"secondary named ..", map[string]any{"class": "File", "location": "http://x.example/a/x",
			"secondaryFiles": []any{map[string]any{"class": "File", "location": "http://x.example/a/.."}}}, "not a file name"},
		{"secondary Directory climbing out", map[string]any{"class": "File", "path": "/nonexistent/x",
			"secondaryFiles": []any{map[string]any{"class": "Directory", "basename": "../d", "listing": []any{
				map[string]any{"class": "File", "basename": "f", "location": "http://x.example/f"},
			}}}}, "not a plain file name"},
		{"file literal climbing out", map[string]any{"class": "File", "contents": "x", "basename": "../../escape"}, "not a plain file name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			workDir := filepath.Join(root, "w", "task")
			err := stageRemoteInputs(context.Background(), &shockInStager{}, map[string]any{"in": tt.input}, workDir, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			for _, p := range []string{filepath.Join(root, "w", "a"), filepath.Join(root, "w", "d"), filepath.Join(root, "escape"), filepath.Join(root, "w", "escape")} {
				if _, err := os.Lstat(p); err == nil {
					t.Errorf("%s written outside the task's directories", p)
				}
			}
		})
	}
}
