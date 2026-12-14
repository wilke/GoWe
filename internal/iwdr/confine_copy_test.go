package iwdr

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStageAbsoluteEntrynameMountSyntaxRefused(t *testing.T) {
	for _, name := range []string{"/opt/x,source=/etc", `/opt/"x`, "/opt/x\ny", "/opt/x\ry", "/opt/a:b", "/", "/opt/.."} {
		for _, entry := range []any{"hello", "$(inputs.f)"} {
			_, workDir, victim := fakeTask(t)
			inputs := map[string]any{"f": map[string]any{"class": "File", "path": victim}}
			tool := iwdTool(true, map[string]any{"entryname": name, "entry": entry})
			res, err := Stage(tool, inputs, workDir, StageOptions{CopyForContainer: true})
			if err == nil {
				t.Errorf("entryname %q, entry %v: expected an error, got mounts %+v", name, entry, res.ContainerMounts)
			}
		}
	}
}

func TestStageMountStagingUnique(t *testing.T) {
	_, workDir, _ := fakeTask(t)
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte("dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	inputs := map[string]any{"d": map[string]any{"class": "Directory", "path": src}}
	tool := iwdTool(true,
		map[string]any{"entryname": "/a/data", "entry": "one"},
		map[string]any{"entryname": "/b/data", "entry": "two"},
		map[string]any{"entryname": "/c/data", "entry": "$(inputs.d)", "writable": true},
		map[string]any{"entryname": "/d/data", "entry": "$(inputs.d)", "writable": true},
	)
	res, err := Stage(tool, inputs, workDir, StageOptions{CopyForContainer: true})
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if len(res.ContainerMounts) != 4 {
		t.Fatalf("mounts = %+v", res.ContainerMounts)
	}
	seen := map[string]bool{}
	tmpDir := workDir + "_tmp" + string(filepath.Separator)
	for _, m := range res.ContainerMounts {
		if seen[m.HostPath] {
			t.Errorf("host path %q used twice", m.HostPath)
		}
		seen[m.HostPath] = true
		if !strings.HasPrefix(m.HostPath, tmpDir) {
			t.Errorf("host path %q not in the task's tmp dir", m.HostPath)
		}
	}
	for i, want := range []string{"one", "two"} {
		if data, _ := os.ReadFile(res.ContainerMounts[i].HostPath); string(data) != want {
			t.Errorf("mount %d content = %q, want %q", i, data, want)
		}
	}
	for _, m := range res.ContainerMounts[2:] {
		entries, _ := os.ReadDir(m.HostPath)
		if len(entries) != 1 {
			t.Errorf("writable directory copy %q has %d entries, want 1", m.HostPath, len(entries))
		}
	}
	// Nothing staged for a mount is left in the working directory, where
	// output globs would see it.
	if entries, _ := os.ReadDir(workDir); len(entries) != 0 {
		t.Errorf("working directory not empty: %v", entries)
	}
}

// goodTree builds a directory with a regular file, an in-tree file link and
// an in-tree directory link.
func goodTree(t *testing.T) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "out")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"in-file": "sub/a.txt", "in-dir": "sub"} {
		if err := os.Symlink(target, filepath.Join(src, link)); err != nil {
			t.Fatal(err)
		}
	}
	return src
}

// badEntries adds, one per call, an entry a confined copy must refuse:
// a link to victim (outside), a link to a directory outside, a link to
// /dev/zero, a dangling link and a FIFO.
var badEntries = map[string]func(t *testing.T, path, victim string){
	"leak": func(t *testing.T, path, victim string) {
		if err := os.Symlink(victim, path); err != nil {
			t.Fatal(err)
		}
	},
	"leakdir": func(t *testing.T, path, victim string) {
		if err := os.Symlink(filepath.Dir(victim), path); err != nil {
			t.Fatal(err)
		}
	},
	"zero": func(t *testing.T, path, _ string) {
		if err := os.Symlink("/dev/zero", path); err != nil {
			t.Fatal(err)
		}
	},
	"dangling": func(t *testing.T, path, _ string) {
		if err := os.Symlink("missing", path); err != nil {
			t.Fatal(err)
		}
	},
	"fifo": func(t *testing.T, path, _ string) {
		if err := syscall.Mkfifo(path, 0o644); err != nil {
			t.Fatal(err)
		}
	},
}

// withTimeout fails the test when f does not return within 10 s.
func withTimeout(t *testing.T, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("copy blocked")
		return nil
	}
}

func checkGoodCopy(t *testing.T, dst string) {
	t.Helper()
	if data, err := os.ReadFile(filepath.Join(dst, "in-file")); err != nil || string(data) != "a" {
		t.Errorf("in-tree file link: %q, %v", data, err)
	}
	if fi, err := os.Lstat(filepath.Join(dst, "in-file")); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("in-tree file link not copied as a regular file: %v", err)
	}
	if target, err := os.Readlink(filepath.Join(dst, "in-dir")); err != nil || target != "sub" {
		t.Errorf("in-tree directory link: %q, %v", target, err)
	}
}

// checkRefused checks a refused copy's error: it names the entry and holds
// no host path (neither the link's target nor the directories copied).
func checkRefused(t *testing.T, err error, name string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected an error", name)
	}
	if !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), os.TempDir()) {
		t.Errorf("%s: error %q should name the entry and hold no host path", name, err)
	}
}

func TestCopyDirContentsConfined(t *testing.T) {
	_, workDir, victim := fakeTask(t)
	if err := CopyDirContents(goodTree(t), workDir); err != nil {
		t.Fatalf("CopyDirContents: %v", err)
	}
	checkGoodCopy(t, workDir)

	// A tool-written output directory: every entry leaving the tree or not
	// a regular file / directory fails the copy-back.
	for name, add := range badEntries {
		t.Run(name, func(t *testing.T) {
			_, workDir, victim := fakeTask(t)
			src := goodTree(t)
			add(t, filepath.Join(src, "sub", name), victim)
			err := withTimeout(t, func() error { return CopyDirContents(src, workDir) })
			checkRefused(t, err, name)
			if _, err := os.Lstat(filepath.Join(workDir, "sub", name)); err == nil {
				t.Errorf("%s was copied", name)
			}
		})
	}

	// A source root that is itself a symlink is refused, without a path.
	link := filepath.Join(t.TempDir(), "out")
	if err := os.Symlink(filepath.Dir(victim), link); err != nil {
		t.Fatal(err)
	}
	err := CopyDirContents(link, t.TempDir())
	if err == nil || strings.Contains(err.Error(), os.TempDir()) {
		t.Errorf("symlinked source root: err = %v, want an error without a host path", err)
	}
}

func TestCopyFileSpecialNotOpened(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "x")
	for _, src := range []string{"/dev/zero", "/dev/null"} {
		err := withTimeout(t, func() error { return copyFile(src, dst) })
		if err == nil || !strings.Contains(err.Error(), "not a regular file") || strings.Contains(err.Error(), src) {
			t.Errorf("copyFile(%s) = %v", src, err)
		}
	}
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := withTimeout(t, func() error { return copyFile(fifo, dst) }); err == nil {
		t.Error("copyFile(fifo) succeeded")
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if err := copyFile(missing, dst); err == nil || strings.Contains(err.Error(), missing) {
		t.Errorf("copyFile(missing) = %v, want an error without the path", err)
	}
}

// TestStageWritableDirectoryCopyInput checks writable copies of a Directory
// input, in strict and trusted mode alike: a link to a regular file outside
// the input is followed and the file copied; a link to a directory outside,
// to a special file, a dangling link and a FIFO fail the copy.
func TestStageWritableDirectoryCopyInput(t *testing.T) {
	entries := map[string]map[string]any{
		"absolute": {"entryname": "/mnt/d", "entry": "$(inputs.d)", "writable": true},
		"relative": {"entryname": "d", "entry": "$(inputs.d)", "writable": true},
	}
	for _, trust := range []bool{false, true} {
		opts := StageOptions{CopyForContainer: true, TrustSources: trust}
		for kind, entry := range entries {
			prefix := fmt.Sprintf("trust=%v/%s/", trust, kind)
			t.Run(prefix+"good", func(t *testing.T) {
				_, workDir, victim := fakeTask(t)
				src := goodTree(t)
				badEntries["leak"](t, filepath.Join(src, "leak"), victim)
				inputs := map[string]any{"d": map[string]any{"class": "Directory", "path": src}}
				res, err := Stage(iwdTool(true, entry), inputs, workDir, opts)
				if err != nil {
					t.Fatalf("Stage: %v", err)
				}
				dst := filepath.Join(workDir, "d")
				if len(res.ContainerMounts) == 1 {
					dst = res.ContainerMounts[0].HostPath
				}
				checkGoodCopy(t, dst)
				if data, err := os.ReadFile(filepath.Join(dst, "leak")); err != nil || string(data) != "original" {
					t.Errorf("out-of-tree file link: %q, %v", data, err)
				}
				if fi, err := os.Lstat(filepath.Join(dst, "leak")); err != nil || !fi.Mode().IsRegular() {
					t.Errorf("out-of-tree file link not copied as a regular file: %v", err)
				}
			})
			for _, name := range []string{"leakdir", "zero", "dangling", "fifo"} {
				t.Run(prefix+name, func(t *testing.T) {
					_, workDir, victim := fakeTask(t)
					src := goodTree(t)
					badEntries[name](t, filepath.Join(src, name), victim)
					inputs := map[string]any{"d": map[string]any{"class": "Directory", "path": src}}
					err := withTimeout(t, func() error {
						_, err := Stage(iwdTool(true, entry), inputs, workDir, opts)
						return err
					})
					checkRefused(t, err, name)
				})
			}
		}
	}
}

func TestStageFileLiteralAbsoluteEntrynameStrict(t *testing.T) {
	_, workDir, _ := fakeTask(t)
	lit := map[string]any{"class": "File", "basename": "lit.txt", "contents": "literal"}
	tool := iwdTool(true, absEntry(lit, false))
	res, err := Stage(tool, map[string]any{}, workDir, StageOptions{CopyForContainer: true})
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	m := res.ContainerMounts
	if len(m) != 1 || !m[0].ReadOnly {
		t.Fatalf("mounts = %+v", m)
	}
	realTmp, _ := filepath.EvalSymlinks(workDir + "_tmp")
	if !strings.HasPrefix(m[0].HostPath, realTmp+string(filepath.Separator)) {
		t.Errorf("literal materialized at %q, want inside %q", m[0].HostPath, realTmp)
	}
	if data, _ := os.ReadFile(m[0].HostPath); string(data) != "literal" {
		t.Errorf("literal content = %q", data)
	}
}

func TestStageFileLiteralBasenameNotPlain(t *testing.T) {
	lit := func() map[string]any {
		return map[string]any{"class": "File", "basename": "../../escaped.txt", "contents": "pwned"}
	}
	t.Run("without entryname", func(t *testing.T) {
		base, workDir, victim := fakeTask(t)
		for _, item := range []any{lit(), "$(inputs.f)"} {
			opts := StageOptions{CopyForContainer: true, LiteralDir: workDir + "_staging"}
			if _, err := Stage(iwdTool(false, item), map[string]any{"f": lit()}, workDir, opts); err == nil {
				t.Errorf("%v: expected an error", item)
			}
			assertVictimUntouched(t, base, victim)
		}
	})
	t.Run("with entryname", func(t *testing.T) {
		base, workDir, _ := fakeTask(t)
		escaped := filepath.Join(base, "escaped.txt")
		for _, entry := range []any{lit(), "$(inputs.f)"} {
			item := map[string]any{"entryname": "ok.txt", "entry": entry}
			opts := StageOptions{CopyForContainer: true, LiteralDir: workDir + "_staging"}
			_, _ = Stage(iwdTool(false, item), map[string]any{"f": lit()}, workDir, opts)
			if _, err := os.Lstat(escaped); err == nil {
				_ = os.Remove(escaped)
				t.Errorf("%v: a file literal with a non-plain basename was written outside the task directories", entry)
			}
		}
	})
}
