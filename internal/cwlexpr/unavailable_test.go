package cwlexpr

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/me/gowe/internal/loadcontents"
)

// A File marked unavailable is seen without contents; reading its contents
// fails the evaluation (also inside try/catch, and when the File is copied
// or serialised), every other use works and the exported value keeps the
// mark.
func TestEvaluate_UnavailableContents(t *testing.T) {
	marked := func() map[string]any {
		return map[string]any{"class": "File", "basename": "a.txt", loadcontents.UnavailableKey: true}
	}
	inputs := map[string]any{"f": marked(), "list": []any{marked()}, "rec": map[string]any{"g": marked()}, "n": 2}
	isMarked := func(v any) bool {
		m, _ := v.(map[string]any)
		_, has := m["contents"]
		return m != nil && !has && loadcontents.IsUnavailable(m)
	}
	tests := []struct {
		expr    string
		wantErr bool
		check   func(any) bool
	}{
		{"$(inputs.f.contents)", true, nil},
		{"${ try { return inputs.f.contents } catch (e) { return 'x' } }", true, nil},
		{"$(inputs.list[0].contents)", true, nil},
		{"$(inputs.rec.g.contents === undefined)", true, nil},
		{"$(self.contents)", true, nil},
		{"$(JSON.stringify(inputs.f))", true, nil},
		{"$(Object.assign({}, inputs.f).basename)", true, nil},
		{"${ var c = {...inputs.f}; return c.basename; }", true, nil},
		{"${ var r = []; for (var k in inputs.f) { r.push(inputs.f[k]); } return r.length; }", true, nil},
		{"$(Object.entries(inputs.f).length)", true, nil},
		{"$(Object.values(inputs.f).length)", true, nil},
		{"$(Object.getOwnPropertyDescriptor(inputs.f, 'contents') !== undefined)", true, nil},
		{"$(inputs.f.contents.length)", true, nil},
		{"${ var f = inputs.f; return f['cont' + 'ents']; }", true, nil},
		{"${ inputs.f.contents = 'x'; inputs.f['" + loadcontents.UnavailableKey + "'] = false; return Object.keys(inputs.f).sort().join(','); }", false, func(v any) bool { return v == "basename,class,contents" }},
		{"${ inputs.f['" + loadcontents.UnavailableKey + "'] = false; delete inputs.f['" + loadcontents.UnavailableKey + "']; return inputs.f; }", false, isMarked},
		{"${ inputs.f.basename = 'b.txt'; return inputs.f; }", false, func(v any) bool {
			m, _ := v.(map[string]any)
			return isMarked(v) && m["basename"] == "b.txt" && len(m) == 3
		}},
		{"${ inputs.list[0].basename = 'b.txt'; return inputs.list; }", false, func(v any) bool {
			l, _ := v.([]any)
			return len(l) == 1 && isMarked(l[0])
		}},
		{"$(inputs['" + loadcontents.UnavailableKey + "'] === undefined && inputs.f['" + loadcontents.UnavailableKey + "'] === undefined)", false, func(v any) bool { return v == true }},
		{"$(inputs.f.basename)", false, func(v any) bool { return v == "a.txt" }},
		{"$(inputs.n + 1)", false, func(v any) bool { return v == int64(3) }},
		{"$('contents' in inputs.f)", false, func(v any) bool { return v == true }},
		{"$(Object.keys(inputs.f).indexOf('contents') >= 0 && Object.keys(inputs.f).indexOf('" + loadcontents.UnavailableKey + "') < 0)", false, func(v any) bool { return v == true }},
		{"${ return delete inputs.f.contents; }", false, func(v any) bool { return v == false }},
		{"$(Array.isArray(inputs.list) && inputs.list.length === 1)", false, func(v any) bool { return v == true }},
		{"$(inputs.list.map(function(x) { return x.basename; }).join(','))", false, func(v any) bool { return v == "a.txt" }},
		{"$(inputs.list.length)", false, func(v any) bool { return v == int64(1) }},
		{"$(inputs.f === inputs.f)", false, func(v any) bool { return v == true }},
		{"$(inputs.f)", false, isMarked},
		{"$({'o': inputs.f, 'l': [inputs.rec.g]})", false, func(v any) bool {
			m, _ := v.(map[string]any)
			l, _ := m["l"].([]any)
			return len(l) == 1 && isMarked(m["o"]) && isMarked(l[0])
		}},
		{"$(inputs.list)", false, func(v any) bool {
			l, _ := v.([]any)
			return len(l) == 1 && isMarked(l[0])
		}},
	}
	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			ctx := NewContext(inputs).WithSelf(marked()).WithUnavailable(true)
			got, err := NewEvaluator(nil).Evaluate(tt.expr, ctx)
			if tt.wantErr {
				if !errors.Is(err, ErrContentsUnavailable) {
					t.Fatalf("err = %v, want ErrContentsUnavailable", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !tt.check(got) {
				t.Errorf("result = %#v", got)
			}
		})
	}
	if _, err := NewEvaluator(nil).Evaluate("$(inputs.f.contents)", NewContext(inputs).WithUnavailable(true)); err == nil || err.Error() != "contents of input f are not available to the server" {
		t.Errorf("message = %v", err)
	}
}

// A marked File turned into text by the evaluator (interpolation, a code
// block followed by text, EvaluateString) fails like JSON.stringify, with
// the guard on and off: the mark never appears in a string result.
func TestEvaluate_UnavailableInterpolation(t *testing.T) {
	marked := func() map[string]any {
		return map[string]any{"class": "File", "basename": "a.txt", loadcontents.UnavailableKey: true}
	}
	inputs := map[string]any{"f": marked(), "list": []any{marked()}, "rec": map[string]any{"g": marked()}}
	for _, flag := range []bool{true, false} {
		for _, expr := range []string{
			"x $(inputs.f)",
			"$(inputs.list) y",
			"$(inputs.rec)$(inputs.rec)",
			"${ return inputs.f; }suffix",
		} {
			t.Run(fmt.Sprintf("%v/%s", flag, expr), func(t *testing.T) {
				got, err := NewEvaluator(nil).Evaluate(expr, NewContext(inputs).WithUnavailable(flag))
				if !errors.Is(err, ErrContentsUnavailable) {
					t.Fatalf("got %#v, err = %v, want ErrContentsUnavailable", got, err)
				}
			})
		}
		t.Run(fmt.Sprintf("%v/EvaluateString", flag), func(t *testing.T) {
			got, err := NewEvaluator(nil).EvaluateString("$(inputs.f)", NewContext(inputs).WithUnavailable(flag))
			if !errors.Is(err, ErrContentsUnavailable) {
				t.Fatalf("got %q, err = %v, want ErrContentsUnavailable", got, err)
			}
		})
		t.Run(fmt.Sprintf("%v/basename", flag), func(t *testing.T) {
			got, err := NewEvaluator(nil).Evaluate("x $(inputs.f.basename) $(inputs.list.length)", NewContext(inputs).WithUnavailable(flag))
			if err != nil || got != "x a.txt 1" {
				t.Fatalf("got %#v, err = %v", got, err)
			}
		})
	}
}

// Writes under the guard behave as without it: seen by the script and in
// its result.
func TestEvaluate_UnavailableWrites(t *testing.T) {
	inputs := map[string]any{"rec": map[string]any{"a": 1}, "list": []any{"x"}}
	got, err := NewEvaluator(nil).Evaluate("${ inputs.list.push('y'); inputs.rec.b = inputs.list; return inputs.rec; }",
		NewContext(inputs).WithUnavailable(true))
	if err != nil {
		t.Fatal(err)
	}
	m, _ := got.(map[string]any)
	l, _ := m["b"].([]any)
	if m["a"] != 1 || len(l) != 2 || l[1] != "y" {
		t.Errorf("result = %#v", got)
	}
}

// bigInputs returns inputs holding n Files, the first one marked when
// marked is set.
func bigInputs(n int, marked bool) map[string]any {
	files := make([]any, n)
	for i := range files {
		f := map[string]any{"class": "File", "path": fmt.Sprintf("/data/f%d", i), "basename": fmt.Sprintf("f%d", i)}
		if marked && i == 0 {
			f[loadcontents.UnavailableKey] = true
		}
		files[i] = f
	}
	return map[string]any{"files": files, "n": 1}
}

// The guard costs nothing per evaluation that does not read the inputs it
// guards: an evaluation never walks or copies them. 1000 evaluations over
// 10000 Files must stay far below what a walk per evaluation costs (the
// earlier walking guard took several seconds here; unguarded about 10 ms).
func TestEvaluate_UnavailableCostBounded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marked bool
	}{{"no mark, guard off", false}, {"one mark, guard on", true}} {
		t.Run(tc.name, func(t *testing.T) {
			inputs := bigInputs(10000, tc.marked)
			ev := NewEvaluator(nil)
			ctx := NewContext(inputs).WithUnavailable(tc.marked)
			start := time.Now()
			for i := 0; i < 1000; i++ {
				if _, err := ev.Evaluate("$(inputs.n + 1)", ctx); err != nil {
					t.Fatal(err)
				}
			}
			if d := time.Since(start); d > time.Second {
				t.Errorf("1000 evaluations took %v, want well under 1s", d)
			}
		})
	}
}

func benchmarkEvaluate(b *testing.B, marked bool) {
	inputs := bigInputs(10000, marked)
	ev := NewEvaluator(nil)
	ctx := NewContext(inputs).WithUnavailable(marked)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ev.Evaluate("$(inputs.n + 1)", ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEvaluate_10kFiles_NoMark(b *testing.B)  { benchmarkEvaluate(b, false) }
func BenchmarkEvaluate_10kFiles_OneMark(b *testing.B) { benchmarkEvaluate(b, true) }

func benchmarkMapPaths(b *testing.B, marked bool) {
	inputs := bigInputs(10000, marked)
	ev := NewEvaluator(nil)
	ctx := NewContext(inputs).WithUnavailable(marked)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ev.Evaluate("$(inputs.files.map(function(f) { return f.path; }))", ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEvaluate_10kFilesMapPath_NoMark(b *testing.B)  { benchmarkMapPaths(b, false) }
func BenchmarkEvaluate_10kFilesMapPath_OneMark(b *testing.B) { benchmarkMapPaths(b, true) }
