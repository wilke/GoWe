package iwdr

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/me/gowe/pkg/cwl"
)

// iwdTool returns a tool whose InitialWorkDirRequirement has listing; with
// docker the DockerRequirement is under requirements.
func iwdTool(docker bool, listing ...any) *cwl.CommandLineTool {
	reqs := map[string]any{
		"InitialWorkDirRequirement": map[string]any{"listing": listing},
	}
	if docker {
		reqs["DockerRequirement"] = map[string]any{"dockerPull": "alpine"}
	}
	return &cwl.CommandLineTool{Requirements: reqs}
}

// fakeTask returns a base dir holding a task dir "task" and a victim file
// "victim.txt" next to it, outside the task dir.
func fakeTask(t *testing.T) (base, workDir, victim string) {
	t.Helper()
	base = t.TempDir()
	workDir = filepath.Join(base, "task")
	if err := os.Mkdir(workDir, 0755); err != nil {
		t.Fatal(err)
	}
	victim = filepath.Join(base, "victim.txt")
	if err := os.WriteFile(victim, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	return base, workDir, victim
}

func assertVictimUntouched(t *testing.T, base, victim string) {
	t.Helper()
	data, err := os.ReadFile(victim)
	if err != nil || string(data) != "original" {
		t.Errorf("victim changed: %q, %v", data, err)
	}
	if fi, err := os.Lstat(victim); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("victim replaced: %v", err)
	}
	entries, _ := os.ReadDir(base)
	for _, e := range entries {
		if e.Name() != "task" && e.Name() != "victim.txt" && e.Name() != "input" {
			t.Errorf("unexpected entry outside the task dir: %s", e.Name())
		}
	}
}

func TestStageEntrynameEvaluatedOutsideRefused(t *testing.T) {
	cases := []struct {
		name      string
		entryname string
		docker    bool
		container bool
	}{
		{"param ref parent", "$(inputs.name)", false, false},
		{"js parent", `$("../victim.txt")`, false, false},
		{"nested parent", `$("a/../../victim.txt")`, false, true},
		{"absolute without docker", `$("/tmp/x.txt")`, false, false},
		{"absolute dots without container", `$("/../victim.txt")`, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, workDir, victim := fakeTask(t)
			tool := iwdTool(tc.docker, map[string]any{"entryname": tc.entryname, "entry": "pwned"})
			inputs := map[string]any{"name": "../victim.txt"}
			_, err := Stage(tool, inputs, workDir, StageOptions{CopyForContainer: tc.container})
			if err == nil {
				t.Fatal("expected an error")
			}
			assertVictimUntouched(t, base, victim)
		})
	}
}

func TestStageEntrynameThroughPlantedSymlinkRefused(t *testing.T) {
	base, workDir, victim := fakeTask(t)
	// The first entry links "d" to the base dir (a Directory entry staged by
	// symlink on the host); the second tries to write through it.
	tool := iwdTool(false,
		map[string]any{"entryname": "d", "entry": map[string]any{"class": "Directory", "location": base}},
		map[string]any{"entryname": "d/victim.txt", "entry": "pwned"},
	)
	if _, err := Stage(tool, map[string]any{}, workDir, StageOptions{}); err == nil {
		t.Fatal("expected an error")
	}
	assertVictimUntouched(t, base, victim)

	// A symlink as the final component is refused too.
	_, workDir2, victim2 := fakeTask(t)
	if err := os.Symlink(victim2, filepath.Join(workDir2, "out.txt")); err != nil {
		t.Fatal(err)
	}
	tool = iwdTool(false, map[string]any{"entryname": "out.txt", "entry": "pwned"})
	if _, err := Stage(tool, map[string]any{}, workDir2, StageOptions{}); err == nil {
		t.Fatal("expected an error for a symlinked destination")
	}
	if data, _ := os.ReadFile(victim2); string(data) != "original" {
		t.Errorf("victim changed: %q", data)
	}
}

func TestStageBasenameNotPlainRefused(t *testing.T) {
	for _, container := range []bool{false, true} {
		for _, bn := range []string{"../victim.txt", "../escaped.txt", "../../victim.txt", "a/b", "..", "."} {
			t.Run(bn, func(t *testing.T) {
				base, workDir, victim := fakeTask(t)
				src := filepath.Join(t.TempDir(), "src.txt")
				if err := os.WriteFile(src, []byte("pwned"), 0644); err != nil {
					t.Fatal(err)
				}
				f := map[string]any{"class": "File", "path": src, "basename": bn}
				// Top-level listing item and a nested listing of a synthetic directory.
				for _, tool := range []*cwl.CommandLineTool{
					iwdTool(false, "$(inputs.f)"),
					iwdTool(false, map[string]any{"entryname": "sub", "entry": map[string]any{
						"class": "Directory", "basename": "sub", "listing": []any{f}}}),
				} {
					inputs := map[string]any{"f": f}
					if _, err := Stage(tool, inputs, workDir, StageOptions{CopyForContainer: container}); err == nil {
						t.Fatal("expected an error")
					}
					assertVictimUntouched(t, base, victim)
				}
			})
		}
	}
}

func TestStageEntrynameInsideStillWorks(t *testing.T) {
	_, workDir, _ := fakeTask(t)
	tool := iwdTool(false, map[string]any{"entryname": `$("a/b/../c.txt")`, "entry": "ok"})
	if _, err := Stage(tool, map[string]any{}, workDir, StageOptions{}); err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(workDir, "a", "c.txt")); err != nil || string(data) != "ok" {
		t.Fatalf("staged file: %q, %v", data, err)
	}
}

// absEntry is a Dirent mounting entry at /mnt/in inside the container.
func absEntry(entry any, writable bool) map[string]any {
	return map[string]any{"entryname": "/mnt/in", "entry": entry, "writable": writable}
}

func TestStageAbsoluteEntrynameSourceOutsideRefused(t *testing.T) {
	_, workDir, victim := fakeTask(t)
	for _, entry := range []any{
		map[string]any{"class": "Directory", "path": "/"},
		map[string]any{"class": "File", "path": victim},
	} {
		for _, writable := range []bool{false, true} {
			tool := iwdTool(true, absEntry(entry, writable))
			res, err := Stage(tool, map[string]any{}, workDir, StageOptions{CopyForContainer: true})
			if err == nil {
				t.Fatalf("expected an error for %v (writable %v), got mounts %+v", entry, writable, res.ContainerMounts)
			}
		}
	}
}

func TestStageAbsoluteEntrynameAllowedSources(t *testing.T) {
	base, workDir, _ := fakeTask(t)
	inputDir := filepath.Join(base, "input")
	if err := os.Mkdir(inputDir, 0755); err != nil {
		t.Fatal(err)
	}
	inputFile := filepath.Join(inputDir, "in.txt")
	if err := os.WriteFile(inputFile, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(workDir+"_staging", "s.txt")
	if err := os.MkdirAll(filepath.Dir(staged), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte("staged"), 0644); err != nil {
		t.Fatal(err)
	}
	inputs := map[string]any{"f": map[string]any{"class": "File", "path": inputFile}}

	t.Run("input read-only", func(t *testing.T) {
		res, err := Stage(iwdTool(true, absEntry("$(inputs.f)", false)), inputs, workDir, StageOptions{CopyForContainer: true})
		if err != nil {
			t.Fatalf("Stage: %v", err)
		}
		m := res.ContainerMounts
		if len(m) != 1 || !m[0].ReadOnly || m[0].ContainerPath != "/mnt/in" {
			t.Fatalf("mounts = %+v", m)
		}
		if real, _ := filepath.EvalSymlinks(inputFile); m[0].HostPath != real {
			t.Errorf("HostPath = %q, want %q", m[0].HostPath, real)
		}
	})
	t.Run("task staging dir", func(t *testing.T) {
		entry := map[string]any{"class": "File", "path": staged}
		res, err := Stage(iwdTool(true, absEntry(entry, false)), map[string]any{}, workDir, StageOptions{CopyForContainer: true})
		if err != nil {
			t.Fatalf("Stage: %v", err)
		}
		if m := res.ContainerMounts; len(m) != 1 || !m[0].ReadOnly {
			t.Fatalf("mounts = %+v", m)
		}
	})
	t.Run("writable input is copied", func(t *testing.T) {
		res, err := Stage(iwdTool(true, absEntry("$(inputs.f)", true)), inputs, workDir, StageOptions{CopyForContainer: true})
		if err != nil {
			t.Fatalf("Stage: %v", err)
		}
		m := res.ContainerMounts
		if len(m) != 1 || m[0].ReadOnly {
			t.Fatalf("mounts = %+v", m)
		}
		if !strings.HasPrefix(m[0].HostPath, workDir+"_tmp"+string(filepath.Separator)) {
			t.Errorf("writable entry not copied into the task's tmp dir: %q", m[0].HostPath)
		}
		if data, _ := os.ReadFile(m[0].HostPath); string(data) != "data" {
			t.Errorf("copy = %q", data)
		}
	})
	t.Run("trusted sources", func(t *testing.T) {
		entry := map[string]any{"class": "Directory", "path": base}
		res, err := Stage(iwdTool(true, absEntry(entry, false)), map[string]any{}, workDir, StageOptions{CopyForContainer: true, TrustSources: true})
		if err != nil {
			t.Fatalf("Stage: %v", err)
		}
		if m := res.ContainerMounts; len(m) != 1 || !m[0].ReadOnly || m[0].HostPath != base {
			t.Fatalf("mounts = %+v", m)
		}
	})
}

func TestStageInplaceUpdateSourceConfined(t *testing.T) {
	base, workDir, _ := fakeTask(t)
	inputDir := filepath.Join(base, "input")
	if err := os.Mkdir(inputDir, 0755); err != nil {
		t.Fatal(err)
	}
	inputFile := filepath.Join(inputDir, "in.txt")
	if err := os.WriteFile(inputFile, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	inputs := map[string]any{
		"f": map[string]any{"class": "File", "path": inputFile},
		"d": map[string]any{"class": "Directory", "path": inputDir},
	}
	for _, ref := range []string{"$(inputs.f)", "$(inputs.d)"} {
		tool := iwdTool(true, map[string]any{"entry": ref, "writable": true})
		opts := StageOptions{CopyForContainer: true, InplaceUpdate: true}
		if _, err := Stage(tool, inputs, t.TempDir(), opts); err == nil {
			t.Errorf("%s: expected an error for an in-place source outside the task dirs", ref)
		}
		opts.TrustSources = true
		if _, err := Stage(tool, inputs, t.TempDir(), opts); err != nil {
			t.Errorf("%s: trusted: %v", ref, err)
		}
	}

	// A source in the task's staging dir is accepted.
	staged := filepath.Join(workDir+"_staging", "x", "in.txt")
	if err := os.MkdirAll(filepath.Dir(staged), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	tool := iwdTool(true, map[string]any{"entry": "$(inputs.f)", "writable": true})
	stagedInputs := map[string]any{"f": map[string]any{"class": "File", "path": staged}}
	res, err := Stage(tool, stagedInputs, workDir, StageOptions{CopyForContainer: true, InplaceUpdate: true})
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if len(res.ContainerMounts) != 1 {
		t.Fatalf("mounts = %+v", res.ContainerMounts)
	}
}

// TestTaskScopeOutside_DotDotThroughLink: a path is judged as the kernel
// resolves it, a link before ".." followed first.
func TestTaskScopeOutside_DotDotThroughLink(t *testing.T) {
	base, workDir, victim := fakeTask(t)
	if err := os.Mkdir(filepath.Join(base, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "sub"), filepath.Join(workDir, "lnk")); err != nil {
		t.Fatal(err)
	}
	scope := NewTaskScope(workDir, map[string]any{}, nil)
	p := workDir + "/lnk/../" + filepath.Base(victim)
	if !scope.Outside(p) {
		t.Errorf("Outside(%q) = false", p)
	}
	if err := os.WriteFile(filepath.Join(workDir, "own.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if p := workDir + "/x/../own.txt"; scope.Outside(p) {
		t.Errorf("Outside(%q) = true", p)
	}
}

// TestTaskScopeOutside_Unresolved: a path that exists but does not resolve
// (a dangling link, a descriptor of a deleted file) counts as outside; a
// missing one does not.
func TestTaskScopeOutside_Unresolved(t *testing.T) {
	_, workDir, _ := fakeTask(t)
	scope := NewTaskScope(workDir, map[string]any{}, nil)
	dangling := filepath.Join(workDir, "dangling")
	if err := os.Symlink(filepath.Join(workDir, "missing"), dangling); err != nil {
		t.Fatal(err)
	}
	if !scope.Outside(dangling) || !Unresolved(dangling) {
		t.Errorf("dangling link not reported")
	}
	if missing := filepath.Join(workDir, "missing"); scope.Outside(missing) || Unresolved(missing) {
		t.Errorf("missing path reported")
	}
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		return
	}
	del := filepath.Join(t.TempDir(), "deleted")
	if err := os.WriteFile(del, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(del)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Remove(del); err != nil {
		t.Fatal(err)
	}
	if p := fmt.Sprintf("/proc/self/fd/%d", f.Fd()); !scope.Outside(p) {
		t.Errorf("Outside(%q) = false", p)
	}
}

func TestLocationPaths(t *testing.T) {
	cases := []struct {
		loc     string
		want    []string
		wantErr bool
	}{
		{"file:///a/b%20c", []string{"/a/b c", "/a/b%20c"}, false},
		{"file:///a/b", []string{"/a/b"}, false},
		{"file://localhost/a/b", []string{"/a/b", "localhost/a/b"}, false},
		{"file://otherhost/a/b", nil, true},
		{"rel/x%2Ey", []string{"rel/x.y", "rel/x%2Ey"}, false},
		{"s3://bucket/key", nil, false},
		{"", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.loc, func(t *testing.T) {
			got, err := LocationPaths(tc.loc)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v", err)
			}
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOutermost(t *testing.T) {
	got := outermost([]string{"/a/b", "/a-c", "/a", "/a/b/c", "/d", "/a"})
	if strings.Join(got, "|") != "/a-c|/a|/d" {
		t.Fatalf("got %q", got)
	}
}

// The in-place mount is the directory holding the source, taken from the
// path as written: a source whose last element is not a name is refused.
func TestStageInplaceUpdateSourceLastElement(t *testing.T) {
	_, workDir, _ := fakeTask(t)
	sub := filepath.Join(workDir+"_staging", "x", "sub")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(workDir+"_staging", "x", "in.txt")
	if err := os.WriteFile(staged, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{sub + "/..", sub + "/", sub + "/."} {
		tool := iwdTool(true, map[string]any{"entry": "$(inputs.f)", "writable": true})
		// The basename is given: the path alone is judged.
		inputs := map[string]any{"f": map[string]any{"class": "File", "path": p, "basename": "in.txt"}}
		_, err := Stage(tool, inputs, workDir, StageOptions{CopyForContainer: true, InplaceUpdate: true})
		_ = os.Remove(filepath.Join(workDir, "in.txt"))
		if err == nil || !strings.Contains(err.Error(), "must end in a file name") {
			t.Errorf("%s: err = %v, want the refusal of a source not ending in a name", p, err)
		}
	}
}
