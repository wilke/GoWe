package loadcontents

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/me/gowe/internal/serverfs"
)

// ApplyOrMark loads what the policy allows and marks what it cannot read
// for another reason than not existing or being too large.
func TestApplyOrMark(t *testing.T) {
	root := t.TempDir()
	in := filepath.Join(root, "in.txt")
	big := filepath.Join(root, "big.txt")
	if err := os.WriteFile(in, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(big, make([]byte, MaxSize+1), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out.txt")
	if err := os.WriteFile(out, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := serverfs.Confined(root)
	file := func(loc string) map[string]any { return map[string]any{"class": "File", "location": loc} }

	got, err := ApplyOrMark(files, []any{file(in), file(out), file("shock://h/node/1")}, "")
	if err != nil {
		t.Fatal(err)
	}
	l := got.([]any)
	if l[0].(map[string]any)["contents"] != "ok" || IsUnavailable(l[0].(map[string]any)) {
		t.Errorf("inside = %v, want contents", l[0])
	}
	for _, f := range l[1:] {
		if m := f.(map[string]any); !IsUnavailable(m) || m["contents"] != nil {
			t.Errorf("%v: want marked without contents", m)
		}
	}
	if _, err := ApplyOrMark(files, file(filepath.Join(root, "missing")), ""); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing below a root: err = %v, want not found", err)
	}
	if _, err := ApplyOrMark(files, file(big), ""); !errors.Is(err, ErrTooLarge) {
		t.Errorf("too large: err = %v, want ErrTooLarge", err)
	}
	if HasUnavailable(StripUnavailable(got)) || !HasUnavailable(got) {
		t.Error("StripUnavailable did not remove the marks, or changed the original")
	}
}

// A marked File is judged again: one the policy allows is loaded and loses
// the mark, another one stays marked.
func TestApplyOrMark_JudgesMarkAgain(t *testing.T) {
	root := t.TempDir()
	in := filepath.Join(root, "in.txt")
	if err := os.WriteFile(in, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := serverfs.Confined(root)
	marked := func(loc string) map[string]any {
		return map[string]any{"class": "File", "location": loc, UnavailableKey: true}
	}
	got, err := ApplyOrMark(files, []any{marked(in), marked("shock://h/node/1")}, "")
	if err != nil {
		t.Fatal(err)
	}
	l := got.([]any)
	if m := l[0].(map[string]any); m["contents"] != "ok" || IsUnavailable(m) {
		t.Errorf("allowed = %v, want contents without the mark", m)
	}
	if m := l[1].(map[string]any); !IsUnavailable(m) {
		t.Errorf("remote = %v, want still marked", m)
	}
}

// StripUnavailable copies only what holds a mark, in one pass.
func TestStripUnavailable_CopiesOnlyChanged(t *testing.T) {
	plain := map[string]any{"class": "File", "path": "/p"}
	marked := map[string]any{"class": "File", "path": "/q", UnavailableKey: true}
	in := map[string]any{"a": []any{plain, marked}, "b": plain}
	out, changed := StripUnavailableChanged(in)
	if !changed {
		t.Fatal("changed = false")
	}
	m := out.(map[string]any)
	if HasUnavailable(m) || !HasUnavailable(in) {
		t.Errorf("out = %v, in = %v", m, in)
	}
	l := m["a"].([]any)
	if l[0].(map[string]any)["path"] != "/p" || l[1].(map[string]any)["path"] != "/q" {
		t.Errorf("out = %v", m)
	}
	if same, changed := StripUnavailableChanged(plain); changed || same.(map[string]any)["path"] != "/p" {
		t.Error("a value without marks was copied or changed")
	}
}
